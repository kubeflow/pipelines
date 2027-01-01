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
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	apiservercommon "github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmdfixture"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/server"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	clientmanager "github.com/kubeflow/pipelines/backend/src/v2/client_manager"
	"github.com/kubeflow/pipelines/backend/src/v2/driver"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Counts and success-first IDs from the combined 2.18 release capture.
const (
	releasedLegacyTaskCount = 379
	releasedTaskCount       = 66
	releasedProducerID      = 3
	releasedDatasetID       = 1
	releasedExecutorLogsID  = 2
	releasedMetricsID       = 3
)

func releasedRunID(t *testing.T, fixture migrationFixture, name string) string {
	t.Helper()
	for _, run := range fixture.Source["kfp"]["run_details"] {
		if run["DisplayName"] == name {
			return run["UUID"].(string)
		}
	}
	t.Fatalf("run %q is missing from the release fixture", name)
	return ""
}

func pinnedReleaseClient(t *testing.T, fixture migrationFixture) fixtureClient {
	t.Helper()
	captured := mlmdfixture.ReadCapturedGraph(t, fixture.Source["mlmd"])
	return fixtureClient{executions: captured.Executions, artifacts: captured.Artifacts,
		events: captured.Events, contexts: captured.Contexts, attributions: captured.Attributions}
}

func restorePinnedReleaseDatabase(t *testing.T, db *sql.DB) {
	t.Helper()
	mlmdfixture.RestoreReleasedKFPDatabase(t, db, string(releaseFixtureFile(t, "source.sql")))
}

