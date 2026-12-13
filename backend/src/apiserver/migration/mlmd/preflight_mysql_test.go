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
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmdfixture"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func assertLegacyTasksUnchanged(t *testing.T, db *sql.DB, expectedRows int) {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE MLMDExecutionID IS NOT NULL`).Scan(&count))
	require.Equal(t, expectedRows, count)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME IN
		('mlmd_migration_state','tasks_migration_tmp','tasks_pre_migration','artifacts','artifact_tasks')`).Scan(&count))
	require.Zero(t, count, "preflight must fail before the first persistent write")
}

func TestMySQLMigrationPreflightChecksTaskSwapPermissions(t *testing.T) {
	ctx := t.Context()
	db, admin, config, schema := releasedDatabase(t)
	username, password := "mlmd_"+schema[len(schema)-12:], uuid.NewString()
	account := "'" + username + "'@'%'"
	_, err := admin.Exec("CREATE USER " + account + " IDENTIFIED BY '" + password + "'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec("DROP USER " + account)
		require.NoError(t, err)
	})
	_, err = admin.Exec("GRANT ALL ON `" + schema + "`.* TO " + account)
	require.NoError(t, err)
	_, err = admin.Exec("GRANT PROCESS ON *.* TO " + account)
	require.NoError(t, err)

	config.User, config.Passwd = username, password
	migrationDB, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	defer migrationDB.Close()
	fixture := sourceClient(t)
	endpoint := mlmdfixture.ServeMLMD(t, fixtureServer{fixtureClient: fixture})
	conn, err := mlmd.DialSource(endpoint, false)
	require.NoError(t, err)
	defer conn.Close()
	source := pb.NewMetadataStoreServiceClient(conn)

	const missingGrants = "SELECT on performance_schema.metadata_locks and performance_schema.setup_instruments"
	require.ErrorContains(t, mlmd.ValidateSource(ctx, migrationDB, source), missingGrants)
	_, err = mlmd.Migrate(ctx, fixture, migrationDB, fixtureMigrationOptions)
	require.ErrorContains(t, err, missingGrants)
	assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)

	for _, table := range []string{"metadata_locks", "setup_instruments"} {
		_, err := admin.Exec("GRANT SELECT ON performance_schema." + table + " TO " + account)
		require.NoError(t, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var taskID string
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT UUID FROM tasks LIMIT 1").Scan(&taskID))
	require.NoError(t, mlmd.ValidateSource(ctx, migrationDB, source), "preflight must allow locks held by the live service")
	require.NoError(t, tx.Rollback())
}

func TestMySQLMigrationPreflightCatalog(t *testing.T) {
	t.Run("foreign_key_collation", func(t *testing.T) {
		db, _, _, _ := scratchMySQLDatabase(t)
		_, err := db.Exec("ALTER DATABASE CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci")
		require.NoError(t, err)
		dump := string(releaseFixtureFile(t, "source.sql"))
		mlmdfixture.RestoreReleasedKFPDatabase(t, db, strings.ReplaceAll(dump, "utf8mb4_0900_ai_ci", "utf8mb4_unicode_ci"))

		_, err = mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
		require.ErrorContains(t, err, "run_details.UUID")
		require.ErrorContains(t, err, "utf8mb4_unicode_ci")
		assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)
	})

	t.Run("unknown_column", func(t *testing.T) {
		db, _, _, _ := scratchMySQLDatabase(t)
		fixture := readMigrationFixture(t)
		restorePinnedReleaseDatabase(t, db)
		_, err := db.Exec("ALTER TABLE tasks ADD COLUMN NewReportField VARCHAR(40)")
		require.NoError(t, err)
		_, err = db.Exec("UPDATE tasks SET NewReportField='extension-value' WHERE MLMDExecutionID=?", releasedProducerID)
		require.NoError(t, err)

		_, err = mlmd.Migrate(context.Background(), pinnedReleaseClient(t, fixture), db, fixtureMigrationOptions)
		require.ErrorContains(t, err, "NewReportField")
		assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)
		var value string
		require.NoError(t, db.QueryRow("SELECT NewReportField FROM tasks WHERE MLMDExecutionID=?", releasedProducerID).Scan(&value))
		require.Equal(t, "extension-value", value)
	})

	for _, crossSchema := range []bool{false, true} {
		t.Run(fmt.Sprintf("inbound_foreign_key_cross_schema_%t", crossSchema), func(t *testing.T) {
			db, _, _, schema := releasedDatabase(t)
			child, childSchema := db, schema
			if crossSchema {
				child, _, _, childSchema = scratchMySQLDatabase(t)
			}
			_, err := child.Exec(fmt.Sprintf(`CREATE TABLE extension_ref (TaskID varchar(191),
				CONSTRAINT extension_task_fk FOREIGN KEY (TaskID) REFERENCES %s.tasks(UUID))
				ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci`, schema))
			require.NoError(t, err)
			_, err = child.Exec(fmt.Sprintf("INSERT INTO extension_ref SELECT UUID FROM %s.tasks LIMIT 1", schema))
			require.NoError(t, err)

			_, err = mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
			require.ErrorContains(t, err, childSchema+".extension_ref")
			require.ErrorContains(t, err, "extension_task_fk")
			assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)
		})
	}

	t.Run("backup_inbound_foreign_key", func(t *testing.T) {
		ctx := context.Background()
		db, _ := releasedDatabaseWithMigrationBackup(t)
		_, err := db.Exec(`CREATE TABLE extension_ref (TaskID varchar(191), CONSTRAINT extension_backup_fk FOREIGN KEY (TaskID)
			REFERENCES tasks_pre_migration(UUID)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci`)
		require.NoError(t, err)

		_, err = mlmd.Migrate(ctx, nil, db, fixtureMigrationOptions)
		require.ErrorContains(t, err, "extension_backup_fk")
		require.ErrorContains(t, err, "tasks_pre_migration")
		var count int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks_pre_migration").Scan(&count))
		require.Equal(t, releasedLegacyTaskCount, count)
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks").Scan(&count))
		require.Equal(t, releasedTaskCount, count)
	})
}

func TestMySQLMigrationRejectsCompressedCachingColumnLayout(t *testing.T) {
	for _, table := range []string{"jobs", "run_details"} {
		t.Run(table, func(t *testing.T) {
			ctx := t.Context()
			db, _, _, _ := releasedDatabase(t)
			_, err := db.Exec("ALTER TABLE " + table + " ROW_FORMAT=COMPRESSED")
			require.NoError(t, err)
			_, err = db.Exec("ALTER TABLE " + table + " ADD COLUMN EnableCaching BOOLEAN NULL, ALGORITHM=INSTANT")
			require.ErrorContains(t, err, "ALGORITHM=INSTANT")

			fixture := sourceClient(t)
			endpoint := mlmdfixture.ServeMLMD(t, fixtureServer{fixtureClient: fixture})
			conn, err := mlmd.DialSource(endpoint, false)
			require.NoError(t, err)
			defer conn.Close()
			source := pb.NewMetadataStoreServiceClient(conn)

			const unsupported = "ROW_FORMAT=COMPRESSED"
			err = mlmd.ValidateSource(ctx, db, source)
			require.ErrorContains(t, err, table+".EnableCaching")
			require.ErrorContains(t, err, unsupported)
			_, err = mlmd.Migrate(ctx, fixture, db, fixtureMigrationOptions)
			require.ErrorContains(t, err, table+".EnableCaching")
			require.ErrorContains(t, err, unsupported)
			assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)

			// A compressed table is eligible when startup needs no column add.
			_, err = db.Exec("ALTER TABLE " + table + " ADD COLUMN EnableCaching BOOLEAN NULL")
			require.NoError(t, err)
			require.NoError(t, mlmd.ValidateSource(ctx, db, source))
		})
	}
}

func emptyReleasedDatabase(t *testing.T) *sql.DB {
	t.Helper()
	db, _, _, _ := releasedDatabase(t)
	// Finish both mutations and release their metadata locks before migration.
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(t.Context(), "DELETE FROM tasks; DELETE FROM run_details")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	return db
}

func TestMySQLMigrationPreflightSource(t *testing.T) {
	ctx := context.Background()
	fixture := readMigrationFixture(t)
	cases := []struct {
		name   string
		mutate func(fixtureClient) fixtureClient
	}{
		{name: "empty", mutate: func(fixtureClient) fixtureClient {
			return fixtureClient{executions: &pb.GetExecutionsResponse{}, artifacts: &pb.GetArtifactsResponse{}}
		}},
		{name: "wrong_owner_for_existing_id", mutate: func(source fixtureClient) fixtureClient {
			source.contexts[releasedProducerID] = source.contexts[10]
			return source
		}},
		{name: "partial_history", mutate: func(source fixtureClient) fixtureClient {
			source.executions.Executions = slices.DeleteFunc(source.executions.Executions, func(e *pb.Execution) bool { return e.GetId() == releasedProducerID })
			return source
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, _, _, _ := scratchMySQLDatabase(t)
			restorePinnedReleaseDatabase(t, db)
			_, err := mlmd.Migrate(ctx, tc.mutate(pinnedReleaseClient(t, fixture)), db, fixtureMigrationOptions)
			require.ErrorContains(t, err, "verify MLMD source")
			require.ErrorContains(t, err, fmt.Sprintf("execution %d", releasedProducerID))
			assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)

			report, err := mlmd.Migrate(ctx, pinnedReleaseClient(t, fixture), db, fixtureMigrationOptions)
			require.NoError(t, err)
			require.Equal(t, releasedTaskCount, report.Tasks)
			require.Equal(t, fixture.Assertions.Counts.Target["artifacts"], report.Artifacts)
			require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"], report.Links)
		})
	}

	t.Run("empty_installation", func(t *testing.T) {
		db := emptyReleasedDatabase(t)
		report, err := mlmd.Migrate(ctx, cases[0].mutate(fixtureClient{}), db, fixtureMigrationOptions)
		require.NoError(t, err)
		require.Zero(t, report.Tasks)
	})

	t.Run("empty_installation_with_orphan", func(t *testing.T) {
		db := emptyReleasedDatabase(t)

		const executionID int64 = 1
		source := fixtureClient{
			executions: &pb.GetExecutionsResponse{Executions: []*pb.Execution{{Id: proto.Int64(executionID), Type: proto.String("system.ContainerExecution")}}},
			artifacts:  &pb.GetArtifactsResponse{},
			events:     &pb.GetEventsByExecutionIDsResponse{},
			contexts: map[int64]*pb.GetContextsByExecutionResponse{
				executionID: {Contexts: []*pb.Context{{Type: proto.String("system.PipelineRun"), Name: proto.String("deleted-run")}}},
			},
		}
		report, err := mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
		require.NoError(t, err)
		require.Zero(t, report.Tasks)
		require.Equal(t, []mlmd.Skip{{Kind: "execution", ID: executionID, Reason: "PipelineRun context has no KFP run_details row"}}, report.Skipped)
	})

	t.Run("existing_runs_without_cache_references", func(t *testing.T) {
		db, _, _, _ := releasedDatabase(t)
		_, err := db.Exec("UPDATE tasks SET MLMDExecutionID=''")
		require.NoError(t, err)
		empty := fixtureClient{executions: &pb.GetExecutionsResponse{}, artifacts: &pb.GetArtifactsResponse{}}
		_, err = mlmd.Migrate(ctx, empty, db, fixtureMigrationOptions)
		require.ErrorContains(t, err, "no execution belongs to a persisted KFP run")
		assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)

		report, err := mlmd.Migrate(ctx, sourceClient(t), db, fixtureMigrationOptions)
		require.NoError(t, err)
		require.Equal(t, releasedTaskCount, report.Tasks)
	})
}

func TestMySQLMigrationPreflightDuplicateReference(t *testing.T) {
	ctx := context.Background()
	fixture := readMigrationFixture(t)
	for _, sameRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("same_run_%t", sameRun), func(t *testing.T) {
			db, _, _, _ := scratchMySQLDatabase(t)
			loadPinnedReleaseDatabase(t, db, fixture)
			_, err := db.Exec("UPDATE tasks SET StartedTimestamp=123 WHERE MLMDExecutionID=?", releasedProducerID)
			require.NoError(t, err)
			_, err = db.Exec(`INSERT INTO tasks
				(UUID,Namespace,PipelineName,RunUUID,PodName,MLMDExecutionID,CreatedTimestamp,StartedTimestamp,FinishedTimestamp,Fingerprint)
				SELECT 'duplicate-producer',t.Namespace,t.PipelineName,r.UUID,t.PodName,t.MLMDExecutionID,t.CreatedTimestamp,456,t.FinishedTimestamp,t.Fingerprint
				FROM tasks t JOIN run_details r ON (r.UUID=t.RunUUID)=? WHERE t.MLMDExecutionID=? LIMIT 1`, sameRun, releasedProducerID)
			require.NoError(t, err)
			report, err := mlmd.Migrate(ctx, pinnedReleaseClient(t, fixture), db, fixtureMigrationOptions)
			require.NoError(t, err)

			var started int64
			var key string
			require.NoError(t, db.QueryRow("SELECT StartedInSec,Fingerprint FROM tasks WHERE UUID=?", mlmd.ExecutionUUID(releasedProducerID)).Scan(&started, &key))
			if sameRun {
				require.Zero(t, started)
				require.Empty(t, key)
				require.Equal(t, 2, report.SkippedByReason["legacy_cache_row"]["ambiguous MLMD execution join"])
			} else {
				require.EqualValues(t, 123, started)
				require.NotEmpty(t, key)
				require.Contains(t, report.Skipped, mlmd.Skip{Kind: "legacy_cache_row", ID: releasedProducerID, Source: "duplicate-producer", Reason: "legacy cache row does not match the verified MLMD run or namespace"})
			}
		})
	}
}

func TestMySQLCapacityCheckUsesFreshTableStats(t *testing.T) {
	db, _, _, _ := scratchMySQLDatabase(t)
	db.SetMaxOpenConns(1)
	_, err := db.Exec(`CREATE TABLE tasks (
		UUID BIGINT PRIMARY KEY AUTO_INCREMENT, MLMDExecutionID VARCHAR(191), Payload MEDIUMTEXT NOT NULL
	) ENGINE=InnoDB STATS_PERSISTENT=1 STATS_AUTO_RECALC=1`)
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO tasks (Payload) VALUES ('small')")
	require.NoError(t, err)

	const expiry = 3600
	_, err = db.Exec("SET SESSION information_schema_stats_expiry = ?", expiry)
	require.NoError(t, err)
	var connectionID uint64
	require.NoError(t, db.QueryRow("SELECT CONNECTION_ID()").Scan(&connectionID))
	const tableSizeQuery = `SELECT DATA_LENGTH + INDEX_LENGTH FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'tasks'`
	tableBytes := func() uint64 {
		t.Helper()
		var size uint64
		require.NoError(t, db.QueryRow(tableSizeQuery).Scan(&size))
		return size
	}
	small := tableBytes()
	for range 8 {
		_, err := db.Exec("INSERT INTO tasks (Payload) SELECT REPEAT('x', 32768) FROM tasks")
		require.NoError(t, err)
	}
	_, err = db.Exec("SET SESSION information_schema_stats_expiry = 0")
	require.NoError(t, err)
	// InnoDB recalculates persistent statistics asynchronously. ANALYZE TABLE
	// would also refresh the INFORMATION_SCHEMA cache this test needs to bypass.
	statsCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var size uint64
		if assert.NoError(c, db.QueryRowContext(statsCtx, tableSizeQuery).Scan(&size)) {
			assert.Greater(c, size, small)
		}
	}, 30*time.Second, 100*time.Millisecond, "InnoDB did not publish the larger table size")
	fresh := tableBytes()
	_, err = db.Exec("SET SESSION information_schema_stats_expiry = ?", expiry)
	require.NoError(t, err)
	require.Equal(t, small, tableBytes(), "the statistics cache must still report the original size")

	assertSessionRestored := func() {
		t.Helper()
		var gotExpiry int
		var gotConnectionID uint64
		require.NoError(t, db.QueryRow("SELECT @@SESSION.information_schema_stats_expiry, CONNECTION_ID()").Scan(&gotExpiry, &gotConnectionID))
		require.Equal(t, expiry, gotExpiry)
		require.Equal(t, connectionID, gotConnectionID)
	}

	ctx := context.Background()
	budget := mlmd.DiskBudget{AvailableBytes: small + 2, MLMDDatabaseBytes: 1}
	report, err := mlmd.CheckDiskCapacity(ctx, db, budget)
	require.ErrorContains(t, err, "insufficient MySQL disk capacity")
	require.Equal(t, fresh, report.LegacyTasksBytes)
	require.Equal(t, fresh+2, report.RequiredBytes)
	assertSessionRestored()

	budget.AvailableBytes = fresh + 2
	report, err = mlmd.CheckDiskCapacity(ctx, db, budget)
	require.NoError(t, err)
	require.Equal(t, fresh, report.LegacyTasksBytes)
	assertSessionRestored()
}

func TestMySQLRejectsSplitMetricsOverDiskBudget(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	ctx := context.Background()
	// The retry uses the first estimate, so collect stable stats after restoring the dump.
	_, err := db.Exec("ANALYZE TABLE tasks")
	require.NoError(t, err)
	source := sourceClient(t)
	artifact := capturedMetricsArtifact(t, source)
	artifactID, metricURI := artifact.GetId(), artifact.GetUri()
	// Keep the record below the transaction ceiling so the disk check decides.
	const noteBytes = 240 << 10
	properties := artifact.GetCustomProperties()
	properties["note"] = &pb.Value{Value: &pb.Value_StringValue{StringValue: strings.Repeat("x", noteBytes)}}
	for i := range 30 {
		properties[fmt.Sprintf("metric_%02d", i)] = &pb.Value{Value: &pb.Value_DoubleValue{DoubleValue: float64(i)}}
	}

	options := fixtureMigrationOptions
	options.DiskBudget = mlmd.DiskBudget{AvailableBytes: 6 << 20, MLMDDatabaseBytes: 2 << 20}
	preliminary, err := mlmd.CheckDiskCapacity(ctx, db, options.DiskBudget)
	require.NoError(t, err)
	require.Less(t, preliminary.RequiredBytes, options.DiskBudget.AvailableBytes)

	var legacyCount int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks WHERE MLMDExecutionID <> ''").Scan(&legacyCount))
	require.Positive(t, legacyCount)
	report, err := mlmd.Migrate(ctx, source, db, options)
	require.ErrorContains(t, err, "insufficient MySQL disk capacity")
	require.NotNil(t, report.DiskCapacity)
	require.Equal(t, preliminary.RequiredBytes+report.DiskCapacity.SplitMetricReserveBytes, report.DiskCapacity.RequiredBytes)
	require.Greater(t, report.DiskCapacity.RequiredBytes, options.DiskBudget.AvailableBytes)
	var changedTables, remainingLegacyRows int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE()
		AND TABLE_NAME IN ('mlmd_migration_state', 'tasks_migration_tmp', 'tasks_pre_migration',
		'artifacts', 'artifact_tasks', 'mlmd_migration_complete')`).Scan(&changedTables))
	require.Zero(t, changedTables, "the disk check must precede migration writes")
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks WHERE MLMDExecutionID <> ''").Scan(&remainingLegacyRows))
	require.Equal(t, legacyCount, remainingLegacyRows)

	_, err = db.Exec("CREATE TABLE released_tasks LIKE tasks")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO released_tasks SELECT * FROM tasks")
	require.NoError(t, err)
	sufficient := options
	sufficient.DiskBudget.AvailableBytes = report.DiskCapacity.RequiredBytes
	_, err = mlmd.Migrate(ctx, source, db, sufficient)
	require.NoError(t, err)
	var metricRows, metadataRows int
	var storedMetadataBytes uint64
	require.NoError(t, db.QueryRow(`SELECT COUNT(*), SUM(OCTET_LENGTH(Metadata->>'$.note') = ?), SUM(JSON_STORAGE_SIZE(Metadata))
		FROM artifacts WHERE URI = ?`, noteBytes, metricURI).Scan(&metricRows, &metadataRows, &storedMetadataBytes))
	require.Equal(t, 32, metricRows)
	require.Equal(t, metricRows, metadataRows)
	require.Greater(t, storedMetadataBytes, options.DiskBudget.AvailableBytes)
	require.Greater(t, report.DiskCapacity.SplitMetricReserveBytes, storedMetadataBytes)
	var ids, links int
	primary := mlmd.ArtifactUUID(artifactID)
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM artifacts WHERE UUID IN (?, ?) AND URI = ?",
		primary, mlmd.MetricUUID(artifactID, "metric_29"), metricURI).Scan(&ids))
	require.Equal(t, 2, ids)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM artifact_tasks JOIN artifacts ON artifacts.UUID = ArtifactID
		WHERE artifacts.URI = ? AND ArtifactID = ?`, metricURI, primary).Scan(&links))
	require.Positive(t, links)

	// The plan-aware reserve, by itself, must still allow verified cleanup.
	_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
	require.NoError(t, err)
	_, err = db.Exec("UPDATE mlmd_migration_complete SET Evidence=NULL WHERE ID=1")
	require.NoError(t, err)
	_, err = mlmd.CheckDiskCapacity(ctx, db, options.DiskBudget)
	require.NoError(t, err)
	report, err = mlmd.Migrate(ctx, source, db, options)
	require.NoError(t, err)
	require.True(t, report.DiskCapacity.CleanupOnly)
	require.Positive(t, report.DiskCapacity.SplitMetricReserveBytes)
	var backups int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'tasks_pre_migration'`).Scan(&backups))
	require.Zero(t, backups)
}

