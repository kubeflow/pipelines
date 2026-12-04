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
	"database/sql"
	"fmt"
	"math/bits"
	"net"
	"os"
	"strings"
	"testing"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openResumeVerificationDatabase(t *testing.T, dsnVariable string) (*sql.DB, *gorm.DB) {
	t.Helper()
	dsn := os.Getenv(dsnVariable)
	if dsn == "" {
		t.Skipf("set %s to a disposable loopback database service", dsnVariable)
	}
	config, err := mysqlDriver.ParseDSN(dsn)
	require.NoError(t, err)
	if config.Net == "unix" {
		require.True(t, strings.HasPrefix(config.Addr, "/tmp/"))
	} else {
		require.Equal(t, "tcp", config.Net)
		host, _, err := net.SplitHostPort(config.Addr)
		require.NoError(t, err)
		ip := net.ParseIP(host)
		require.True(t, host == "localhost" || ip != nil && ip.IsLoopback())
	}
	admin, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	schema := "kfp_resume_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec("CREATE DATABASE " + schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec("DROP DATABASE " + schema)
		require.NoError(t, err)
	})

	config.DBName = schema
	// Interpolation keeps SELECT round trips and packet sizing observable.
	config.InterpolateParams = true
	connection, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	connection.SetMaxOpenConns(1)
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: connection, SkipInitializeWithVersion: true}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	return connection, db
}

func TestMySQLResumeVerificationRoundTrips(t *testing.T) {
	connection, db := openResumeVerificationDatabase(t, "KFP_MLMD_MYSQL_TEST_DSN")
	require.NoError(t, db.Exec("CREATE TABLE resume_target (UUID CHAR(36) PRIMARY KEY, Name VARCHAR(128) NOT NULL)").Error)

	counter := func(t *testing.T, name string) int {
		t.Helper()
		var variable string
		var value int
		require.NoError(t, connection.QueryRow("SHOW SESSION STATUS LIKE ?", name).Scan(&variable, &value))
		return value
	}
	ctx := context.Background()
	for _, size := range []int{1000, 10000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			require.NoError(t, db.Exec("TRUNCATE TABLE resume_target").Error)
			stream := migrationStream{table: "resume_target", columns: []string{"UUID", "Name"}}
			sources := make(map[string]string, size)
			for id := 1; id <= size; id++ {
				uuid := ExecutionUUID(int64(id))
				stream.records = append(stream.records, []migrationRow{{values: []any{uuid, "captured-name"}}})
				sources[uuid] = fmt.Sprintf("MLMD execution %d", id)
			}
			require.NoError(t, stream.sync(ctx, db, mysqlMigration, sources, false))

			start := counter(t, "Com_select")
			require.NoError(t, stream.sync(ctx, db, mysqlMigration, sources, false))
			reads := counter(t, "Com_select") - start
			t.Logf("complete prefix of %d rows used %d SELECT statements", size, reads)
			require.LessOrEqual(t, reads, size/100+bits.Len(uint(size)))

			gap := stream.records[16][0].values[0]
			require.NoError(t, db.Exec("DELETE FROM resume_target WHERE UUID=?", gap).Error)
			start = counter(t, "Com_begin")
			require.NoError(t, stream.sync(ctx, db, mysqlMigration, sources, false))
			writes := counter(t, "Com_begin") - start
			t.Logf("interior-gap repair opened %d write transactions", writes)
			require.Equal(t, 1, writes)
			var name string
			require.NoError(t, db.Raw("SELECT Name FROM resume_target WHERE UUID=?", gap).Row().Scan(&name))
			require.Equal(t, "captured-name", name)

			require.NoError(t, db.Exec("UPDATE resume_target SET Name='conflicting' WHERE UUID=?", gap).Error)
			err := stream.sync(ctx, db, mysqlMigration, sources, false)
			require.ErrorContains(t, err, "MLMD execution 17 has conflicting migrated fields: Name")
		})
	}
}