func loadPinnedReleaseDatabase(t *testing.T, db *sql.DB, fixture migrationFixture) {
	t.Helper()
	restorePinnedReleaseDatabase(t, db)
	_, err := db.Exec("CREATE TABLE mlmd_migration_state (ID tinyint NOT NULL PRIMARY KEY, CacheCutoffInSec bigint NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)
	var cutoff int64
	for _, row := range fixture.Source["kfp"]["run_details"] {
		cutoff = max(cutoff, int64(row["FinishedAtInSec"].(float64)))
	}
	_, err = db.Exec("INSERT INTO mlmd_migration_state VALUES (1, ?)", cutoff)
	require.NoError(t, err)
}

func TestMySQLPinned218UpgradeContract(t *testing.T) {
	db, _, _, _ := scratchMySQLDatabase(t)
	fixture := readMigrationFixture(t)
	loadPinnedReleaseDatabase(t, db, fixture)
	ctx := context.Background()
	experiments := server.NewExperimentServer(migrationReadManager(t, db), &server.ExperimentServerOptions{})
	before, err := experiments.ListExperiments(ctx, &apiv2.ListExperimentsRequest{})
	require.NoError(t, err)
	require.Len(t, before.GetExperiments(), 1)
	releasedExperiment := before.GetExperiments()[0]
	require.Equal(t, "Default", releasedExperiment.GetDisplayName())
	experimentID := releasedExperiment.GetExperimentId()
	require.NotEmpty(t, experimentID)

	// Recreate an interrupted cutover later with the original task rows.
	_, err = db.Exec("CREATE TABLE released_tasks LIKE tasks")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO released_tasks SELECT * FROM tasks")
	require.NoError(t, err)

	report, err := mlmd.Migrate(context.Background(), pinnedReleaseClient(t, fixture), db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, fixture.Assertions.Counts.Target["tasks"], report.Tasks)
	require.Equal(t, fixture.Assertions.Counts.Target["artifacts"], report.Artifacts)
	require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"], report.Links)
	require.Equal(t, len(fixture.Source["mlmd"]["artifacts"]), report.MigratedByKind["artifact"], "count source artifacts before metric splitting")
	for _, candidate := range fixture.Expected.CacheBackfill {
		require.NotEmpty(t, candidate.NativeFingerprint, candidate.Source)
		var key string
		require.NoError(t, db.QueryRow("SELECT Fingerprint FROM tasks WHERE UUID=?", candidate.TargetUUID).Scan(&key))
		require.Equal(t, candidate.NativeFingerprint, key, candidate.Source)
	}
	expectedCacheKeys := len(fixture.Expected.CacheBackfill)
	require.Equal(t, expectedCacheKeys, report.CacheKeysVerified)
	require.Equal(t, expectedCacheKeys, report.CacheKeysWritten)
	require.Zero(t, report.CacheKeysPreserved)
	cleanRows := readNativeRows(t, db)
	tasksByID := make(map[string]model.Task, len(cleanRows.Tasks))
	for _, task := range cleanRows.Tasks {
		tasksByID[task.UUID] = task
	}
	artifactsByID := make(map[string]model.Artifact, len(cleanRows.Artifacts))
	for _, artifact := range cleanRows.Artifacts {
		artifactsByID[artifact.UUID] = artifact
	}
	for _, row := range fixture.Expected.Artifacts {
		actual, found := artifactsByID[row.TargetUUID]
		require.True(t, found, row.Source)
		require.Equal(t, row.Fields["Name"], actual.Name, row.Source)
		if number, ok := row.Fields["NumberValue"].(float64); ok {
			require.NotNil(t, actual.NumberValue, row.Source)
			require.Equal(t, number, *actual.NumberValue, row.Source)
		}
	}
	unjoined := 0
	for _, legacy := range fixture.Source["kfp"]["tasks"] {
		if legacy["MLMDExecutionID"] == "" {
			unjoined++
			require.NotContains(t, tasksByID, legacy["UUID"])
		}
	}
	require.Positive(t, unjoined, "the release must include KFP-only tasks")
	for _, row := range fixture.Expected.Tasks {
		actual, found := tasksByID[row.TargetUUID]
		require.True(t, found, row.Source)
		require.Equal(t, row.Fields["RunUUID"], actual.RunUUID, row.Source)
		require.EqualValues(t, row.Fields["State"], actual.State, row.Source)
		require.EqualValues(t, row.Fields["Type"], actual.Type, row.Source)
		require.EqualValues(t, row.Fields["CreatedAtInSec"], actual.CreatedAtInSec, row.Source)
		require.EqualValues(t, row.Fields["StartedInSec"], actual.StartedInSec, row.Source)
		require.EqualValues(t, row.Fields["FinishedInSec"], actual.FinishedInSec, row.Source)
		for column, value := range map[string]any{
			"InputParameters": actual.InputParameters, "OutputParameters": actual.OutputParameters,
			"TypeAttrs": actual.TypeAttrs, "Pods": actual.Pods,
		} {
			expected, err := json.Marshal(row.Fields[column])
			require.NoError(t, err)
			data, err := json.Marshal(value)
			require.NoError(t, err)
			require.JSONEq(t, string(expected), string(data), "%s %s", row.Source, column)
		}
		expectedStatus, _ := row.Fields["StatusMetadata"].(map[string]any)
		expectedProperties, _ := expectedStatus["customProperties"].(map[string]any)
		actualProperties, _ := actual.StatusMetadata["customProperties"].(map[string]any)
		if legacyKey, ok := expectedProperties["legacy_cache_fingerprint"].(string); ok {
			require.Equal(t, legacyKey, actualProperties["legacy_cache_fingerprint"], row.Source)
			require.NotEqual(t, legacyKey, actual.Fingerprint, row.Source)
		}
		if cachedID, ok := expectedProperties["cached_task_id"].(string); ok {
			require.NotNil(t, actual.CachedTaskUUID, row.Source)
			require.Equal(t, cachedID, *actual.CachedTaskUUID, row.Source)
			require.Empty(t, actual.Fingerprint, row.Source)
		}
	}
	linkByID := make(map[string]map[string]any, len(fixture.Expected.ArtifactTasks))
	for _, row := range fixture.Expected.ArtifactTasks {
		wantIteration := model.ArtifactTaskNoIteration
		if index, ok := row.Fields["Iteration"].(float64); ok {
			wantIteration = int64(index)
		}
		var linkID string
		var producer []byte
		require.NoError(t, db.QueryRow("SELECT UUID, Producer FROM artifact_tasks WHERE TaskID=? AND ArtifactID=? AND ArtifactKey=? AND RunUUID=? AND Type=? AND Iteration=?",
			row.Fields["TaskID"], row.Fields["ArtifactID"], row.Fields["ArtifactKey"], row.Fields["RunUUID"], row.Fields["Type"], wantIteration).
			Scan(&linkID, &producer), row.Source)
		require.Equal(t, row.TargetUUID, linkID, row.Source)
		if expected, found := row.Fields["Producer"]; found {
			expectedJSON, err := json.Marshal(expected)
			require.NoError(t, err)
			require.JSONEq(t, string(expectedJSON), string(producer), row.Source)
		} else {
			require.Nil(t, producer, row.Source)
		}
		require.NotContains(t, linkByID, linkID, row.Source)
		linkByID[linkID] = row.Fields
	}
	for _, row := range fixture.Source["kfp"]["run_details"] {
		var manifest string
		require.NoError(t, db.QueryRow("SELECT WorkflowRuntimeManifest FROM run_details WHERE UUID=?", row["UUID"]).Scan(&manifest))
		require.Equal(t, row["WorkflowRuntimeManifest"], manifest)
	}
	var sourceID, fingerprint string
	require.NoError(t, db.QueryRow("SELECT CachedTaskUUID FROM tasks WHERE UUID=?", mlmd.ExecutionUUID(6)).Scan(&sourceID))
	require.Equal(t, mlmd.ExecutionUUID(releasedProducerID), sourceID)
	require.NoError(t, db.QueryRow("SELECT Fingerprint FROM tasks WHERE UUID=?", sourceID).Scan(&fingerprint))
	expectedFingerprint := ""
	for _, candidate := range fixture.Expected.CacheBackfill {
		if candidate.TargetUUID == sourceID {
			expectedFingerprint = candidate.NativeFingerprint
			break
		}
	}
	require.NotEmpty(t, expectedFingerprint, "producer must have a verified cache fingerprint in the fixture")
	require.Equal(t, expectedFingerprint, fingerprint)
	producer := tasksByID[sourceID]
	properties := producer.StatusMetadata["customProperties"].(map[string]any)
	for _, legacy := range fixture.Source["kfp"]["tasks"] {
		if legacy["MLMDExecutionID"] == strconv.Itoa(releasedProducerID) {
			require.Equal(t, legacy["UUID"], properties["legacy_task.sourceTaskUUID"])
		}
	}
	legacyKey := properties["legacy_cache_fingerprint"].(string)
	cacheStore := storage.NewTaskStore(db, nil, nil, dialect.NewDBDialect("mysql"))
	legacyHit, err := cacheStore.FindLatestCachedTask(producer.Namespace, legacyKey)
	require.NoError(t, err)
	require.Nil(t, legacyHit)
	var cutoff int64
	require.NoError(t, db.QueryRow("SELECT CacheCutoffInSec FROM mlmd_migration_state WHERE ID=1").Scan(&cutoff))
	_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
	require.NoError(t, err)
	primary, secondary := mlmd.ArtifactUUID(releasedMetricsID), mlmd.MetricUUID(releasedMetricsID, "loss")
	var affectedLinkIDs []string
	for _, link := range cleanRows.Links {
		if link.ArtifactID == primary || link.ArtifactID == secondary {
			affectedLinkIDs = append(affectedLinkIDs, link.UUID)
		}
	}
	require.NotEmpty(t, affectedLinkIDs, "the clean fixture must include links to the split artifact")
	_, err = db.Exec("DELETE FROM artifacts WHERE UUID IN (?, ?)", primary, secondary)
	require.NoError(t, err)
	for _, linkID := range affectedLinkIDs {
		var remaining int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM artifact_tasks WHERE UUID=?", linkID).Scan(&remaining))
		require.Zero(t, remaining, "deleting metric artifacts must cascade link %s before resume", linkID)
	}
	_, err = db.Exec("UPDATE tasks SET Fingerprint='', ParentTaskUUID=NULL WHERE UUID=?", sourceID)
	require.NoError(t, err)
	_, err = db.Exec(fmt.Sprintf(`CREATE TRIGGER interrupt_metric BEFORE INSERT ON artifacts FOR EACH ROW
		BEGIN IF NEW.UUID = '%s' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'metric interruption'; END IF; END`, secondary))
	require.NoError(t, err)
	_, err = mlmd.Migrate(context.Background(), pinnedReleaseClient(t, fixture), db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "metric interruption")
	var partialRows int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM artifacts WHERE UUID IN (?, ?)", primary, secondary).Scan(&partialRows))
	require.Zero(t, partialRows, "split artifact must be written atomically")
	_, err = db.Exec("DROP TRIGGER interrupt_metric")
	require.NoError(t, err)
	resumedSource := pinnedReleaseClient(t, fixture)
	slices.Reverse(resumedSource.events.Events)

	// A populated key must match the recomputed key before migration can finish.
	_, err = db.Exec("UPDATE tasks SET Fingerprint='conflicting-key' WHERE UUID=?", sourceID)
	require.NoError(t, err)
	_, err = mlmd.Migrate(context.Background(), resumedSource, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "conflicting native fingerprint")
	require.ErrorContains(t, err, sourceID)
	require.ErrorContains(t, err, fingerprint)
	require.ErrorContains(t, err, "conflicting-key")
	var backupPresent int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_pre_migration'").Scan(&backupPresent))
	require.Equal(t, 1, backupPresent)

	_, err = db.Exec("UPDATE tasks SET Fingerprint='' WHERE UUID=?", sourceID)
	require.NoError(t, err)
	_, err = db.Exec(fmt.Sprintf(`CREATE TRIGGER interrupt_key BEFORE UPDATE ON tasks FOR EACH ROW
		BEGIN IF NEW.UUID = '%s' AND NEW.Fingerprint <> OLD.Fingerprint THEN
		SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'key interruption'; END IF; END`, sourceID))
	require.NoError(t, err)
	_, err = mlmd.Migrate(context.Background(), resumedSource, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "key interruption")
	var interruptedKey string
	require.NoError(t, db.QueryRow("SELECT Fingerprint FROM tasks WHERE UUID=?", sourceID).Scan(&interruptedKey))
	require.Empty(t, interruptedKey)
	_, err = db.Exec("DROP TRIGGER interrupt_key")
	require.NoError(t, err)

	report, err = mlmd.Migrate(context.Background(), resumedSource, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, expectedCacheKeys, report.CacheKeysVerified)
	require.Equal(t, 1, report.CacheKeysWritten, "resume should write only the cleared key")
	require.Equal(t, expectedCacheKeys-1, report.CacheKeysPreserved)
	repeated, err := mlmd.Migrate(context.Background(), nil, db, fixtureMigrationOptions)
	require.NoError(t, err, "completed upgrade should not need MLMD")
	require.Equal(t, report.Tasks, repeated.Tasks)
	require.Zero(t, repeated.CacheKeysVerified)
	var repeatedCutoff int64
	require.NoError(t, db.QueryRow("SELECT CacheCutoffInSec FROM mlmd_migration_state WHERE ID=1").Scan(&repeatedCutoff))
	require.Equal(t, cutoff, repeatedCutoff)
	var resumedKey string
	require.NoError(t, db.QueryRow("SELECT Fingerprint FROM tasks WHERE UUID=?", sourceID).Scan(&resumedKey))
	require.Equal(t, fingerprint, resumedKey)
	require.Equal(t, cleanRows, readNativeRows(t, db), "resuming the interrupted metric split must match a clean migration")
	after, err := experiments.ListExperiments(ctx, &apiv2.ListExperimentsRequest{})
	require.NoError(t, err)
	require.Len(t, after.GetExperiments(), 1)
	migratedExperiment := after.GetExperiments()[0]
	require.Equal(t, experimentID, migratedExperiment.GetExperimentId())
	require.Equal(t, releasedExperiment.GetDisplayName(), migratedExperiment.GetDisplayName())
	require.Equal(t, releasedExperiment.GetNamespace(), migratedExperiment.GetNamespace())
	assertMigratedAPI(t, db, fixture, experimentID, fingerprint, linkByID)
}

func TestMySQLPinned218CacheCutoffAtStartAndResume(t *testing.T) {
	db, _, config, _ := scratchMySQLDatabase(t)
	fixture := readMigrationFixture(t)
	restorePinnedReleaseDatabase(t, db)
	resumeTaskCopy := interruptTaskCopy(t, db)

	const window = int64(90 * 24 * 60 * 60)
	var databaseNow int64
	require.NoError(t, db.QueryRow("SELECT UNIX_TIMESTAMP()").Scan(&databaseNow))
	// Allow time for schema preflight while keeping the entry near the lower boundary.
	created := databaseNow - window + 30
	result, err := db.Exec("UPDATE tasks SET CreatedTimestamp=? WHERE MLMDExecutionID=?", created, releasedProducerID)
	require.NoError(t, err)
	affected, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, affected)

	var sourceReadFinished int64
	source := &observedExecutionReadClient{
		fixtureClient: pinnedReleaseClient(t, fixture),
		observe: func(ctx context.Context) error {
			// Move past the database's second-resolution clock tick during the MLMD read.
			var slept int
			if err := db.QueryRowContext(ctx, "SELECT SLEEP(1.1)").Scan(&slept); err != nil {
				return err
			}
			return db.QueryRowContext(ctx, "SELECT UNIX_TIMESTAMP()").Scan(&sourceReadFinished)
		},
	}
	_, err = mlmd.Migrate(context.Background(), source, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, taskCopyInterrupted)
	var cutoff int64
	require.NoError(t, db.QueryRow("SELECT CacheCutoffInSec FROM mlmd_migration_state WHERE ID=1").Scan(&cutoff))
	require.Positive(t, sourceReadFinished)
	require.Less(t, cutoff, sourceReadFinished, "the cutoff must predate completion of the first MLMD read")
	require.GreaterOrEqual(t, created, cutoff-window, "the test producer must qualify at the original cutoff")
	resumeTaskCopy()

	// Advance the MySQL clock only for the resumed migration's connections.
	resumeTime := created + window + 1
	require.Greater(t, resumeTime, cutoff)
	if config.Params == nil {
		config.Params = map[string]string{}
	}
	config.Params["timestamp"] = strconv.FormatInt(resumeTime, 10)
	resumed, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resumed.Close()) })
	var resumedTime int64
	require.NoError(t, resumed.QueryRow("SELECT UNIX_TIMESTAMP()").Scan(&resumedTime))
	require.Equal(t, resumeTime, resumedTime)
	_, err = mlmd.Migrate(context.Background(), pinnedReleaseClient(t, fixture), resumed, fixtureMigrationOptions)
	require.NoError(t, err)
	var resumedCutoff int64
	require.NoError(t, db.QueryRow("SELECT CacheCutoffInSec FROM mlmd_migration_state WHERE ID=1").Scan(&resumedCutoff))
	require.Equal(t, cutoff, resumedCutoff)
	var key string
	require.NoError(t, db.QueryRow("SELECT Fingerprint FROM tasks WHERE UUID=?", mlmd.ExecutionUUID(releasedProducerID)).Scan(&key))
	require.NotEmpty(t, key, "the producer must qualify based on the persisted cutoff")
}