func TestMySQLLowDiskResumeReportsSplitMetricReserve(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	ctx := t.Context()
	source := sourceClient(t)
	capturedMetricsArtifact(t, source).GetCustomProperties()["note"] = &pb.Value{
		Value: &pb.Value_StringValue{StringValue: strings.Repeat("x", 512<<10)},
	}
	_, err := db.Exec("CREATE TABLE released_tasks LIKE tasks")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO released_tasks SELECT * FROM tasks")
	require.NoError(t, err)
	_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
	require.NoError(t, err)
	_, err = db.Exec("DELETE FROM mlmd_migration_complete")
	require.NoError(t, err)
	var linkID string
	require.NoError(t, db.QueryRow("SELECT UUID FROM artifact_tasks WHERE ArtifactID=? LIMIT 1", mlmd.ArtifactUUID(releasedMetricsID)).Scan(&linkID))
	_, err = db.Exec("DELETE FROM artifact_tasks WHERE UUID=?", linkID)
	require.NoError(t, err)
	_, err = db.Exec("ANALYZE TABLE tasks_pre_migration")
	require.NoError(t, err)

	options := fixtureMigrationOptions
	options.DiskBudget.AvailableBytes = 1 << 20
	baseline, err := mlmd.CheckDiskCapacity(ctx, db, options.DiskBudget)
	require.ErrorContains(t, err, "insufficient MySQL disk capacity")
	report, err := mlmd.Migrate(ctx, source, db, options)
	require.ErrorContains(t, err, "missing during cleanup validation")
	require.NotNil(t, report.DiskCapacity)
	require.Positive(t, report.DiskCapacity.SplitMetricReserveBytes, "first refusal must include the split-metric reserve")
	require.Equal(t, baseline.RequiredBytes+report.DiskCapacity.SplitMetricReserveBytes, report.DiskCapacity.RequiredBytes)
	require.ErrorContains(t, err, fmt.Sprintf("at least %d bytes required", report.DiskCapacity.RequiredBytes))
	var links, backups int
	const linkCount = "SELECT COUNT(*) FROM artifact_tasks WHERE UUID=?"
	const backupCount = "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_pre_migration'"
	require.NoError(t, db.QueryRow(linkCount, linkID).Scan(&links))
	require.Zero(t, links)
	require.NoError(t, db.QueryRow(backupCount).Scan(&backups))
	require.Equal(t, 1, backups)

	options.DiskBudget.AvailableBytes = report.DiskCapacity.RequiredBytes
	_, err = mlmd.Migrate(ctx, source, db, options)
	require.NoError(t, err, "the first reported budget must allow the retry")
	require.NoError(t, db.QueryRow(linkCount, linkID).Scan(&links))
	require.Equal(t, 1, links)
	require.NoError(t, db.QueryRow(backupCount).Scan(&backups))
	require.Zero(t, backups)
}

