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
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmdfixture"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const (
	mariaDBTestDSN           = "KFP_MLMD_MARIADB_TEST_DSN"
	mariaDBSmallPagesTestDSN = "KFP_MLMD_MARIADB_SMALL_PAGES_TEST_DSN"
)

func releasedMariaDB(t *testing.T, dsnVariable string) (*sql.DB, string) {
	t.Helper()
	db, _, _, schema := scratchMigrationDatabase(t, dsnVariable)
	var version string
	require.NoError(t, db.QueryRow("SELECT VERSION()").Scan(&version))
	require.Contains(t, version, "MariaDB")
	restorePinnedReleaseDatabaseForMariaDB(t, db)
	return db, schema
}

func restorePinnedReleaseDatabaseForMariaDB(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.Exec("ALTER DATABASE CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci")
	require.NoError(t, err)
	dump := string(releaseFixtureFile(t, "source.sql"))
	mlmdfixture.RestoreReleasedKFPDatabase(t, db, strings.ReplaceAll(dump, "utf8mb4_0900_ai_ci", "utf8mb4_general_ci"))
}

func TestMariaDBReleasedSchemaMigration(t *testing.T) {
	db, _ := releasedMariaDB(t, mariaDBTestDSN)
	ctx := context.Background()
	fixture := readMigrationFixture(t)
	client := pinnedReleaseClient(t, fixture)
	options := fixtureMigrationOptions
	options.MultiUser = true

	capacity, err := mlmd.CheckDiskCapacity(ctx, db, options.DiskBudget)
	require.NoError(t, err)
	require.Positive(t, capacity.LegacyTasksBytes)
	lowCapacity := options
	lowCapacity.DiskBudget.AvailableBytes = 1
	_, err = mlmd.Migrate(ctx, client, db, lowCapacity)
	require.ErrorContains(t, err, "disk capacity")
	assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)

	_, err = db.Exec("CREATE TABLE released_tasks LIKE tasks")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO released_tasks SELECT * FROM tasks")
	require.NoError(t, err)

	// A reader on the foreign-key parent must block the swap without queuing DDL.
	reader, err := db.Begin()
	require.NoError(t, err)
	defer reader.Rollback()
	var runs int
	require.NoError(t, reader.QueryRow("SELECT COUNT(*) FROM run_details").Scan(&runs))
	_, err = mlmd.Migrate(ctx, client, db, options)
	require.ErrorContains(t, err, "metadata lock on run_details")
	require.NoError(t, reader.Rollback())

	report, err := mlmd.Migrate(ctx, client, db, options)
	require.NoError(t, err)
	require.Equal(t, fixture.Assertions.Counts.Target["tasks"], report.Tasks)
	require.Equal(t, fixture.Assertions.Counts.Target["artifacts"], report.Artifacts)
	require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"], report.Links)

	repeated, err := mlmd.Migrate(ctx, nil, db, options)
	require.NoError(t, err)
	require.Equal(t, report.Tasks, repeated.Tasks)
	require.Equal(t, report.Artifacts, repeated.Artifacts)
	require.Equal(t, report.Links, repeated.Links)
	var indexType string
	require.NoError(t, db.QueryRow(`SELECT INDEX_TYPE FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='artifact_tasks' AND INDEX_NAME='UniqueLink' LIMIT 1`).Scan(&indexType))
	require.Equal(t, "BTREE", indexType)

	for _, table := range []string{"tasks", "artifact_tasks"} {
		var collation string
		require.NoError(t, db.QueryRow(`SELECT COLLATION_NAME FROM information_schema.COLUMNS
			WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND COLUMN_NAME='RunUUID'`, table).Scan(&collation))
		require.Equal(t, "utf8mb4_general_ci", collation)
	}

	// Recreate the state left after cutover but before the backup was dropped.
	_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
	require.NoError(t, err)
	const recreateLinkIndex = `ALTER TABLE artifact_tasks DROP INDEX UniqueLink,
		ADD UNIQUE INDEX UniqueLink (ArtifactID,TaskID,Type,Iteration,ArtifactKey) USING `
	_, err = db.Exec(recreateLinkIndex + "HASH")
	require.NoError(t, err)
	_, err = mlmd.Migrate(ctx, client, db, options)
	require.ErrorContains(t, err, "index UniqueLink")
	_, err = db.Exec(recreateLinkIndex + "BTREE")
	require.NoError(t, err)
	const changeKeyCollation = `ALTER TABLE artifact_tasks MODIFY COLUMN ArtifactKey varchar(191) COLLATE %s NOT NULL DEFAULT ''`
	_, err = db.Exec(fmt.Sprintf(changeKeyCollation, "utf8mb4_unicode_ci"))
	require.NoError(t, err)
	_, err = mlmd.Migrate(ctx, client, db, options)
	require.ErrorContains(t, err, "ArtifactKey has collation")
	_, err = db.Exec(fmt.Sprintf(changeKeyCollation, "utf8mb4_unicode_nopad_ci"))
	require.NoError(t, err)

	var taskID, pods string
	require.NoError(t, db.QueryRow("SELECT UUID, pods FROM tasks ORDER BY UUID LIMIT 1").Scan(&taskID, &pods))
	_, err = db.Exec("UPDATE tasks SET pods=JSON_ARRAY('conflicting-pod') WHERE UUID=?", taskID)
	require.NoError(t, err)
	_, err = mlmd.Migrate(ctx, client, db, lowCapacity)
	require.ErrorContains(t, err, "conflicting migrated fields: pods")
	var legacyCount int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks_pre_migration").Scan(&legacyCount))
	require.Equal(t, releasedLegacyTaskCount, legacyCount)

	_, err = db.Exec("UPDATE tasks SET pods=? WHERE UUID=?", "  "+pods+"  ", taskID)
	require.NoError(t, err)
	// Simulate an interrupted migration before completion evidence was recorded.
	_, err = db.Exec("DELETE FROM mlmd_migration_complete")
	require.NoError(t, err)
	resumed, err := mlmd.Migrate(ctx, client, db, lowCapacity)
	require.NoError(t, err)
	require.True(t, resumed.DiskCapacity.CleanupOnly)
	require.Equal(t, report.Tasks, resumed.Tasks)
	var backupCount int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_pre_migration'`).Scan(&backupCount))
	require.Zero(t, backupCount)
}