func TestMySQLPinned218ParentFixup(t *testing.T) {
	fixture := readMigrationFixture(t)
	ctx := context.Background()
	expectedParent := mlmd.ExecutionUUID(1)
	producer := mlmd.ExecutionUUID(releasedProducerID)
	consumer := mlmd.ExecutionUUID(4)
	interrupted := func(t *testing.T, source fixtureClient) *sql.DB {
		t.Helper()
		db, _, _, _ := scratchMySQLDatabase(t)
		loadPinnedReleaseDatabase(t, db, fixture)
		createStagedTasks(t, db)
		// The trigger follows the staged table through cutover. The planner
		// visits the producer before the consumer, so one parent fixup commits first.
		_, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER interrupt_parent BEFORE UPDATE ON tasks_migration_tmp FOR EACH ROW
			BEGIN IF NEW.UUID = '%s' AND NEW.ParentTaskUUID IS NOT NULL THEN
			SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'parent fixup interrupted'; END IF; END`, consumer))
		require.NoError(t, err)
		_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
		require.ErrorContains(t, err, "parent fixup interrupted")
		_, err = db.Exec("DROP TRIGGER interrupt_parent")
		require.NoError(t, err)
		var committed, pending sql.NullString
		require.NoError(t, db.QueryRow("SELECT ParentTaskUUID FROM tasks WHERE UUID=?", producer).Scan(&committed))
		require.NoError(t, db.QueryRow("SELECT ParentTaskUUID FROM tasks WHERE UUID=?", consumer).Scan(&pending))
		require.Equal(t, sql.NullString{String: expectedParent, Valid: true}, committed)
		require.False(t, pending.Valid)
		return db
	}

	t.Run("mixed parents", func(t *testing.T) {
		clean, _, _, _ := scratchMySQLDatabase(t)
		loadPinnedReleaseDatabase(t, clean, fixture)
		_, err := mlmd.Migrate(ctx, pinnedReleaseClient(t, fixture), clean, fixtureMigrationOptions)
		require.NoError(t, err)

		resumed := interrupted(t, pinnedReleaseClient(t, fixture))
		_, err = mlmd.Migrate(ctx, pinnedReleaseClient(t, fixture), resumed, fixtureMigrationOptions)
		require.NoError(t, err)
		require.Equal(t, readNativeRows(t, clean), readNativeRows(t, resumed))
	})

	t.Run("conflicting parent", func(t *testing.T) {
		db := interrupted(t, pinnedReleaseClient(t, fixture))
		// The foreign key accepts an existing task UUID, even when it isn't
		// the parent identified by the source.
		_, err := db.Exec("UPDATE tasks SET ParentTaskUUID=? WHERE UUID=?", producer, consumer)
		require.NoError(t, err)
		_, err = mlmd.Migrate(ctx, pinnedReleaseClient(t, fixture), db, fixtureMigrationOptions)
		require.ErrorContains(t, err, "MLMD execution 4")
		require.ErrorContains(t, err, consumer)
		require.ErrorContains(t, err, "expected parent "+strconv.Quote(expectedParent))
		require.ErrorContains(t, err, "found "+strconv.Quote(producer))
		var parent string
		require.NoError(t, db.QueryRow("SELECT ParentTaskUUID FROM tasks WHERE UUID=?", consumer).Scan(&parent))
		require.Equal(t, producer, parent)
		var backupPresent int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_pre_migration'").Scan(&backupPresent))
		require.Equal(t, 1, backupPresent, "the legacy backup is removed only after final validation")
	})

	t.Run("already written cyclic parent", func(t *testing.T) {
		source := pinnedReleaseClient(t, fixture)
		const id int64 = 2000
		source.executions.Executions = append(source.executions.Executions, &pb.Execution{
			Id: proto.Int64(id), Type: proto.String("system.DAGExecution"), Name: proto.String("cyclic-dag"),
			CustomProperties: map[string]*pb.Value{"parent_dag_id": {Value: &pb.Value_IntValue{IntValue: id}}},
		})
		source.contexts[id] = source.contexts[1]
		db := interrupted(t, source)
		taskID := mlmd.ExecutionUUID(id)
		_, err := db.Exec("UPDATE tasks SET ParentTaskUUID=? WHERE UUID=?", taskID, taskID)
		require.NoError(t, err)
		_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
		require.ErrorContains(t, err, "MLMD execution 2000")
		require.ErrorContains(t, err, "conflicting parent: expected parent NULL, found "+strconv.Quote(taskID))
		var parent string
		require.NoError(t, db.QueryRow("SELECT ParentTaskUUID FROM tasks WHERE UUID=?", taskID).Scan(&parent))
		require.Equal(t, taskID, parent)
		var backupPresent int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_pre_migration'").Scan(&backupPresent))
		require.Equal(t, 1, backupPresent)
	})

	t.Run("field changed during parent fixup", func(t *testing.T) {
		db, _, _, _ := scratchMySQLDatabase(t)
		loadPinnedReleaseDatabase(t, db, fixture)
		createStagedTasks(t, db)
		_, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER change_task_name BEFORE UPDATE ON tasks_migration_tmp FOR EACH ROW
			BEGIN IF NEW.UUID = '%s' AND OLD.ParentTaskUUID IS NULL AND NEW.ParentTaskUUID IS NOT NULL THEN
			SET NEW.DisplayName = 'changed during parent fixup'; END IF; END`, consumer))
		require.NoError(t, err)

		_, migrationErr := mlmd.Migrate(ctx, pinnedReleaseClient(t, fixture), db, fixtureMigrationOptions)
		var parent, displayName string
		require.NoError(t, db.QueryRow("SELECT ParentTaskUUID, DisplayName FROM tasks WHERE UUID=?", consumer).Scan(&parent, &displayName))
		require.Equal(t, expectedParent, parent)
		require.Equal(t, "changed during parent fixup", displayName)
		require.ErrorContains(t, migrationErr, "MLMD execution 4 has conflicting migrated fields: DisplayName")
		var backupPresent int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_pre_migration'").Scan(&backupPresent))
		require.Equal(t, 1, backupPresent, "the legacy backup must be retained on a field conflict")
	})
}

func TestMySQLPinned218ResumeWithMissingParent(t *testing.T) {
	fixture := readMigrationFixture(t)
	source := pinnedReleaseClient(t, fixture)
	const childID, missingParentID int64 = 30, 999999
	childIndex := slices.IndexFunc(source.executions.Executions, func(execution *pb.Execution) bool {
		return execution.GetId() == childID
	})
	require.NotEqual(t, -1, childIndex)
	source.executions.Executions[childIndex].CustomProperties["parent_dag_id"] = &pb.Value{
		Value: &pb.Value_IntValue{IntValue: missingParentID},
	}
	const detachedID, foreignParentID int64 = releasedProducerID, 2000
	owningRun := releasedRunID(t, fixture, "success-first")
	detachedIndex := slices.IndexFunc(source.executions.Executions, func(execution *pb.Execution) bool {
		return execution.GetId() == detachedID
	})
	require.NotEqual(t, -1, detachedIndex)
	source.executions.Executions[detachedIndex].CustomProperties["parent_dag_id"] = &pb.Value{
		Value: &pb.Value_IntValue{IntValue: foreignParentID},
	}
	source.executions.Executions = append(source.executions.Executions, &pb.Execution{
		Id: proto.Int64(foreignParentID), Type: proto.String("unknown.Execution"),
	})
	source.contexts[foreignParentID] = source.contexts[29]
	clean, _, _, _ := scratchMySQLDatabase(t)
	loadPinnedReleaseDatabase(t, clean, fixture)
	cleanReport, err := mlmd.Migrate(context.Background(), source, clean, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Contains(t, cleanReport.Skipped, mlmd.Skip{
		Kind: "execution", ID: childID, Reason: "parent execution 999999 is absent from the same run",
	})
	require.Contains(t, cleanReport.Skipped, mlmd.Skip{
		Kind: "execution", ID: foreignParentID, Reason: `execution 2000 has unsupported type "unknown.Execution"`,
	})
	require.Contains(t, cleanReport.Warnings, fmt.Sprintf("execution %d: ignored cross-run parent 2000", releasedProducerID))
	cleanRows := readNativeRows(t, clean)
	childUUID := mlmd.ExecutionUUID(childID)
	require.False(t, slices.ContainsFunc(cleanRows.Tasks, func(task model.Task) bool { return task.UUID == childUUID }))
	require.False(t, slices.ContainsFunc(cleanRows.Links, func(link model.ArtifactTask) bool { return link.TaskID == childUUID }))

	resumed, _, _, _ := scratchMySQLDatabase(t)
	loadPinnedReleaseDatabase(t, resumed, fixture)
	resumeTaskCopy := interruptTaskCopy(t, resumed)
	_, err = mlmd.Migrate(context.Background(), source, resumed, fixtureMigrationOptions)
	require.ErrorContains(t, err, taskCopyInterrupted)
	resumeTaskCopy()
	resumedReport, err := mlmd.Migrate(context.Background(), source, resumed, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, cleanReport.Skipped, resumedReport.Skipped)
	require.Equal(t, cleanReport.Warnings, resumedReport.Warnings)
	require.Equal(t, cleanRows, readNativeRows(t, resumed))

	var parent sql.NullString
	var runID string
	detachedUUID := mlmd.ExecutionUUID(detachedID)
	require.NoError(t, resumed.QueryRow("SELECT ParentTaskUUID, RunUUID FROM tasks WHERE UUID=?", detachedUUID).Scan(&parent, &runID))
	require.False(t, parent.Valid)
	require.Equal(t, owningRun, runID)
	runs, _ := migratedReadServers(t, resumed)
	detached, err := runs.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: owningRun, TaskId: detachedUUID})
	require.NoError(t, err)
	require.Empty(t, detached.GetParentTaskId())
	outputs := map[string][]string{}
	for _, output := range detached.GetOutputs().GetArtifacts() {
		for _, artifact := range output.GetArtifacts() {
			outputs[output.GetArtifactKey()] = append(outputs[output.GetArtifactKey()], artifact.GetArtifactId())
		}
	}
	require.Equal(t, map[string][]string{
		"dataset":       {mlmd.ArtifactUUID(releasedDatasetID)},
		"executor-logs": {mlmd.ArtifactUUID(releasedExecutorLogsID)},
		"metrics":       {mlmd.ArtifactUUID(releasedMetricsID)},
	}, outputs)
}