func TestMySQLRecoversCleanupWithLowDisk(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	ctx := context.Background()
	source := sourceClient(t)
	_, err := db.Exec("CREATE TABLE released_tasks LIKE tasks")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO released_tasks SELECT * FROM tasks")
	require.NoError(t, err)
	options := fixtureMigrationOptions
	options.DiskBudget.AvailableBytes = 1 << 20
	_, err = mlmd.Migrate(ctx, source, db, options)
	require.ErrorContains(t, err, "insufficient MySQL disk capacity")
	_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	expected := readNativeRows(t, db)
	_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
	require.NoError(t, err)
	// Exercise source-backed verification with the legacy ID-only marker.
	_, err = db.Exec("UPDATE mlmd_migration_complete SET Evidence=NULL WHERE ID=1")
	require.NoError(t, err)

	var taskID, displayName string
	require.NoError(t, db.QueryRow("SELECT UUID,DisplayName FROM tasks LIMIT 1").Scan(&taskID, &displayName))
	_, err = db.Exec("UPDATE tasks SET DisplayName='contradictory' WHERE UUID=?", taskID)
	require.NoError(t, err)
	_, err = mlmd.Migrate(ctx, source, db, options)
	require.ErrorContains(t, err, "conflicting migrated fields: DisplayName")
	var backups int
	backupCount := "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_pre_migration'"
	require.NoError(t, db.QueryRow(backupCount).Scan(&backups))
	require.Equal(t, 1, backups)
	_, err = db.Exec("UPDATE tasks SET DisplayName=? WHERE UUID=?", displayName, taskID)
	require.NoError(t, err)

	_, err = db.Exec("CREATE TABLE saved_links AS SELECT * FROM artifact_tasks")
	require.NoError(t, err)
	_, err = db.Exec("DELETE FROM artifact_tasks")
	require.NoError(t, err)
	_, err = mlmd.Migrate(ctx, source, db, options)
	require.ErrorContains(t, err, "missing during cleanup validation")
	require.NoError(t, db.QueryRow(backupCount).Scan(&backups))
	require.Equal(t, 1, backups)
	var links int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM artifact_tasks").Scan(&links))
	require.Zero(t, links, "low-disk validation must not copy missing rows")
	_, err = db.Exec("INSERT INTO artifact_tasks SELECT * FROM saved_links")
	require.NoError(t, err)

	report, err := mlmd.Migrate(ctx, source, db, options)
	require.NoError(t, err)
	require.Equal(t, releasedTaskCount, report.Tasks)
	require.True(t, report.DiskCapacity.CleanupOnly)
	require.Equal(t, expected, readNativeRows(t, db))
	require.NoError(t, db.QueryRow(backupCount).Scan(&backups))
	require.Zero(t, backups)
}

