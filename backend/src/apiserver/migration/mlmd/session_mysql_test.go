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

package mlmd_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMySQLMigrationLockPerDatabase(t *testing.T) {
	first, _, _, firstName := releasedDatabase(t)
	second, _, _, _ := releasedDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	entered := make(chan struct{})
	resume := make(chan struct{})
	announce := sync.OnceFunc(func() { close(entered) })
	unblock := sync.OnceFunc(func() { close(resume) })
	client := observedExecutionReadClient{fixtureClient: sourceClient(t), observe: func(ctx context.Context) error {
		announce()
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	finished := make(chan struct{})
	var firstErr error
	go func() {
		defer close(finished)
		_, firstErr = mlmd.Migrate(ctx, client, first, fixtureMigrationOptions)
	}()
	defer func() {
		unblock()
		<-finished
	}()
	select {
	case <-entered:
	case <-finished:
		t.Fatalf("first migration finished before holding its lock: %v", firstErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// A separate migration must complete while the first holds its lock.
	report, err := mlmd.Migrate(ctx, sourceClient(t), second, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, releasedTaskCount, report.Tasks)

	// The first migration remains paused while the second waits for its lock.
	_, err = mlmd.Migrate(ctx, sourceClient(t), first, fixtureMigrationOptions)
	require.ErrorContains(t, err, "already in progress")

	unblock()
	<-finished
	require.NoError(t, firstErr)
	lockName := testMigrationLockName(firstName)
	contender, err := first.Conn(ctx)
	require.NoError(t, err)
	defer contender.Close()
	var acquired int
	require.NoError(t, contender.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", lockName).Scan(&acquired))
	require.Equal(t, 1, acquired)
	require.NoError(t, contender.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&acquired))
	require.Equal(t, 1, acquired)
}

func testMigrationLockName(database string) string {
	sum := sha256.Sum256([]byte(database))
	return fmt.Sprintf("kfp:mlmd-migration:%x", sum[:20])
}

func TestMySQLMigrationLockRequiresDestination(t *testing.T) {
	_, _, config, _ := scratchMySQLDatabase(t)
	config.DBName = ""
	db, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	defer db.Close()

	_, err = mlmd.Migrate(context.Background(), nil, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "select a destination MySQL database before migrating")
}

func TestMySQLMigrationRetriesLostRenameResponse(t *testing.T) {
	testMigrationLostDDLResponse(t, "RENAME TABLE tasks TO tasks_pre_migration, tasks_migration_tmp TO tasks")
}

func TestMySQLMigrationRetriesLostDropResponse(t *testing.T) {
	testMigrationLostDDLResponse(t, "DROP TABLE tasks_pre_migration")
}

func TestMySQLCutoverLateMetadataLock(t *testing.T) {
	// The recovery test allows the one-second server timeout plus scheduling margin.
	verifyLateMetadataLock(t, 1250*time.Millisecond)
}

func verifyLateMetadataLock(t *testing.T, budget time.Duration) {
	t.Helper()
	db, _, config, schema := releasedDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var taskID, runID, experimentID string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT UUID, RunUUID FROM tasks ORDER BY UUID LIMIT 1").Scan(&taskID, &runID))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT ExperimentUUID FROM run_details WHERE UUID=?", runID).Scan(&experimentID))
	reader, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer reader.Rollback()

	fault := &ddlResponseFault{
		statement: "RENAME TABLE tasks TO tasks_pre_migration, tasks_migration_tmp TO tasks",
		beforeStatement: func() error {
			// The engine has already checked metadata locks. Acquire the
			// blocker before the driver sends the rename packet to MySQL.
			var id string
			return reader.QueryRowContext(ctx, "SELECT UUID FROM tasks WHERE UUID=?", taskID).Scan(&id)
		},
	}
	migrationDB := openDDLTestDatabase(t, config, fault)
	source := sourceClient(t)
	finished := make(chan struct{})
	var migrationErr error
	go func() {
		defer close(finished)
		_, migrationErr = mlmd.Migrate(ctx, source, migrationDB, fixtureMigrationOptions)
	}()
	defer func() {
		cancel()
		<-finished
	}()

	// Check the actual DDL session while it is blocked, before the migrator
	// restores lock_wait_timeout and returns the connection to its pool.
	var threadID uint64
	var lockWait int
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		err := db.QueryRowContext(ctx, `SELECT t.THREAD_ID, v.VARIABLE_VALUE
			FROM performance_schema.threads t
			JOIN performance_schema.variables_by_thread v ON v.THREAD_ID=t.THREAD_ID
			WHERE t.PROCESSLIST_DB=? AND t.PROCESSLIST_STATE='Waiting for table metadata lock'
			AND t.PROCESSLIST_INFO=? AND v.VARIABLE_NAME='lock_wait_timeout'`, schema, fault.statement).Scan(&threadID, &lockWait)
		assert.NoError(c, err)
	}, 10*time.Second, 10*time.Millisecond, "the real migration must send the rename after the blocker is acquired")
	assert.Equal(t, 1, lockWait, "the DDL session must cap the metadata lock wait at one second")

	// Allow the writes to complete after the bounded DDL wait so the test
	// records their actual latency, even when qualification misses its budget.
	results := probeForegroundCutoverWrites(t, ctx, db, 5*time.Second, experimentID, taskID, runID)
	<-finished
	// The Performance Schema timer is in picoseconds. History may be disabled
	// or evicted, so keep the client-side budget check independent of it.
	var nanos int64
	err = db.QueryRowContext(ctx, `SELECT TIMER_WAIT DIV 1000 FROM performance_schema.events_statements_history
		WHERE THREAD_ID=? AND SQL_TEXT=? AND MYSQL_ERRNO=1205 ORDER BY EVENT_ID DESC LIMIT 1`, threadID, fault.statement).Scan(&nanos)
	if err != nil {
		t.Logf("RENAME server timing unavailable for thread %d: %v", threadID, err)
	} else {
		t.Logf("RENAME thread=%d lock_wait_timeout=%ds server elapsed=%s foreground budget=%s", threadID, lockWait, time.Duration(nanos), budget)
	}
	require.ErrorContains(t, migrationErr, "MySQL lock wait expired during MLMD migration")
	require.Equal(t, 1, fault.statements, "the migrator must leave retry to the operator")
	var staged int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks_migration_tmp").Scan(&staged))
	require.Equal(t, releasedTaskCount, staged)
	state, err := mlmd.ClassifyStartup(ctx, db, "mysql")
	require.NoError(t, err)
	require.Equal(t, mlmd.MigrationRequired, state)
	require.NoError(t, reader.Rollback())

	report, err := mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, releasedTaskCount, report.Tasks)
	for _, table := range []string{"experiments", "tasks", "run_details"} {
		result := results[table]
		assert.NoError(t, result.err, "%s update must finish while the blocker is still open", table)
		assert.EqualValues(t, 1, result.rows, table)
		assert.LessOrEqual(t, result.elapsed, budget, "%s update exceeded the foreground write budget", table)
	}
}