func TestMySQLPinned218CanceledTasks(t *testing.T) {
	db, _, _, _ := scratchMySQLDatabase(t)
	fixture := readMigrationFixture(t)
	loadPinnedReleaseDatabase(t, db, fixture)
	source := pinnedReleaseClient(t, fixture)
	importedRun := releasedRunID(t, fixture, "intentional-failure")
	mismatchedImport := releasedRunID(t, fixture, "success-cache")
	const transferSource = "fixture-transfer-source"
	result, err := db.Exec("UPDATE run_details SET State='CANCELED', ImportedFrom=? WHERE UUID IN (?, ?)", transferSource, importedRun, mismatchedImport)
	require.NoError(t, err)
	affected, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 2, affected)

	ctx := context.Background()
	cases := []struct {
		runID, source string
		executionID   int64
		want          apiv2.PipelineTask_TaskState
	}{
		{importedRun, transferSource, 29, apiv2.PipelineTask_FAILED},
		{mismatchedImport, "different-transfer-source", 5, apiv2.PipelineTask_SKIPPED},
	}
	for _, tc := range cases {
		rootIndex := slices.IndexFunc(source.executions.Executions, func(execution *pb.Execution) bool {
			return execution.GetId() == tc.executionID
		})
		require.NotEqual(t, -1, rootIndex)
		root := source.executions.Executions[rootIndex]
		root.LastKnownState = pb.Execution_CANCELED.Enum()
		root.CustomProperties["kfp_transfer_source"] = stringValue(tc.source)
		root.CustomProperties["kfp_transfer_original"] = stringValue(`{"name":"run/` + tc.runID + `","last_known_state":"CANCELED"}`)
	}
	_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	runs, _ := migratedReadServers(t, db)
	for _, tc := range cases {
		task, err := runs.GetTask(ctx, &apiv2.GetTaskRequest{RunId: tc.runID, TaskId: mlmd.ExecutionUUID(tc.executionID)})
		require.NoError(t, err)
		require.Equal(t, apiv2.PipelineTask_ROOT, task.GetType())
		require.Equal(t, tc.want, task.GetState(), tc.runID)
	}

	successfulRun := releasedRunID(t, fixture, "success-first")
	branch, err := runs.GetTask(ctx, &apiv2.GetTaskRequest{RunId: successfulRun, TaskId: mlmd.ExecutionUUID(2)})
	require.NoError(t, err)
	require.Equal(t, apiv2.PipelineTask_SKIPPED, branch.GetState())
	var state string
	require.NoError(t, db.QueryRow("SELECT State FROM run_details WHERE UUID=?", importedRun).Scan(&state))
	require.Equal(t, "CANCELED", state)
}

func TestMySQLPinned218WithholdsCacheKeyForPartialArtifactOutput(t *testing.T) {
	db, _, _, _ := scratchMySQLDatabase(t)
	fixture := readMigrationFixture(t)
	loadPinnedReleaseDatabase(t, db, fixture)
	client := pinnedReleaseClient(t, fixture)
	const producerID, missingArtifactID = releasedProducerID, 99999
	client.events.Events = append(client.events.Events, &pb.Event{
		ExecutionId: proto.Int64(producerID), ArtifactId: proto.Int64(missingArtifactID),
		Type: pb.Event_OUTPUT.Enum(), Path: namedEventPath("dataset"),
	})

	ctx := context.Background()
	report, err := mlmd.Migrate(ctx, client, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Contains(t, report.Skipped, mlmd.Skip{Kind: "cache_key", ID: producerID, Reason: "captured artifact outputs have unverified lineage"})
	require.Equal(t, len(fixture.Expected.CacheBackfill)-1, report.CacheKeysWritten)
	producer := mlmd.ExecutionUUID(producerID)
	var key, runID string
	require.NoError(t, db.QueryRow("SELECT Fingerprint, RunUUID FROM tasks WHERE UUID=?", producer).Scan(&key, &runID))
	require.Empty(t, key)
	runs, _ := migratedReadServers(t, db)
	task, err := runs.GetTask(ctx, &apiv2.GetTaskRequest{RunId: runID, TaskId: producer})
	require.NoError(t, err)
	var datasetIDs []string
	for _, output := range task.GetOutputs().GetArtifacts() {
		if output.GetArtifactKey() == "dataset" {
			for _, artifact := range output.GetArtifacts() {
				datasetIDs = append(datasetIDs, artifact.GetArtifactId())
			}
		}
	}
	require.Equal(t, []string{mlmd.ArtifactUUID(releasedDatasetID)}, datasetIDs)
}

func TestMySQLPinned218CacheSkipIsolated(t *testing.T) {
	db, _, _, _ := scratchMySQLDatabase(t)
	fixture := readMigrationFixture(t)
	loadPinnedReleaseDatabase(t, db, fixture)
	// Losing the upstream producer's cache eligibility must leave its artifact lineage usable.
	result, err := db.Exec("UPDATE tasks SET Fingerprint='wrong-source-key' WHERE MLMDExecutionID=?", releasedProducerID)
	require.NoError(t, err)
	affected, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, affected)
	report, err := mlmd.Migrate(context.Background(), pinnedReleaseClient(t, fixture), db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, len(fixture.Expected.CacheBackfill)-1, report.CacheKeysWritten)
	require.Contains(t, report.Skipped, mlmd.Skip{Kind: "cache_key", ID: releasedProducerID, Reason: "legacy cache row does not verify the captured fingerprint"})
	var skippedKey string
	require.NoError(t, db.QueryRow("SELECT Fingerprint FROM tasks WHERE UUID=?", mlmd.ExecutionUUID(releasedProducerID)).Scan(&skippedKey))
	require.Empty(t, skippedKey)

	producer := mlmd.ExecutionUUID(4)
	var key string
	for _, candidate := range fixture.Expected.CacheBackfill {
		if candidate.TargetUUID == producer {
			key = candidate.NativeFingerprint
			break
		}
	}
	require.NotEmpty(t, key)
	runs, _ := migratedReadServers(t, db)
	resultTask, err := runs.FindCachedTask(context.Background(), &apiv2.FindCachedTaskRequest{Namespace: "kubeflow", CacheFingerprint: key})
	require.NoError(t, err)
	hit := resultTask.GetTask()
	require.Equal(t, producer, hit.GetTaskId())
	require.Len(t, hit.GetInputs().GetArtifacts(), 1)
	require.Equal(t, "dataset", hit.GetInputs().GetArtifacts()[0].GetArtifactKey())
	require.Equal(t, mlmd.ArtifactUUID(releasedDatasetID), hit.GetInputs().GetArtifacts()[0].GetArtifacts()[0].GetArtifactId())
	require.Len(t, hit.GetOutputs().GetParameters(), 1)
	require.Equal(t, "fixture-produced-consumed", hit.GetOutputs().GetParameters()[0].GetValue().GetStringValue())
	require.Len(t, hit.GetOutputs().GetArtifacts(), 1)
	require.Equal(t, "executor-logs", hit.GetOutputs().GetArtifacts()[0].GetArtifactKey())
	require.Len(t, hit.GetOutputs().GetArtifacts()[0].GetArtifacts(), 1)
	assertDriverReusesMigratedOutputs(t, runs, hit)
}

// Serve cache lookups from the migrated database and isolate the new run's writes.
type migratedCacheAPI struct {
	*kfpapi.MockAPI
	runs *server.RunServer
}

func (a migratedCacheAPI) FindCachedTask(ctx context.Context, req *apiv2.FindCachedTaskRequest) (*apiv2.FindCachedTaskResponse, error) {
	return a.runs.FindCachedTask(ctx, req)
}