func capturedMetricsArtifact(t *testing.T, source fixtureClient) *pb.Artifact {
	t.Helper()
	artifacts := source.artifacts.GetArtifacts()
	index := slices.IndexFunc(artifacts, func(artifact *pb.Artifact) bool {
		return artifact.GetId() == releasedMetricsID
	})
	require.NotEqual(t, -1, index)
	return artifacts[index]
}

func TestMySQLRejectsOversizedArtifactBeforeWrites(t *testing.T) {
	for _, test := range []struct {
		name      string
		noteBytes int
		metrics   int
		wantRows  int
	}{
		{name: "encoded bytes", noteBytes: 512 << 10, metrics: 30, wantRows: 32},
		{name: "destination rows", metrics: 99, wantRows: 101},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, _, _, _ := releasedDatabase(t)
			source := sourceClient(t)
			artifact := capturedMetricsArtifact(t, source)
			properties := artifact.GetCustomProperties()
			properties["note"] = &pb.Value{Value: &pb.Value_StringValue{StringValue: strings.Repeat("x", test.noteBytes)}}
			for i := range test.metrics {
				properties[fmt.Sprintf("metric_%02d", i)] = &pb.Value{Value: &pb.Value_DoubleValue{DoubleValue: float64(i)}}
			}
			options := fixtureMigrationOptions
			options.DiskBudget = mlmd.DiskBudget{}
			options.SkipCapacityCheck = true
			var legacyRows int
			require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks WHERE MLMDExecutionID IS NOT NULL").Scan(&legacyRows))

			_, err := mlmd.Migrate(t.Context(), source, db, options)
			require.ErrorContains(t, err, "exceeds the artifact transaction limit")
			require.ErrorContains(t, err, fmt.Sprintf("MLMD artifact %d", artifact.GetId()))
			require.ErrorContains(t, err, fmt.Sprintf("%d destination rows", test.wantRows))
			require.ErrorContains(t, err, "estimated bytes")
			assertLegacyTasksUnchanged(t, db, legacyRows)
		})
	}
}