func testMigrationLostDDLResponse(t *testing.T, statement string) {
	t.Helper()
	clean, _, _, _ := releasedDatabase(t)
	expectedReport, err := mlmd.Migrate(context.Background(), sourceWithUnsupportedExecution(t), clean, fixtureMigrationOptions)
	require.NoError(t, err)
	require.NotEmpty(t, expectedReport.Skipped)
	expected := readNativeRows(t, clean)

	for _, test := range []struct {
		name     string
		applied  bool
		attempts int
	}{
		{name: "unapplied", attempts: 2},
		{name: "applied", applied: true, attempts: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, _, config, _ := releasedDatabase(t)
			fault := &ddlResponseFault{statement: statement, applied: test.applied}
			retryingDB := openDDLTestDatabase(t, config, fault)

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			report, err := mlmd.Migrate(ctx, sourceWithUnsupportedExecution(t), retryingDB, fixtureMigrationOptions)
			require.NoError(t, fault.injectErr, "verify the server acknowledged the applied DDL")
			require.True(t, fault.injected, "the test must lose a response before asserting recovery")
			require.NoError(t, err)
			require.Equal(t, test.attempts, fault.statements)
			require.Len(t, fault.lockSessions, 2)
			require.NotEqual(t, fault.lockSessions[0], fault.lockSessions[1])
			require.Equal(t, expectedReport.Skipped, report.Skipped)
			require.Equal(t, expectedReport.SkippedByKind, report.SkippedByKind)
			require.Equal(t, expectedReport.SkippedByReason, report.SkippedByReason)
			require.Equal(t, expectedReport.Warnings, report.Warnings)
			require.Equal(t, expectedReport.MigratedByKind, report.MigratedByKind)
			require.Equal(t, expected, readNativeRows(t, db))
			var staging int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES
				WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME IN ('tasks_pre_migration', 'tasks_migration_tmp')`).Scan(&staging))
			require.Zero(t, staging)
		})
	}
}

func openDDLTestDatabase(t *testing.T, config mysql.Config, fault *ddlResponseFault) *sql.DB {
	t.Helper()
	originalNetwork := config.Net
	config.Net = "kfp-test-ddl-" + t.Name()
	config.InterpolateParams = true
	require.NoError(t, config.Apply(mysql.EnableCompression(false)))
	config.TLS, config.TLSConfig = nil, ""
	mysql.RegisterDialContext(config.Net, func(ctx context.Context, addr string) (net.Conn, error) {
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, originalNetwork, addr)
		if err != nil {
			return nil, err
		}
		fault.connections++
		return &ddlTestConn{Conn: conn, fault: fault, connectionID: fault.connections}, nil
	})
	t.Cleanup(func() { mysql.DeregisterDialContext(config.Net) })
	connector, err := mysql.NewConnector(&config)
	require.NoError(t, err)
	db := sql.OpenDB(connector)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

type ddlResponseFault struct {
	statement       string
	beforeStatement func() error
	applied         bool
	injected        bool
	injectErr       error
	connections     int
	statements      int
	lockSessions    []int
}

type ddlTestConn struct {
	net.Conn
	fault        *ddlResponseFault
	connectionID int
	dropResponse bool
}

func (c *ddlTestConn) Write(packet []byte) (int, error) {
	// The uncompressed MySQL packet has a four-byte header and a COM_QUERY
	// command byte. Scope the fault to the migration statement under test.
	if len(packet) > 5 && packet[3] == 0 && packet[4] == 3 {
		query := packet[5:]
		if bytes.HasPrefix(query, []byte("SELECT GET_LOCK(")) {
			c.fault.lockSessions = append(c.fault.lockSessions, c.connectionID)
		}
		if string(query) == c.fault.statement {
			c.fault.statements++
			if c.fault.beforeStatement != nil {
				if err := c.fault.beforeStatement(); err != nil {
					return 0, err
				}
				return c.Conn.Write(packet)
			}
			if !c.fault.injected {
				c.fault.injected = true
				c.dropResponse = true
				if !c.fault.applied {
					return len(packet), nil
				}
			}
		}
	}
	return c.Conn.Write(packet)
}

func (c *ddlTestConn) Read(buffer []byte) (int, error) {
	if !c.dropResponse {
		return c.Conn.Read(buffer)
	}
	c.dropResponse = false
	if c.fault.applied {
		var reply [5]byte
		_, err := io.ReadFull(c.Conn, reply[:])
		if err == nil && reply[4] != 0 {
			err = fmt.Errorf("expected MySQL OK packet, got 0x%02x", reply[4])
		}
		c.fault.injectErr = err
	}
	_ = c.Close()
	return 0, io.EOF
}