func assertDriverReusesMigratedOutputs(t *testing.T, runs *server.RunServer, hit *apiv2.PipelineTask) {
	t.Helper()
	ctx := context.Background()
	migratedRun, err := runs.GetRun(ctx, &apiv2.GetRunRequest{RunId: hit.GetRunId(), View: apiv2.GetRunRequest_FULL.Enum()})
	require.NoError(t, err)
	scope, err := util.NewScopePathFromStruct(migratedRun.GetPipelineSpec())
	require.NoError(t, err)
	require.NoError(t, scope.Push("root"))
	require.NoError(t, scope.Push(hit.GetName()))
	executor := scope.GetLast().GetComponentSpec().GetExecutorLabel()
	deploymentJSON, err := protojson.Marshal(scope.GetPipelineSpec().GetDeploymentSpec())
	require.NoError(t, err)
	var deployment pipelinespec.PipelineDeploymentConfig
	require.NoError(t, protojson.Unmarshal(deploymentJSON, &deployment))
	container := deployment.GetExecutors()[executor].GetContainer()
	require.NotNil(t, container)

	// Seed a new native run with the same parameters and dataset as the
	// captured upstream task, as if it had already reused those outputs.
	api := migratedCacheAPI{MockAPI: kfpapi.NewMockAPI(), runs: runs}
	run := &apiv2.Run{
		PipelineSource: &apiv2.Run_PipelineSpec{PipelineSpec: migratedRun.GetPipelineSpec()},
		RuntimeConfig:  &apiv2.RuntimeConfig{PipelineRoot: "s3://fixture"},
	}
	api.AddRun(run)
	parent, err := api.CreateTask(ctx, &apiv2.CreateTaskRequest{RunId: run.GetRunId(), Task: &apiv2.PipelineTask{
		RunId: run.GetRunId(), Name: "root", Type: apiv2.PipelineTask_ROOT, ScopePath: "root", State: apiv2.PipelineTask_RUNNING,
	}})
	require.NoError(t, err)
	upstream, err := runs.GetTask(ctx, &apiv2.GetTaskRequest{RunId: hit.GetRunId(), TaskId: mlmd.ExecutionUUID(releasedProducerID)})
	require.NoError(t, err)
	upstream.TaskId = ""
	upstream.RunId = run.GetRunId()
	upstream.ParentTaskId = proto.String(parent.GetTaskId())
	upstream, err = api.CreateTask(ctx, &apiv2.CreateTaskRequest{RunId: run.GetRunId(), Task: upstream})
	require.NoError(t, err)
	for _, output := range upstream.GetOutputs().GetArtifacts() {
		for _, artifact := range output.GetArtifacts() {
			_, err := api.CreateArtifact(ctx, &apiv2.CreateArtifactRequest{
				RunId: run.GetRunId(), TaskId: upstream.GetTaskId(), Artifact: artifact, ProducerKey: output.GetArtifactKey(),
			})
			require.NoError(t, err)
		}
	}
	outputArtifact := hit.GetOutputs().GetArtifacts()[0].GetArtifacts()[0]
	_, err = api.CreateArtifact(ctx, &apiv2.CreateArtifactRequest{Artifact: outputArtifact})
	require.NoError(t, err)
	run, err = api.GetRun(ctx, &apiv2.GetRunRequest{RunId: run.GetRunId()})
	require.NoError(t, err)

	execution, err := driver.Container(ctx, common.Options{
		PipelineName: scope.GetPipelineSpec().GetPipelineInfo().GetName(), Namespace: "kubeflow",
		Run: run, ParentTask: parent, ScopePath: scope, IterationIndex: -1,
		TaskName: hit.GetName(), Task: scope.GetLast().GetTaskSpec(), Component: scope.GetLast().GetComponentSpec(),
		Container: container, PublishLogs: "true",
	}, clientmanager.NewFakeClientManager(nil, api))
	require.NoError(t, err)
	require.NotNil(t, execution.Cached)
	require.True(t, *execution.Cached)
	cached, err := api.GetTask(ctx, &apiv2.GetTaskRequest{RunId: run.GetRunId(), TaskId: execution.TaskID})
	require.NoError(t, err)
	require.Equal(t, apiv2.PipelineTask_CACHED, cached.GetState())
	require.Equal(t, hit.GetTaskId(), cached.GetCachedTaskId())
	require.Len(t, cached.GetOutputs().GetParameters(), 1)
	require.Equal(t, hit.GetOutputs().GetParameters()[0].GetValue().GetStringValue(),
		cached.GetOutputs().GetParameters()[0].GetValue().GetStringValue())
	require.Len(t, cached.GetOutputs().GetArtifacts(), 1)
	reused := cached.GetOutputs().GetArtifacts()[0]
	require.Equal(t, "executor-logs", reused.GetArtifactKey())
	require.Len(t, reused.GetArtifacts(), 1)
	require.Equal(t, outputArtifact.GetArtifactId(), reused.GetArtifacts()[0].GetArtifactId())
}

func TestMySQLPinned218ArtifactTypes(t *testing.T) {
	db, _, _, _ := scratchMySQLDatabase(t)
	fixture := readMigrationFixture(t)
	loadPinnedReleaseDatabase(t, db, fixture)
	source := pinnedReleaseClient(t, fixture)

	// Exercise the built-in schema/type pairs from PR 1's artifact contract
	// in one migration, using distinct outputs of the captured producer.
	cases := []struct {
		schema string
		want   apiv2.Artifact_ArtifactType
	}{
		{"system.Artifact", apiv2.Artifact_Artifact},
		{"system.Model", apiv2.Artifact_Model},
		{"system.Dataset", apiv2.Artifact_Dataset},
		{"system.HTML", apiv2.Artifact_HTML},
		{"system.Markdown", apiv2.Artifact_Markdown},
		{"system.Metrics", apiv2.Artifact_Metric},
		{"system.ClassificationMetrics", apiv2.Artifact_ClassificationMetric},
		{"system.SlicedClassificationMetrics", apiv2.Artifact_SlicedClassificationMetric},
	}
	const producerID int64 = releasedProducerID
	const firstArtifactID int64 = 2000
	for i, pair := range cases {
		id := firstArtifactID + int64(i)
		source.artifacts.Artifacts = append(source.artifacts.Artifacts, &pb.Artifact{
			Id: proto.Int64(id), Type: proto.String(pair.schema), Name: proto.String(pair.schema),
			CustomProperties: map[string]*pb.Value{
				"score": {Value: &pb.Value_IntValue{IntValue: 4}},
				"note":  stringValue("preserved metadata"),
			},
		})
		source.events.Events = append(source.events.Events, &pb.Event{
			ExecutionId: proto.Int64(producerID), ArtifactId: proto.Int64(id),
			Type: pb.Event_OUTPUT.Enum(), Path: namedEventPath(pair.schema),
		})
	}
	report, err := mlmd.Migrate(context.Background(), source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, fixture.Assertions.Counts.Target["artifacts"]+len(cases), report.Artifacts)
	require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"]+len(cases), report.Links)

	taskID := mlmd.ExecutionUUID(producerID)
	var runID string
	require.NoError(t, db.QueryRow("SELECT RunUUID FROM tasks WHERE UUID=?", taskID).Scan(&runID))
	runs, _ := migratedReadServers(t, db)
	task, err := runs.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: taskID})
	require.NoError(t, err)
	for i, pair := range cases {
		artifactID := mlmd.ArtifactUUID(firstArtifactID + int64(i))
		var artifactType apiv2.Artifact_ArtifactType
		var number sql.NullFloat64
		require.NoError(t, db.QueryRow("SELECT Type, NumberValue FROM artifacts WHERE UUID=?", artifactID).Scan(&artifactType, &number))
		require.Equal(t, pair.want, artifactType, pair.schema)
		if pair.want == apiv2.Artifact_Metric {
			require.Equal(t, sql.NullFloat64{Float64: 4, Valid: true}, number)
		} else {
			require.False(t, number.Valid, pair.schema)
		}
		outputIndex := slices.IndexFunc(task.GetOutputs().GetArtifacts(), func(output *apiv2.PipelineTask_InputOutputs_IOArtifact) bool {
			return output.GetArtifactKey() == pair.schema
		})
		require.NotEqual(t, -1, outputIndex, pair.schema)
		output := task.GetOutputs().GetArtifacts()[outputIndex]
		require.Equal(t, apiv2.IOType_OUTPUT, output.GetType(), pair.schema)
		require.Len(t, output.GetArtifacts(), 1, pair.schema)
		artifact := output.GetArtifacts()[0]
		require.Equal(t, artifactID, artifact.GetArtifactId(), pair.schema)
		require.Equal(t, pair.want, artifact.GetType(), pair.schema)
		require.Equal(t, "preserved metadata", artifact.GetMetadata()["note"].GetStringValue(), pair.schema)
	}
}