func TestMySQLWideMetricArtifactRemainsAtomicOnRetry(t *testing.T) {
	db, _, _, schema := releasedDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	source := sourceClient(t)
	artifact := capturedMetricsArtifact(t, source)
	properties := artifact.GetCustomProperties()
	properties["note"] = &pb.Value{Value: &pb.Value_StringValue{StringValue: strings.Repeat("x", 240<<10)}}
	for i := range 30 {
		properties[fmt.Sprintf("metric_%02d", i)] = &pb.Value{Value: &pb.Value_DoubleValue{DoubleValue: float64(i)}}
	}

	// Save the legacy table so the retry can start from an interrupted copy.
	_, err := db.Exec("CREATE TABLE released_tasks LIKE tasks; INSERT INTO released_tasks SELECT * FROM tasks")
	require.NoError(t, err)
	_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	clean := readNativeRows(t, db)
	_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
	require.NoError(t, err)
	_, err = db.Exec("DELETE FROM artifacts WHERE URI=?", artifact.GetUri())
	require.NoError(t, err)

	gate, marker := schema+"-gate", schema+"-marker"
	control, err := db.Conn(ctx)
	require.NoError(t, err)
	defer control.Close()
	var locked int
	require.NoError(t, control.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", gate).Scan(&locked))
	require.Equal(t, 1, locked)
	defer func() { _, _ = control.ExecContext(ctx, "DO RELEASE_LOCK(?)", gate) }()
	lastMetric := mlmd.MetricUUID(artifact.GetId(), "metric_29")
	_, err = db.Exec(fmt.Sprintf(`CREATE TRIGGER interrupt_metric_copy BEFORE INSERT ON artifacts FOR EACH ROW
		BEGIN IF NEW.UUID = '%s' THEN
			DO GET_LOCK('%s', 0);
			DO GET_LOCK('%s', 10);
			DO RELEASE_LOCK('%s');
			DO RELEASE_LOCK('%s');
			SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'metric copy interrupted';
		END IF; END`, lastMetric, marker, gate, gate, marker))
	require.NoError(t, err)
	result := make(chan error, 1)
	go func() {
		_, err := mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
		result <- err
	}()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var writer sql.NullInt64
		assert.NoError(c, control.QueryRowContext(ctx, "SELECT IS_USED_LOCK(?)", marker).Scan(&writer))
		assert.True(c, writer.Valid, "migration must reach the final metric INSERT")
	}, 5*time.Second, 20*time.Millisecond)
	var visibleRows int
	const countRows = "SELECT COUNT(*) FROM artifacts WHERE URI=?"
	require.NoError(t, control.QueryRowContext(ctx, countRows, artifact.GetUri()).Scan(&visibleRows))
	require.Zero(t, visibleRows, "a separate connection must see no partial artifact before commit")
	_, err = control.ExecContext(ctx, "DO RELEASE_LOCK(?)", gate)
	require.NoError(t, err)
	select {
	case err := <-result:
		require.ErrorContains(t, err, "metric copy interrupted")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, control.QueryRowContext(ctx, countRows, artifact.GetUri()).Scan(&visibleRows))
	require.Zero(t, visibleRows, "interruption must roll back all split rows")
	_, err = db.Exec("DROP TRIGGER interrupt_metric_copy")
	require.NoError(t, err)
	_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.NoError(t, control.QueryRowContext(ctx, countRows, artifact.GetUri()).Scan(&visibleRows))
	require.Equal(t, 32, visibleRows)
	require.Equal(t, clean, readNativeRows(t, db))
}
