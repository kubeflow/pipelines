// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mlmd

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrationDialectForVersion(t *testing.T) {
	for _, tt := range []struct {
		version     string
		want        migrationDialect
		unsupported bool
	}{
		{version: "8.0.43", want: mysqlMigration},
		{version: "8.4.10-MySQL", want: mysqlMigration},
		{version: "5.5.5-10.11.20-MariaDB-ubu2204", want: mariaDBMigration},
		{version: "11.4.10-MariaDB", want: mariaDBMigration},
		{version: "10.8.3-MariaDB", want: mariaDBMigration},
		{version: "10.8.0-MariaDB", want: mariaDBMigration, unsupported: true},
		{version: "10.6.24-MariaDB", want: mariaDBMigration, unsupported: true},
	} {
		t.Run(tt.version, func(t *testing.T) {
			dialect, err := migrationDialectForVersion(tt.version)
			require.Equal(t, tt.want, dialect)
			if tt.unsupported {
				require.ErrorContains(t, err, "descending indexes")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestMariaDBMigrationJSONComparison(t *testing.T) {
	connection, db := openResumeVerificationDatabase(t, "KFP_MLMD_MARIADB_TEST_DSN")
	require.NoError(t, db.Exec("CREATE TABLE json_targets (UUID CHAR(36) PRIMARY KEY, Document LONGTEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO json_targets (UUID) VALUES ('fixture')").Error)

	var packetSize int
	require.NoError(t, connection.QueryRow("SELECT @@max_allowed_packet").Scan(&packetSize))
	// With the default server packet limit, a single bind fits and two do not.
	largeJSON := `"` + strings.Repeat("x", min(packetSize/2+16, 12<<20)) + `"`
	for _, tt := range []struct {
		name             string
		stored, expected any
		equal            bool
	}{
		{name: "object key order and whitespace", stored: `{ "b": 2, "a": 1 }`, expected: `{"a":1,"b":2}`, equal: true},
		{name: "literal versus escaped string", stored: `"<"`, expected: `"\u003c"`, equal: true},
		{name: "array order", stored: `[1,2]`, expected: `[2,1]`},
		{name: "large integer precision", stored: "9007199254740992", expected: "9007199254740993"},
		{name: "case-sensitive strings", stored: `"a"`, expected: `"A"`},
		{name: "packet size with a single bind", stored: largeJSON, expected: largeJSON, equal: true},
		{name: "large document fallback", stored: " " + largeJSON, expected: largeJSON, equal: true},
		{name: "duplicate escaped keys", stored: `{"a":1,"\u0061":1}`, expected: `{"a":1}`},
		{name: "escaped surrogate pair", stored: `"\ud83d\ude00"`, expected: `"😀"`, equal: true},
		{name: "unpaired surrogate", stored: `"\ud800"`, expected: `"�"`},
		{name: "exact decimal value", stored: `1000e-1`, expected: `100.0`, equal: true},
		{name: "large exponent", stored: `1e9999999999999999999999999999`, expected: `10e9999999999999999999999999998`, equal: true},
		{name: "malformed document", stored: `{"key":[1]} true`, expected: `{"key":[1]}`},
		{name: "SQL NULL equals SQL NULL", equal: true},
		{name: "JSON null equals JSON null", stored: "null", expected: "null", equal: true},
		{name: "SQL NULL differs from JSON null", expected: "null"},
		{name: "JSON null differs from SQL NULL", stored: "null"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, db.Exec("UPDATE json_targets SET Document=? WHERE UUID='fixture'", tt.stored).Error)
			stream := migrationStream{
				table: "json_targets", columns: []string{"UUID", "Document"}, json: map[string]bool{"Document": true},
				records: [][]migrationRow{{{values: []any{"fixture", tt.expected}}}},
			}
			err := stream.sync(context.Background(), db, mariaDBMigration, map[string]string{"fixture": "source"}, true)
			if tt.equal {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "conflicting migrated fields: Document")
			}
		})
	}
}