func TestMySQLPinned218ExactArtifactURI(t *testing.T) {
	previousMode := viper.Get(apiservercommon.MultiUserMode)
	t.Cleanup(func() { viper.Set(apiservercommon.MultiUserMode, previousMode) })
	for _, mode := range []struct {
		name, namespace string
		multiUser       bool
	}{
		{name: "single-user"},
		{name: "multi-user", namespace: "kubeflow", multiUser: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			viper.Set(apiservercommon.MultiUserMode, mode.multiUser)
			db, _, _, _ := scratchMySQLDatabase(t)
			fixture := readMigrationFixture(t)
			loadPinnedReleaseDatabase(t, db, fixture)
			source := pinnedReleaseClient(t, fixture)
			options := fixtureMigrationOptions
			options.MultiUser = mode.multiUser
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
				apiservercommon.GetKubeflowUserIDHeader(), apiservercommon.GetKubeflowUserIDPrefix()+"migration@example.com",
			))
			_, err := mlmd.Migrate(ctx, source, db, options)
			require.NoError(t, err)

			id := mlmd.ArtifactUUID(releasedDatasetID)
			index := slices.IndexFunc(fixture.Expected.Artifacts, func(row fixtureRow) bool { return row.TargetUUID == id })
			require.NotEqual(t, -1, index)
			expected := fixture.Expected.Artifacts[index].Fields
			uri := expected["URI"].(string)
			var storedNamespace, storedURI, storedHash string
			require.NoError(t, db.QueryRow("SELECT Namespace, URI, URIHash FROM artifacts WHERE UUID=?", id).
				Scan(&storedNamespace, &storedURI, &storedHash))
			require.Equal(t, mode.namespace, storedNamespace)
			require.Equal(t, uri, storedURI)
			require.Equal(t, expected["URIHash"], storedHash)

			_, artifacts := migratedReadServers(t, db)
			request := &apiv2.ListArtifactRequest{
				Namespace: "kubeflow", Filter: fmt.Sprintf(`{"predicates":[{"key":"uri","operation":"EQUALS","stringValue":%s}]}`, strconv.Quote(uri)),
			}
			matches, err := artifacts.ListArtifacts(ctx, request)
			require.NoError(t, err)
			require.Len(t, matches.GetArtifacts(), 1)
			require.Equal(t, id, matches.GetArtifacts()[0].GetArtifactId())
			require.Equal(t, mode.namespace, matches.GetArtifacts()[0].GetNamespace())
			if mode.multiUser {
				request.Namespace = "another-namespace"
				matches, err = artifacts.ListArtifacts(ctx, request)
				require.NoError(t, err)
				require.Empty(t, matches.GetArtifacts())
			}
			request.Namespace = "kubeflow"
			request.Filter = fmt.Sprintf(`{"predicates":[{"key":"uri","operation":"EQUALS","stringValue":%s}]}`, strconv.Quote(uri+"/extra"))
			matches, err = artifacts.ListArtifacts(ctx, request)
			require.NoError(t, err)
			require.Empty(t, matches.GetArtifacts())
		})
	}
}

type migrationTenantAccess map[string]string

func (access migrationTenantAccess) Create(_ context.Context, review *authzv1.SubjectAccessReview, _ metav1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	namespace, known := access[review.Spec.User]
	allowed := known && review.Spec.ResourceAttributes != nil && review.Spec.ResourceAttributes.Namespace == namespace
	return &authzv1.SubjectAccessReview{Status: authzv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
}

func TestMySQLPinned218TenantIsolation(t *testing.T) {
	previousMode := viper.Get(apiservercommon.MultiUserMode)
	t.Cleanup(func() { viper.Set(apiservercommon.MultiUserMode, previousMode) })
	viper.Set(apiservercommon.MultiUserMode, true)
	db, _, _, _ := scratchMySQLDatabase(t)
	fixture := readMigrationFixture(t)
	loadPinnedReleaseDatabase(t, db, fixture)
	source := pinnedReleaseClient(t, fixture)
	tenants := []struct {
		user, namespace, run, artifact string
	}{
		{"first@example.com", "kubeflow", releasedRunID(t, fixture, "success-first"), mlmd.ArtifactUUID(releasedDatasetID)},
		{"second@example.com", "profile-two", releasedRunID(t, fixture, "success-optional"), mlmd.ArtifactUUID(9)},
	}

	// The release capture has one namespace. Move the optional-output run
	// and its MLMD ownership records to a second namespace before migration.
	second := tenants[1]
	const secondExperimentID = "97c3501f-2b4f-4117-a2e6-6350db399d61"
	_, err := db.Exec(`INSERT INTO experiments (UUID, Name, Description, CreatedAtInSec, LastRunCreatedAtInSec, Namespace, StorageState)
		SELECT ?, Name, Description, CreatedAtInSec, LastRunCreatedAtInSec, ?, StorageState
		FROM experiments WHERE UUID = (SELECT ExperimentUUID FROM run_details WHERE UUID = ?)`, secondExperimentID, second.namespace, second.run)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE run_details SET Namespace = ?, ExperimentUUID = ? WHERE UUID = ?", second.namespace, secondExperimentID, second.run)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE tasks SET Namespace = ? WHERE RunUUID = ?", second.namespace, second.run)
	require.NoError(t, err)
	namespace := &pb.Value{Value: &pb.Value_StringValue{StringValue: second.namespace}}
	for _, execution := range source.executions.GetExecutions() {
		for _, owner := range source.contexts[execution.GetId()].GetContexts() {
			if owner.GetType() == "system.PipelineRun" && owner.GetName() == second.run {
				execution.GetCustomProperties()["namespace"] = namespace
			}
		}
	}
	for _, attribution := range source.attributions {
		for _, owner := range attribution {
			if owner.GetType() == "system.PipelineRun" && owner.GetName() == second.run {
				owner.GetCustomProperties()["namespace"] = namespace
			}
		}
	}
	options := fixtureMigrationOptions
	options.MultiUser = true
	_, err = mlmd.Migrate(context.Background(), source, db, options)
	require.NoError(t, err)

	ensureMigratedRunReadSchema(t, db)
	clients := migrationReadClients(t, db)
	clients.SubjectAccessReviewClientFake = migrationTenantAccess{tenants[0].user: tenants[0].namespace, second.user: second.namespace}
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
	runs := server.NewRunServer(manager, &server.RunServerOptions{})
	artifacts := server.NewArtifactServer(manager)

	for _, caller := range tenants {
		t.Run(caller.namespace, func(t *testing.T) {
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
				apiservercommon.GetKubeflowUserIDHeader(), apiservercommon.GetKubeflowUserIDPrefix()+caller.user,
			))
			for _, owner := range tenants {
				run, runErr := runs.GetRun(ctx, &apiv2.GetRunRequest{RunId: owner.run})
				artifact, artifactErr := artifacts.GetArtifact(ctx, &apiv2.GetArtifactRequest{ArtifactId: owner.artifact})
				if caller == owner {
					require.NoError(t, runErr)
					require.Equal(t, owner.run, run.GetRunId())
					require.NoError(t, artifactErr)
					require.Equal(t, owner.artifact, artifact.GetArtifactId())
					require.Equal(t, owner.namespace, artifact.GetNamespace())
				} else {
					require.True(t, util.IsUserErrorCodeMatch(runErr, codes.PermissionDenied), "foreign run: %v", runErr)
					require.True(t, util.IsUserErrorCodeMatch(artifactErr, codes.PermissionDenied), "foreign artifact: %v", artifactErr)
				}
			}
		})
	}
}

func TestMySQLPinned218RejectsNonFiniteMetricBeforeCutover(t *testing.T) {
	fixture := readMigrationFixture(t)
	for _, test := range []struct {
		name  string
		value float64
	}{
		{name: "positive infinity", value: math.Inf(1)},
		{name: "negative infinity", value: math.Inf(-1)},
		{name: "NaN", value: math.NaN()},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, _, _, _ := scratchMySQLDatabase(t)
			restorePinnedReleaseDatabase(t, db)
			source := pinnedReleaseClient(t, fixture)
			const artifactID int64 = releasedMetricsID
			index := slices.IndexFunc(source.artifacts.Artifacts, func(artifact *pb.Artifact) bool {
				return artifact.GetId() == artifactID
			})
			require.NotEqual(t, -1, index)
			source.artifacts.Artifacts[index].GetCustomProperties()["loss"] = &pb.Value{
				Value: &pb.Value_DoubleValue{DoubleValue: test.value},
			}

			_, err := mlmd.Migrate(context.Background(), source, db, fixtureMigrationOptions)
			require.ErrorContains(t, err, fmt.Sprintf(`MLMD artifact %d property "loss" has non-finite numeric value`, artifactID))
			assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)
		})
	}
}

func TestMySQLPinned218UnnamedMetrics(t *testing.T) {
	for _, onlyUnnamed := range []bool{false, true} {
		name := "named siblings"
		if onlyUnnamed {
			name = "only unnamed"
		}
		t.Run(name, func(t *testing.T) {
			db, _, _, _ := scratchMySQLDatabase(t)
			fixture := readMigrationFixture(t)
			loadPinnedReleaseDatabase(t, db, fixture)
			source := pinnedReleaseClient(t, fixture)
			const artifactID int64 = releasedMetricsID
			producerRun := releasedRunID(t, fixture, "success-first")
			index := slices.IndexFunc(source.artifacts.Artifacts, func(artifact *pb.Artifact) bool {
				return artifact.GetId() == artifactID
			})
			require.NotEqual(t, -1, index)
			props := source.artifacts.Artifacts[index].GetCustomProperties()
			props[""] = &pb.Value{Value: &pb.Value_IntValue{IntValue: 99}}
			if onlyUnnamed {
				delete(props, "accuracy")
				delete(props, "loss")
			}

			ctx := context.Background()
			report, err := mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
			require.NoError(t, err)
			primary, sibling := mlmd.ArtifactUUID(artifactID), mlmd.MetricUUID(artifactID, "loss")
			runs, _ := migratedReadServers(t, db)
			task, err := runs.GetTask(ctx, &apiv2.GetTaskRequest{RunId: producerRun, TaskId: mlmd.ExecutionUUID(releasedProducerID)})
			require.NoError(t, err)
			outputs := task.GetOutputs().GetArtifacts()
			metricOutput := slices.IndexFunc(outputs, func(output *apiv2.PipelineTask_InputOutputs_IOArtifact) bool {
				return output.GetArtifactKey() == "metrics"
			})
			if onlyUnnamed {
				require.Contains(t, report.Skipped, mlmd.Skip{
					Kind: "artifact", ID: artifactID, Reason: "metrics artifact has no named scalar numeric property",
				})
				require.Equal(t, fixture.Assertions.Counts.Target["artifacts"]-2, report.Artifacts)
				// Both the original and cached executions link to this artifact.
				require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"]-2, report.Links)
				require.Equal(t, 2, report.SkippedByReason["event"]["artifact is missing or skipped"])
				require.Equal(t, -1, metricOutput)
				var count int
				require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM artifact_tasks WHERE ArtifactID=?", primary).Scan(&count))
				require.Zero(t, count)
				return
			}

			require.Contains(t, report.Skipped, mlmd.Skip{
				Kind: "metric", ID: artifactID, Source: fmt.Sprintf(`mlmd.artifact_properties[artifact_id=%d,name=""]`, artifactID), Reason: "scalar metric name is empty",
			})
			require.Equal(t, fixture.Assertions.Counts.Target["artifacts"], report.Artifacts)
			require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"], report.Links)
			require.NotEqual(t, -1, metricOutput)
			output := outputs[metricOutput].GetArtifacts()
			require.Len(t, output, 1)
			require.Equal(t, primary, output[0].GetArtifactId())
			require.Equal(t, "accuracy", output[0].GetName())
			require.Equal(t, 0.875, output[0].GetNumberValue())
			require.Equal(t, 0.125, output[0].GetMetadata()["loss"].GetNumberValue())
			require.NotContains(t, output[0].GetMetadata(), "")
			var value float64
			require.NoError(t, db.QueryRow("SELECT NumberValue FROM artifacts WHERE UUID=?", sibling).Scan(&value))
			require.Equal(t, 0.125, value)
		})
	}
}

