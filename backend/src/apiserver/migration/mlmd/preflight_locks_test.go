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
	"time"

	"github.com/stretchr/testify/require"
)

func TestMySQLTaskSwapLockCheckIgnoresInnoDBPurge(t *testing.T) {
	verifyTaskSwapLockCheckIgnoresInnoDBPurge(t, "KFP_MLMD_MYSQL_TEST_DSN", mysqlMigration)
}

func TestMariaDBTaskSwapLockCheckIgnoresInnoDBPurge(t *testing.T) {
	verifyTaskSwapLockCheckIgnoresInnoDBPurge(t, "KFP_MLMD_MARIADB_TEST_DSN", mariaDBMigration)
}

func verifyTaskSwapLockCheckIgnoresInnoDBPurge(t *testing.T, dsnVariable string, dialect migrationDialect) {
	connection, db := openResumeVerificationDatabase(t, dsnVariable)
	connection.SetMaxOpenConns(2)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, err := connection.ExecContext(ctx, "CREATE TABLE tasks (ID INT PRIMARY KEY AUTO_INCREMENT, Payload VARCHAR(255) NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)

	// A client session can hold a lock of the same type and duration as purge.
	handler, err := connection.Conn(ctx)
	require.NoError(t, err)
	// A session left checked out would keep its lock and block the schema cleanup.
	defer handler.Close()
	_, err = handler.ExecContext(ctx, "HANDLER tasks OPEN")
	require.NoError(t, err)
	lockedTable, err := dialect.findTaskSwapMetadataLock(ctx, db)
	require.NoError(t, err)
	require.Equal(t, "tasks", lockedTable, "a client HANDLER must still block the swap")
	_, err = handler.ExecContext(ctx, "HANDLER tasks CLOSE")
	require.NoError(t, err)
	require.NoError(t, handler.Close())

	const rows = 4000
	seed := "INSERT INTO tasks (Payload) VALUES " + strings.TrimSuffix(strings.Repeat("(REPEAT('x', 255)),", rows), ",")
	const purgeLocks = `SELECT COUNT(*) FROM performance_schema.metadata_locks l
		JOIN performance_schema.threads t ON t.THREAD_ID=l.OWNER_THREAD_ID
		WHERE l.OBJECT_TYPE='TABLE' AND l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME='tasks'
			AND t.TYPE='BACKGROUND' AND t.NAME LIKE 'thread/innodb/%'`
	// The check and this test sample the lock table at different instants, so
	// a sighting needs purge to hold the lock in the samples on both sides of
	// a check.
	const wantSightings = 10
	sightings := 0
	for sightings < wantSightings {
		// Committed deletes leave the rows for InnoDB to purge in the background.
		_, err = connection.ExecContext(ctx, seed)
		require.NoError(t, err, "InnoDB purge held the tasks metadata lock in only %d samples", sightings)
		_, err = connection.ExecContext(ctx, "DELETE FROM tasks")
		require.NoError(t, err)
		heldBefore := false
		for started := time.Now(); time.Since(started) < 300*time.Millisecond; {
			lockedTable, err = dialect.findTaskSwapMetadataLock(ctx, db)
			require.NoError(t, err)
			require.Empty(t, lockedTable, "no client session holds a lock; InnoDB purge is not a blocking transaction")
			var held int
			require.NoError(t, connection.QueryRowContext(ctx, purgeLocks).Scan(&held))
			if heldBefore && held > 0 {
				sightings++
			}
			heldBefore = held > 0
		}
	}
}