func TestMariaDBMigrationRejectsCrossSchemaForeignKey(t *testing.T) {
	db, schema := releasedMariaDB(t, mariaDBTestDSN)
	child, _, _, _ := scratchMigrationDatabase(t, mariaDBTestDSN)
	_, err := child.Exec(fmt.Sprintf(`CREATE TABLE child (
		TaskUUID varchar(191), CONSTRAINT fk_external_tasks FOREIGN KEY (TaskUUID) REFERENCES %s.tasks(UUID)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci`, schema))
	require.NoError(t, err)

	_, err = mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "inbound foreign key fk_external_tasks")
	assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)
}

func TestMariaDBCapacityWithStaleStatistics(t *testing.T) {
	db, _ := releasedMariaDB(t, mariaDBTestDSN)
	_, err := db.Exec("ALTER TABLE tasks STATS_PERSISTENT=1 STATS_AUTO_RECALC=0")
	require.NoError(t, err)
	var before uint64
	query := `SELECT DATA_LENGTH + INDEX_LENGTH FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks'`
	require.NoError(t, db.QueryRow(query).Scan(&before))
	_, err = db.Exec("UPDATE tasks SET Payload=REPEAT('x', 4194304) LIMIT 1")
	require.NoError(t, err)
	var after uint64
	require.NoError(t, db.QueryRow(query).Scan(&after))
	require.Equal(t, before, after, "the regression requires stale catalog statistics")

	options := fixtureMigrationOptions
	options.DiskBudget.AvailableBytes = after + 2*options.DiskBudget.MLMDDatabaseBytes
	_, err = mlmd.Migrate(context.Background(), sourceClient(t), db, options)
	require.ErrorContains(t, err, "insufficient MySQL disk capacity")
	assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)
}

func TestMariaDBCapacityWithReadOnlyAccount(t *testing.T) {
	db, admin, config, schema := scratchMigrationDatabase(t, mariaDBTestDSN)
	_, err := db.Exec("CREATE TABLE run_details (UUID VARCHAR(191) PRIMARY KEY); CREATE TABLE tasks (MLMDExecutionID VARCHAR(24)) ENGINE=InnoDB")
	require.NoError(t, err)
	account := "'" + schema + "'@'%'"
	const password = "capacity-test"
	_, err = admin.Exec("CREATE USER " + account + " IDENTIFIED BY '" + password + "'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec("DROP USER " + account)
		require.NoError(t, err)
	})
	_, err = admin.Exec("GRANT SELECT ON `" + schema + "`.* TO " + account)
	require.NoError(t, err)
	config.User, config.Passwd = schema, password
	reader, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })

	ctx := context.Background()
	budget := fixtureMigrationOptions.DiskBudget
	_, err = mlmd.CheckDiskCapacity(ctx, reader, budget)
	require.ErrorContains(t, err, "PROCESS")
	budget.MeasuredLegacyTasksBytes = 8 << 20
	capacity, err := mlmd.CheckDiskCapacity(ctx, reader, budget)
	require.NoError(t, err)
	require.Equal(t, budget.MeasuredLegacyTasksBytes, capacity.LegacyTasksBytes)
	require.Equal(t, budget.MeasuredLegacyTasksBytes+2*budget.MLMDDatabaseBytes, capacity.RequiredBytes)
	budget.AvailableBytes = capacity.RequiredBytes - 1
	_, err = mlmd.CheckDiskCapacity(ctx, reader, budget)
	require.ErrorContains(t, err, "insufficient MySQL disk capacity")
}