func TestMySQLPinned218LongMetricNames(t *testing.T) {
	db, _, _, _ := scratchMySQLDatabase(t)
	fixture := readMigrationFixture(t)
	loadPinnedReleaseDatabase(t, db, fixture)
	source := pinnedReleaseClient(t, fixture)

	const artifactID int64 = releasedMetricsID
	prefix := strings.Repeat("界", 128)
	accuracy, loss := prefix+"-accuracy", prefix+"-loss"
	metricIndex := slices.IndexFunc(source.artifacts.Artifacts, func(artifact *pb.Artifact) bool {
		return artifact.GetId() == artifactID
	})
	require.NotEqual(t, -1, metricIndex)
	metrics := source.artifacts.Artifacts[metricIndex].GetCustomProperties()
	const accuracyValue, lossValue = 0.875, 0.125
	require.Equal(t, accuracyValue, metrics["accuracy"].GetDoubleValue())
	require.Equal(t, lossValue, metrics["loss"].GetDoubleValue())
	metrics[accuracy], metrics[loss] = metrics["accuracy"], metrics["loss"]
	delete(metrics, "accuracy")
	delete(metrics, "loss")

	report, err := mlmd.Migrate(context.Background(), source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, fixture.Assertions.Counts.Target["artifacts"], report.Artifacts)
	require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"], report.Links)

	primaryID, secondaryID := mlmd.ArtifactUUID(artifactID), mlmd.MetricUUID(artifactID, loss)
	require.NotEqual(t, primaryID, secondaryID)
	for id, want := range map[string]float64{primaryID: accuracyValue, secondaryID: lossValue} {
		var name string
		var value float64
		require.NoError(t, db.QueryRow("SELECT Name, NumberValue FROM artifacts WHERE UUID=?", id).Scan(&name, &value))
		require.Equal(t, prefix, name)
		require.Equal(t, want, value)
	}
	var runID string
	producerID := mlmd.ExecutionUUID(releasedProducerID)
	require.NoError(t, db.QueryRow("SELECT RunUUID FROM tasks WHERE UUID=?", producerID).Scan(&runID))
	runs, _ := migratedReadServers(t, db)
	task, err := runs.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: producerID})
	require.NoError(t, err)
	metricOutput := slices.IndexFunc(task.GetOutputs().GetArtifacts(), func(output *apiv2.PipelineTask_InputOutputs_IOArtifact) bool {
		return output.GetArtifactKey() == "metrics"
	})
	require.NotEqual(t, -1, metricOutput)
	artifacts := task.GetOutputs().GetArtifacts()[metricOutput].GetArtifacts()
	require.Len(t, artifacts, 1)
	primary := artifacts[0]
	require.Equal(t, primaryID, primary.GetArtifactId())
	require.Equal(t, prefix, primary.GetName())
	require.Equal(t, accuracyValue, primary.GetNumberValue())
	require.Contains(t, primary.GetMetadata(), accuracy)
	require.Contains(t, primary.GetMetadata(), loss)
	require.Equal(t, accuracyValue, primary.GetMetadata()[accuracy].GetNumberValue())
	require.Equal(t, lossValue, primary.GetMetadata()[loss].GetNumberValue())
}

func TestMySQLPinned218ArtifactLineage(t *testing.T) {
	// Use the captured run and vary the source evidence as in PR 1's
	// component-input and iterator-output contract cases.
	for _, parentKey := range []string{"incoming-dataset", "unrelated-dataset"} {
		t.Run(parentKey, func(t *testing.T) {
			db, _, _, _ := scratchMySQLDatabase(t)
			fixture := readMigrationFixture(t)
			loadPinnedReleaseDatabase(t, db, fixture)
			var runID, spec string
			require.NoError(t, db.QueryRow("SELECT UUID, PipelineSpecManifest FROM run_details WHERE DisplayName='success-first'").Scan(&runID, &spec))
			const oldBinding = "taskOutputArtifact:\n                outputArtifactKey: dataset\n                producerTask: produce"
			require.Equal(t, 1, strings.Count(spec, oldBinding))
			_, err := db.Exec("UPDATE run_details SET PipelineSpecManifest=? WHERE UUID=?",
				strings.Replace(spec, oldBinding, "componentInputArtifact: incoming-dataset", 1), runID)
			require.NoError(t, err)

			source := pinnedReleaseClient(t, fixture)
			for _, execution := range source.executions.Executions {
				if execution.GetId() == releasedProducerID {
					execution.CustomProperties["iteration_index"] = &pb.Value{Value: &pb.Value_IntValue{IntValue: 0}}
				}
			}
			source.events.Events = append(source.events.Events, &pb.Event{
				ExecutionId: proto.Int64(1), ArtifactId: proto.Int64(releasedDatasetID), Type: pb.Event_INPUT.Enum(), Path: namedEventPath(parentKey),
			})
			report, err := mlmd.Migrate(context.Background(), source, db, fixtureMigrationOptions)
			require.NoError(t, err)

			producerID, consumerID, datasetID := mlmd.ExecutionUUID(releasedProducerID), mlmd.ExecutionUUID(4), mlmd.ArtifactUUID(releasedDatasetID)
			var outputType apiv2.IOType
			var iteration int64
			var producerJSON []byte
			require.NoError(t, db.QueryRow("SELECT Type, Iteration, Producer FROM artifact_tasks WHERE TaskID=? AND ArtifactID=? AND ArtifactKey='dataset'",
				producerID, datasetID).Scan(&outputType, &iteration, &producerJSON))
			require.Equal(t, apiv2.IOType_ITERATOR_OUTPUT, outputType)
			require.Zero(t, iteration)
			require.JSONEq(t, `{"taskName":"produce","iteration":"0"}`, string(producerJSON))

			runs, _ := migratedReadServers(t, db)
			producer, err := runs.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: producerID})
			require.NoError(t, err)
			dataset := slices.IndexFunc(producer.GetOutputs().GetArtifacts(), func(output *apiv2.PipelineTask_InputOutputs_IOArtifact) bool {
				return output.GetArtifactKey() == "dataset"
			})
			require.NotEqual(t, -1, dataset)
			output := producer.GetOutputs().GetArtifacts()[dataset]
			require.Equal(t, apiv2.IOType_ITERATOR_OUTPUT, output.GetType())
			require.NotNil(t, output.GetProducer().Iteration)
			require.Zero(t, output.GetProducer().GetIteration())

			consumer, err := runs.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: consumerID})
			require.NoError(t, err)
			var key string
			require.NoError(t, db.QueryRow("SELECT Fingerprint FROM tasks WHERE UUID=?", consumerID).Scan(&key))
			if parentKey == "incoming-dataset" {
				var inputType apiv2.IOType
				require.NoError(t, db.QueryRow("SELECT Type FROM artifact_tasks WHERE TaskID=? AND ArtifactID=? AND ArtifactKey='dataset'",
					consumerID, datasetID).Scan(&inputType))
				require.Equal(t, apiv2.IOType_COMPONENT_INPUT, inputType)
				require.Len(t, consumer.GetInputs().GetArtifacts(), 1)
				require.Equal(t, apiv2.IOType_COMPONENT_INPUT, consumer.GetInputs().GetArtifacts()[0].GetType())
				var expectedKey string
				for _, candidate := range fixture.Expected.CacheBackfill {
					if candidate.TargetUUID == consumerID {
						expectedKey = candidate.NativeFingerprint
						break
					}
				}
				require.NotEmpty(t, expectedKey)
				require.Equal(t, expectedKey, key)
			} else {
				require.Empty(t, consumer.GetInputs().GetArtifacts())
				require.Empty(t, key)
				require.Equal(t, 1, report.SkippedByReason["event"]["artifact input has no verified parent component input"])
			}
		})
	}
}

// Use the native handlers and stores against the migrated database. Only
// services unrelated to historical reads use the fake client manager.
type migratedReadClients struct {
	*resource.FakeClientManager
	run      *storage.RunStore
	task     *storage.TaskStore
	artifact *storage.ArtifactStore
	link     *storage.ArtifactTaskStore
}

