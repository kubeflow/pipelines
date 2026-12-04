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
			originalNetwork := config.Net
			config.Net = "kfp-test-lost-ddl-response"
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
			retryingDB := sql.OpenDB(connector)
			t.Cleanup(func() { require.NoError(t, retryingDB.Close()) })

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

type ddlResponseFault struct {
	statement    string
	applied      bool
	injected     bool
	injectErr    error
	connections  int
	statements   int
	lockSessions []int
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