func TestMariaDBMigrationPreservesTrailingSpaceArtifactKeys(t *testing.T) {
	db, _ := releasedMariaDB(t, mariaDBTestDSN)
	fixture := readMigrationFixture(t)
	client := pinnedReleaseClient(t, fixture)
	for _, event := range client.events.Events {
		if event.GetType() == pb.Event_OUTPUT && len(event.GetPath().GetSteps()) == 1 && event.GetPath().GetSteps()[0].GetKey() != "" {
			alias := proto.CloneOf(event)
			alias.Path = namedEventPath(event.GetPath().GetSteps()[0].GetKey() + " ")
			client.events.Events = append(client.events.Events, alias)
			break
		}
	}
	options := fixtureMigrationOptions
	options.MultiUser = true
	report, err := mlmd.Migrate(context.Background(), client, db, options)
	require.NoError(t, err)
	require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"]+1, report.Links)
	repeated, err := mlmd.Migrate(context.Background(), nil, db, options)
	require.NoError(t, err)
	require.Equal(t, report.Links, repeated.Links)
}

func TestMariaDBMigrationPreflightWithSmallPagesAndSharedSpace(t *testing.T) {
	db, _, _, _ := scratchMigrationDatabase(t, mariaDBSmallPagesTestDSN)
	var pageSize, filePerTable int
	require.NoError(t, db.QueryRow("SELECT @@innodb_page_size, @@innodb_file_per_table").Scan(&pageSize, &filePerTable))
	require.Equal(t, 8192, pageSize)
	require.Zero(t, filePerTable)
	_, err := db.Exec(`CREATE TABLE run_details (UUID varchar(191) PRIMARY KEY)
		ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci`)
	require.NoError(t, err)
	// The preflight needs only the released task schema and its run reference.
	const taskPrefix = "CREATE TABLE `tasks` ("
	_, remainder, found := strings.Cut(string(releaseFixtureFile(t, "source.sql")), taskPrefix)
	require.True(t, found)
	definition, _, found := strings.Cut(remainder, ";\n")
	require.True(t, found)
	_, err = db.Exec(taskPrefix + strings.ReplaceAll(definition, "utf8mb4_0900_ai_ci", "utf8mb4_general_ci"))
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO run_details VALUES ('run')")
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO tasks (UUID, Namespace, PipelineName, RunUUID, PodName, MLMDExecutionID, CreatedTimestamp, Fingerprint)
		VALUES ('task', '', '', 'run', '', '1', 0, '')`)
	require.NoError(t, err)

	ctx := context.Background()
	options := fixtureMigrationOptions
	_, err = mlmd.CheckDiskCapacity(ctx, db, options.DiskBudget)
	require.ErrorContains(t, err, "--legacy-tasks-bytes")
	options.DiskBudget.MeasuredLegacyTasksBytes = 8 << 20
	capacity, err := mlmd.CheckDiskCapacity(ctx, db, options.DiskBudget)
	require.NoError(t, err)
	require.Equal(t, options.DiskBudget.MeasuredLegacyTasksBytes, capacity.LegacyTasksBytes)

	_, err = mlmd.Migrate(ctx, sourceClient(t), db, options)
	require.ErrorContains(t, err, "page size is 8192 bytes")
	assertLegacyTasksUnchanged(t, db, 1)
	options.DiskBudget = mlmd.DiskBudget{}
	options.SkipCapacityCheck = true
	report, err := mlmd.Migrate(ctx, sourceClient(t), db, options)
	require.ErrorContains(t, err, "page size is 8192 bytes")
	require.True(t, report.DiskCapacitySkipped)
	assertLegacyTasksUnchanged(t, db, 1)
}