func (c migratedReadClients) RunStore() storage.RunStoreInterface                   { return c.run }
func (c migratedReadClients) TaskStore() storage.TaskStoreInterface                 { return c.task }
func (c migratedReadClients) ArtifactStore() storage.ArtifactStoreInterface         { return c.artifact }
func (c migratedReadClients) ArtifactTaskStore() storage.ArtifactTaskStoreInterface { return c.link }

func migratedReadServers(t *testing.T, db *sql.DB) (*server.RunServer, *server.ArtifactServer) {
	t.Helper()
	ensureMigratedRunReadSchema(t, db)
	manager := migrationReadManager(t, db)
	return server.NewRunServer(manager, &server.RunServerOptions{}), server.NewArtifactServer(manager)
}

func ensureMigratedRunReadSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	// The surrounding KFP schema is reconciled by startup in PR 3.
	// This nullable column is required to read runs with the current API.
	_, err := db.Exec("ALTER TABLE run_details ADD COLUMN EnableCaching boolean NULL, ALGORITHM=INSTANT")
	require.NoError(t, err)
	// Run and job tag tables are likewise created by startup AutoMigrate in
	// production; the read API queries them when loading runs and jobs.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS run_tags (
		RunId varchar(191) NOT NULL,
		TagKey varchar(63) NOT NULL,
		TagValue varchar(63) NOT NULL,
		PRIMARY KEY (RunId, TagKey),
		INDEX idx_run_tags_key_value_id (TagKey, TagValue, RunId),
		CONSTRAINT run_tags_RunId_run_details_UUID_foreign FOREIGN KEY (RunId) REFERENCES run_details(UUID) ON DELETE CASCADE ON UPDATE CASCADE
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS job_tags (
		JobId varchar(191) NOT NULL,
		TagKey varchar(63) NOT NULL,
		TagValue varchar(63) NOT NULL,
		PRIMARY KEY (JobId, TagKey),
		INDEX idx_job_tags_key_value_id (TagKey, TagValue, JobId),
		CONSTRAINT job_tags_JobId_jobs_UUID_foreign FOREIGN KEY (JobId) REFERENCES jobs(UUID) ON DELETE CASCADE ON UPDATE CASCADE
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	require.NoError(t, err)
}

func migrationReadManager(t *testing.T, db *sql.DB) *resource.ResourceManager {
	t.Helper()
	return resource.NewResourceManager(migrationReadClients(t, db), &resource.ResourceManagerOptions{})
}

func migrationReadClients(t *testing.T, db *sql.DB) migratedReadClients {
	t.Helper()
	clock, uuid := util.NewFakeTimeForEpoch(), util.NewUUIDGenerator()
	d := dialect.NewDBDialect("mysql")
	clients := migratedReadClients{
		FakeClientManager: resource.NewFakeClientManagerOrFatalV2(),
		run:               storage.NewRunStore(db, clock, d), task: storage.NewTaskStore(db, clock, uuid, d),
		artifact: storage.NewArtifactStore(db, clock, uuid, d), link: storage.NewArtifactTaskStore(db, uuid, d),
	}
	experiments, err := storage.NewExperimentStore(db, clock, uuid, d)
	require.NoError(t, err)
	clients.SetExperimentStore(experiments)
	return clients
}

func assertMigratedAPI(t *testing.T, db *sql.DB, fixture migrationFixture, experimentID, fingerprint string, linkByID map[string]map[string]any) {
	t.Helper()
	runs, artifacts := migratedReadServers(t, db)
	ctx := context.Background()

	listedRuns, err := runs.ListRuns(ctx, &apiv2.ListRunsRequest{PageSize: 100})
	require.NoError(t, err)
	require.Len(t, listedRuns.GetRuns(), len(fixture.Expected.API))
	experimentRuns, err := runs.ListRuns(ctx, &apiv2.ListRunsRequest{ExperimentId: experimentID, PageSize: 100})
	require.NoError(t, err)
	var expectedRunIDs, actualRunIDs []string
	for _, row := range fixture.Source["kfp"]["run_details"] {
		require.Equal(t, experimentID, row["ExperimentUUID"], "captured run %s", row["UUID"])
		expectedRunIDs = append(expectedRunIDs, row["UUID"].(string))
	}
	for _, run := range experimentRuns.GetRuns() {
		require.Equal(t, experimentID, run.GetExperimentId(), "listed run %s", run.GetRunId())
		actualRunIDs = append(actualRunIDs, run.GetRunId())
	}
	require.ElementsMatch(t, expectedRunIDs, actualRunIDs)
	for _, expected := range fixture.Expected.API {
		run, err := runs.GetRun(ctx, &apiv2.GetRunRequest{RunId: expected.RunID, View: apiv2.GetRunRequest_FULL.Enum()})
		require.NoError(t, err)
		require.Len(t, run.GetTasks(), len(expected.TaskIDs))
		listed, err := runs.ListTasks(ctx, &apiv2.ListTasksRequest{RunId: expected.RunID, PageSize: 100})
		require.NoError(t, err)
		var ids []string
		for _, task := range listed.GetTasks() {
			ids = append(ids, task.GetTaskId())
		}
		require.ElementsMatch(t, expected.TaskIDs, ids)
	}
	for _, expected := range fixture.Expected.Tasks {
		task, err := runs.GetTask(ctx, &apiv2.GetTaskRequest{RunId: expected.Fields["RunUUID"].(string), TaskId: expected.TargetUUID})
		require.NoError(t, err)
		require.Equal(t, expected.TargetUUID, task.GetTaskId())
		require.EqualValues(t, expected.Fields["State"], task.GetState())
		parent, _ := expected.Fields["ParentTaskUUID"].(string)
		require.Equal(t, parent, task.GetParentTaskId())
		status, _ := expected.Fields["StatusMetadata"].(map[string]any)
		custom, _ := status["customProperties"].(map[string]any)
		cached, _ := custom["cached_task_id"].(string)
		require.Equal(t, cached, task.GetCachedTaskId())
	}
	listedArtifacts, err := artifacts.ListArtifacts(ctx, &apiv2.ListArtifactRequest{PageSize: 100})
	require.NoError(t, err)
	require.Len(t, listedArtifacts.GetArtifacts(), len(fixture.Expected.Artifacts))
	for _, expected := range fixture.Expected.Artifacts {
		artifact, err := artifacts.GetArtifact(ctx, &apiv2.GetArtifactRequest{ArtifactId: expected.TargetUUID})
		require.NoError(t, err)
		require.Equal(t, expected.Fields["Name"], artifact.GetName())
		require.Equal(t, expected.Fields["Namespace"], artifact.GetNamespace())
	}
	for _, expected := range fixture.Expected.API {
		links, err := artifacts.ListArtifactTasks(ctx, &apiv2.ListArtifactTasksRequest{RunIds: []string{expected.RunID}, PageSize: 100})
		require.NoError(t, err)
		var want, actual []string
		for id, link := range linkByID {
			if link["RunUUID"] == expected.RunID {
				want = append(want, id)
			}
		}
		for _, link := range links.GetArtifactTasks() {
			expected, exists := linkByID[link.GetId()]
			require.True(t, exists, "unexpected link %s", link.GetId())
			require.Equal(t, expected["ArtifactID"], link.GetArtifactId())
			require.Equal(t, expected["TaskID"], link.GetTaskId())
			require.Equal(t, expected["ArtifactKey"], link.GetKey())
			require.EqualValues(t, expected["Type"], link.GetType())
			if producer, found := expected["Producer"].(map[string]any); found {
				require.Equal(t, producer["taskName"], link.GetProducer().GetTaskName())
				require.NotNil(t, link.GetProducer().Iteration)
				require.Equal(t, producer["iteration"], fmt.Sprint(link.GetProducer().GetIteration()))
			} else {
				require.Nil(t, link.GetProducer())
			}
			actual = append(actual, link.GetId())
		}
		require.ElementsMatch(t, want, actual)
	}
	expectedLink := fixture.Expected.ArtifactTasks[0].Fields
	taskID, artifactID := expectedLink["TaskID"].(string), expectedLink["ArtifactID"].(string)
	for _, request := range []*apiv2.ListArtifactTasksRequest{
		{TaskIds: []string{taskID}, PageSize: 100},
		{ArtifactIds: []string{artifactID}, PageSize: 100},
	} {
		links, err := artifacts.ListArtifactTasks(ctx, request)
		require.NoError(t, err)
		var want, actual []string
		for id, link := range linkByID {
			if link["TaskID"] == taskID && len(request.TaskIds) != 0 ||
				link["ArtifactID"] == artifactID && len(request.ArtifactIds) != 0 {
				want = append(want, id)
			}
		}
		for _, link := range links.GetArtifactTasks() {
			actual = append(actual, link.GetId())
		}
		require.ElementsMatch(t, want, actual)
	}
	hit, err := runs.FindCachedTask(ctx, &apiv2.FindCachedTaskRequest{Namespace: "kubeflow", CacheFingerprint: fingerprint})
	require.NoError(t, err)
	require.Equal(t, mlmd.ExecutionUUID(releasedProducerID), hit.GetTask().GetTaskId())
	require.Len(t, hit.GetTask().GetOutputs().GetParameters(), 1)
	require.Equal(t, "fixture-produced", hit.GetTask().GetOutputs().GetParameters()[0].GetValue().GetStringValue())
}
