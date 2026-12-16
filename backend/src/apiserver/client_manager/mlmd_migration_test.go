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

package clientmanager

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmdfixture"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/require"
)

type emptyMigrationSource struct {
	pb.UnimplementedMetadataStoreServiceServer
}

func (emptyMigrationSource) GetExecutions(context.Context, *pb.GetExecutionsRequest) (*pb.GetExecutionsResponse, error) {
	return &pb.GetExecutionsResponse{}, nil
}
func (emptyMigrationSource) GetArtifacts(context.Context, *pb.GetArtifactsRequest) (*pb.GetArtifactsResponse, error) {
	return &pb.GetArtifactsResponse{}, nil
}

func installStartupFence(t *testing.T, db *sql.DB, api, scheduler string) {
	t.Helper()
	// The fake cluster models an administrator who has confirmed shutdown.
	_, err := db.Exec(fmt.Sprintf(`CREATE VIEW mlmd_cutover_fence AS SELECT
		'kubeflow' AS Namespace, '%s' AS OldAPI, 'api-uid' AS OldAPIUID,
		'%s' AS Scheduler, 'scheduler-uid' AS SchedulerUID,
		1 AS WritersFenced`, api, scheduler))
	require.NoError(t, err)
}

func runMigrationStartup(t *testing.T, settings map[string]any, timeout time.Duration, kubeconfig, endpoint string, withMLMD bool, extraEnv ...string) ([]byte, error) {
	t.Helper()
	var host, port string
	if withMLMD {
		var err error
		host, port, err = net.SplitHostPort(endpoint)
		require.NoError(t, err)
	}
	env := []string{
		"KFP_MLMD_TEST_ALLOW_CUTOVER=true",
		"KUBECONFIG=" + kubeconfig, "POD_NAME=new-api",
		"MLMD_MIGRATION_AVAILABLE_DISK_BYTES=1073741824", "MLMD_MIGRATION_DATABASE_BYTES=1048576",
		"METADATA_GRPC_SERVICE_HOST=" + host, "METADATA_GRPC_SERVICE_PORT=" + port,
	}
	return runReleasedStartup(t, settings, timeout, append(env, extraEnv...)...)
}

func TestMLMDStartupMigrationAndNativeRestart(t *testing.T) {
	dsn := os.Getenv("KFP_MLMD_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("set KFP_MLMD_MYSQL_TEST_DSN to a disposable loopback MySQL service")
	}
	db, settings := releasedStartupDatabase(t, dsn)
	restoreReleasedStartupFixture(t, db)
	// This test covers startup routing and completion. The migration package's
	// released-source tests cover nonempty graph conversion.
	_, err := db.Exec("DELETE FROM tasks")
	require.NoError(t, err)
	_, err = db.Exec("DELETE FROM run_details")
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE released_tasks LIKE tasks")
	require.NoError(t, err)
	endpoint := mlmdfixture.ServeMLMD(t, emptyMigrationSource{})
	var oldPodPresent atomic.Bool
	oldPodPresent.Store(true)
	var recurringRunning atomic.Bool
	kubeconfig := mlmdfixture.ServeKubernetes(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/kubeflow/deployments/replacement-scheduler":
			if recurringRunning.Load() {
				_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"replacement-scheduler","namespace":"kubeflow","uid":"scheduler-uid","generation":1},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"replacement-scheduler"}}},"status":{"observedGeneration":1}}`))
			} else {
				_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"replacement-scheduler","namespace":"kubeflow","uid":"scheduler-uid","generation":1},"spec":{"replicas":0,"selector":{"matchLabels":{"app":"replacement-scheduler"}}},"status":{"observedGeneration":1}}`))
			}
		case "/apis/apps/v1/namespaces/kubeflow/deployments/replacement-api":
			if oldPodPresent.Load() {
				_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"replacement-api","namespace":"kubeflow","uid":"api-uid","generation":1},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"replacement-api"}},"template":{"spec":{"containers":[{"name":"ml-pipeline-api-server","image":"test/new"}]}}},"status":{"observedGeneration":1,"replicas":2,"updatedReplicas":1}}`))
			} else {
				_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"replacement-api","namespace":"kubeflow","uid":"api-uid","generation":1},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"replacement-api"}},"template":{"spec":{"containers":[{"name":"ml-pipeline-api-server","image":"test/new"}]}}},"status":{"observedGeneration":1,"replicas":1,"updatedReplicas":1}}`))
			}

		case "/api/v1/namespaces/kubeflow/pods":
			if r.URL.Query().Get("labelSelector") == "app=replacement-scheduler" {
				_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","items":[]}`))
				return
			}
			if oldPodPresent.Load() {
				_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","items":[{"metadata":{"name":"new-api"},"spec":{"containers":[{"name":"ml-pipeline-api-server","image":"test/new"}]},"status":{"containerStatuses":[{"name":"ml-pipeline-api-server","imageID":"sha256:new"}]}},{"metadata":{"name":"old-api"},"spec":{"containers":[{"name":"ml-pipeline-api-server","image":"test/old"}]},"status":{"containerStatuses":[{"name":"ml-pipeline-api-server","imageID":"sha256:old"}]}}]}`))
			} else {
				_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","items":[{"metadata":{"name":"new-api"},"spec":{"containers":[{"name":"ml-pipeline-api-server","image":"test/new"}]},"status":{"containerStatuses":[{"name":"ml-pipeline-api-server","imageID":"sha256:new"}]}}]}`))
			}
		case "/apis/argoproj.io/v1alpha1/workflows":
			_, _ = w.Write([]byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"WorkflowList","items":[]}`))
		default:
			http.NotFound(w, r)
		}
	})
	start := func(withMLMD, wantSuccess bool) string {
		output, err := runMigrationStartup(t, settings, 90*time.Second, kubeconfig, endpoint, withMLMD, "KFP_MLMD_API_DEPLOYMENT=replacement-api")
		if wantSuccess {
			require.NoError(t, err, string(output))
		} else {
			require.Error(t, err, string(output))
		}
		return string(output)
	}
	require.Contains(t, start(true, false), "read administrator's MLMD cutover record")
	installStartupFence(t, db, "replacement-api", "replacement-scheduler")
	require.Contains(t, start(true, false), "old replicas may restart")
	required, err := mlmd.NeedsMigration(context.Background(), db)
	require.NoError(t, err)
	require.True(t, required, "mixed-version rollout must fail before migration")
	oldPodPresent.Store(false)
	recurringRunning.Store(true)
	require.Contains(t, start(true, false), "recurring-run controller must be scaled to zero")
	recurringRunning.Store(false)
	start(true, true)
	required, err = mlmd.NeedsMigration(context.Background(), db)
	require.NoError(t, err)
	require.False(t, required)
	output, err := runReleasedStartup(t, settings, time.Minute, "KFP_MLMD_TEST_ALLOW_CUTOVER=false")
	require.NoError(t, err, string(output))

	_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
	require.NoError(t, err)
	output, err = runReleasedStartup(t, settings, time.Minute, "KFP_MLMD_TEST_ALLOW_CUTOVER=false")
	require.Error(t, err, string(output))
	require.Contains(t, string(output), mlmd.CutoverHoldMessage)
	state, err := mlmd.ClassifyStartup(context.Background(), db, "mysql")
	require.NoError(t, err)
	require.Equal(t, mlmd.CleanupPending, state, "a held release must retain the migration backup")

	_, err = db.Exec("UPDATE mlmd_migration_complete SET Evidence=NULL WHERE ID=1")
	require.NoError(t, err)
	require.Contains(t, start(false, false), "cleanup evidence is missing")
	state, err = mlmd.ClassifyStartup(context.Background(), db, "mysql")
	require.NoError(t, err)
	require.Equal(t, mlmd.CleanupPending, state)
	start(true, true)
	state, err = mlmd.ClassifyStartup(context.Background(), db, "mysql")
	require.NoError(t, err)
	require.Equal(t, mlmd.Native, state)
}

func TestMLMD218ReleasedStartupMigration(t *testing.T) {
	for _, mode := range []string{"API", "CLI"} {
		t.Run(mode, func(t *testing.T) {
			dsn := os.Getenv("KFP_MLMD_MYSQL_TEST_DSN")
			if dsn == "" {
				t.Skip("set KFP_MLMD_MYSQL_TEST_DSN to a disposable loopback MySQL service")
			}
			db, settings := releasedStartupDatabase(t, dsn)
			scheduler := "ml-pipeline-scheduledworkflow"
			if mode == "CLI" {
				scheduler = "stage-scheduler"
			}
			installStartupFence(t, db, "ml-pipeline", scheduler)
			restoreReleasedStartupFixture(t, db)
			directory := "../migration/mlmd/testdata/release_218"
			var fixture struct {
				Source   map[string]map[string][]map[string]any
				Expected releasedNativeRows
			}
			data, err := os.ReadFile(filepath.Join(directory, "migration_fixture.json"))
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(data, &fixture))
			data, err = os.ReadFile(filepath.Join(directory, "workflows.json"))
			require.NoError(t, err)
			var workflows struct {
				Items []json.RawMessage `json:"items"`
			}
			require.NoError(t, json.Unmarshal(data, &workflows))
			require.NotEmpty(t, workflows.Items)

			const installationUUID = "11111111-2222-4333-8444-555555555555"
			_, err = db.Exec("INSERT INTO transfer_identities (ID, UUID) VALUES (1, ?)", installationUUID)
			require.NoError(t, err)
			_, err = db.Exec("INSERT INTO transfer_receipts (`Key`, Source, Namespace, Kind, SourceID, TargetID, Digest, NamePrefix) VALUES (?, ?, 'kubeflow', 'run', 'source', 'target', 'digest', 'released-')", "fixture-receipt", installationUUID)
			require.NoError(t, err)
			_, err = db.Exec(`ALTER TABLE transfer_receipts
				ADD COLUMN LocalNote VARCHAR(16) NULL,
				ADD COLUMN LocalClass INT NOT NULL DEFAULT 0,
				ADD COLUMN LocalKindWidth INT GENERATED ALWAYS AS (CHAR_LENGTH(Kind)) STORED NOT NULL`)
			require.NoError(t, err)
			_, err = db.Exec("UPDATE transfer_receipts SET LocalNote='keep', LocalClass=7 WHERE `Key`='fixture-receipt'")
			require.NoError(t, err)
			checkReceipt := func() int64 {
				var tableID int64
				require.NoError(t, db.QueryRow("SELECT TABLE_ID FROM information_schema.INNODB_TABLES WHERE NAME=CONCAT(DATABASE(), '/transfer_receipts')").Scan(&tableID))
				var width int
				require.NoError(t, db.QueryRow("SELECT CHARACTER_MAXIMUM_LENGTH FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='transfer_receipts' AND COLUMN_NAME='Source'").Scan(&width))
				require.Equal(t, 36, width)
				var source, prefix, note string
				var class, kindWidth int
				require.NoError(t, db.QueryRow("SELECT Source, NamePrefix, LocalNote, LocalClass, LocalKindWidth FROM transfer_receipts WHERE `Key`='fixture-receipt'").Scan(&source, &prefix, &note, &class, &kindWidth))
				require.Equal(t, installationUUID, source)
				require.Equal(t, "released-", prefix)
				require.Equal(t, "keep", note)
				require.Equal(t, 7, class)
				require.Equal(t, 3, kindWidth)
				return tableID
			}
			receiptTableID := checkReceipt()
			readCachingTableIDs := func() [2]int64 {
				var ids [2]int64
				for i, table := range []string{"jobs", "run_details"} {
					require.NoError(t, db.QueryRow("SELECT TABLE_ID FROM information_schema.INNODB_TABLES WHERE NAME=CONCAT(DATABASE(), '/', ?)", table).Scan(&ids[i]))
				}
				return ids
			}
			cachingTableIDs := readCachingTableIDs()
			source := mlmdfixture.ReadCapturedGraph(t, fixture.Source["mlmd"]).Source()
			endpoint := mlmdfixture.ServeMLMD(t, mlmdfixture.Server{Source: source})
			var apiPodPresent atomic.Bool
			apiPodPresent.Store(mode == "API")
			kubeconfig := mlmdfixture.ServeKubernetes(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/apis/apps/v1/namespaces/kubeflow/deployments/" + scheduler:
					_, _ = fmt.Fprintf(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":%q,"namespace":"kubeflow","uid":"scheduler-uid","generation":1},"spec":{"replicas":0,"selector":{"matchLabels":{"app":"ml-pipeline-scheduledworkflow"}}},"status":{"observedGeneration":1}}`, scheduler)
				case "/apis/apps/v1/namespaces/kubeflow/deployments/ml-pipeline":
					if apiPodPresent.Load() {
						_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"ml-pipeline","namespace":"kubeflow","uid":"api-uid","generation":1},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"ml-pipeline"}},"template":{"spec":{"containers":[{"name":"ml-pipeline-api-server","image":"test/new"}]}}},"status":{"observedGeneration":1,"replicas":1,"updatedReplicas":1}}`))
					} else {
						_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"ml-pipeline","namespace":"kubeflow","uid":"api-uid","generation":1},"spec":{"replicas":0,"selector":{"matchLabels":{"app":"ml-pipeline"}},"template":{"spec":{"containers":[{"name":"ml-pipeline-api-server","image":"test/old"}]}}},"status":{"observedGeneration":1,"replicas":0,"updatedReplicas":0}}`))
					}

				case "/api/v1/namespaces/kubeflow/pods":
					if r.URL.Query().Get("labelSelector") == "app=ml-pipeline-scheduledworkflow" {
						_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","items":[]}`))
						return
					}
					if apiPodPresent.Load() {
						_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","items":[{"metadata":{"name":"new-api"},"spec":{"containers":[{"name":"ml-pipeline-api-server","image":"test/new"}]},"status":{"containerStatuses":[{"name":"ml-pipeline-api-server","imageID":"sha256:new"}]}}]}`))
					} else {
						_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","items":[]}`))
					}
				case "/apis/argoproj.io/v1alpha1/workflows":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"apiVersion": "argoproj.io/v1alpha1", "kind": "WorkflowList", "items": workflows.Items,
					})
				default:
					http.NotFound(w, r)
				}
			})
			start := func(withMLMD bool) {
				output, err := runMigrationStartup(t, settings, 120*time.Second, kubeconfig, endpoint, withMLMD)
				require.NoError(t, err, string(output))
			}
			if mode == "CLI" {
				binary := filepath.Join(t.TempDir(), "mlmd-migrate")
				build := exec.Command("go", "build", "-tags=mlmd_migration_test", "-o", binary, "github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd/cmd/mlmd-migrate")
				output, err := build.CombinedOutput()
				require.NoError(t, err, string(output))
				ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
				defer cancel()
				command := exec.CommandContext(ctx, binary,
					"--recurring-deployment="+scheduler,
					"--mlmd-address="+endpoint,
					"--multi-user=false",
					"--available-disk-bytes=1073741824",
					"--mlmd-database-bytes=1048576",
				)
				mysqlConfig, err := mysqlDriver.ParseDSN(dsn)
				require.NoError(t, err)
				mysqlConfig.DBName = settings[mysqlDBName].(string)
				command.Env = append(os.Environ(), "KFP_MLMD_MYSQL_DSN="+mysqlConfig.FormatDSN(), "KUBECONFIG="+kubeconfig)
				output, err = command.CombinedOutput()
				require.NoError(t, ctx.Err(), string(output))
				require.NoError(t, err, string(output))
				assertReleasedNativeRows(t, db, fixture.Expected)
				apiPodPresent.Store(true)
				blocker, err := db.Begin()
				require.NoError(t, err)
				defer blocker.Rollback()
				var jobs int
				require.NoError(t, blocker.QueryRow("SELECT COUNT(*) FROM jobs").Scan(&jobs))
				output, err = runMigrationStartup(t, settings, 25*time.Second, kubeconfig, endpoint, false)
				require.Error(t, err, string(output))
				require.Contains(t, string(output), "add jobs.EnableCaching with MySQL ALGORITHM=INSTANT")
				require.Contains(t, string(output), "Error 1205")
				require.NoError(t, blocker.Rollback())
				start(false)
			} else {
				_, err := db.Exec("ALTER TABLE jobs ROW_FORMAT=COMPRESSED")
				require.NoError(t, err)
				output, err := runMigrationStartup(t, settings, 120*time.Second, kubeconfig, endpoint, true)
				require.Error(t, err, string(output))
				require.Contains(t, string(output), "cannot add jobs.EnableCaching with MySQL ALGORITHM=INSTANT on ROW_FORMAT=COMPRESSED")
				state, err := mlmd.ClassifyStartup(t.Context(), db, "mysql")
				require.NoError(t, err)
				require.Equal(t, mlmd.MigrationRequired, state)

				_, err = db.Exec("ALTER TABLE jobs ROW_FORMAT=DYNAMIC")
				require.NoError(t, err)
				cachingTableIDs = readCachingTableIDs()
				start(true)
			}
			required, err := mlmd.NeedsMigration(context.Background(), db)
			require.NoError(t, err)
			require.False(t, required)
			assertReleasedNativeRows(t, db, fixture.Expected)
			var transferredUUID string
			require.NoError(t, db.QueryRow("SELECT UUID FROM transfer_identities WHERE `Key`='installation'").Scan(&transferredUUID))
			require.Equal(t, installationUUID, transferredUUID)
			require.Equal(t, receiptTableID, checkReceipt(), "startup must preserve the physical receipt table")
			require.Equal(t, cachingTableIDs, readCachingTableIDs(), "adding EnableCaching must not rebuild jobs or run_details")
			start(false)
			assertReleasedNativeRows(t, db, fixture.Expected)
			require.Equal(t, receiptTableID, checkReceipt(), "native restart must preserve the physical receipt table")
			require.Equal(t, cachingTableIDs, readCachingTableIDs(), "native restart must preserve the caching tables")
		})
	}
}

type releasedNativeRow struct {
	UUID   string `json:"target_uuid"`
	Fields map[string]any
}

type releasedNativeRows struct {
	Tasks     []releasedNativeRow `json:"tasks"`
	Artifacts []releasedNativeRow `json:"artifacts"`
	Links     []releasedNativeRow `json:"artifact_tasks"`
}

func assertReleasedNativeRows(t *testing.T, db *sql.DB, expected releasedNativeRows) {
	t.Helper()
	for _, projection := range []struct {
		table  string
		fields []string
		rows   []releasedNativeRow
	}{
		{"tasks", []string{"RunUUID", "Name", "State", "Type", "ParentTaskUUID", "CachedTaskUUID"}, expected.Tasks},
		{"artifacts", []string{"Name", "Type", "URI", "URIHash", "NumberValue"}, expected.Artifacts},
		{"artifact_tasks", []string{"RunUUID", "TaskID", "ArtifactID", "ArtifactKey", "Type", "Producer"}, expected.Links},
	} {
		table, fields, rows := projection.table, projection.fields, projection.rows
		require.NotEmpty(t, rows, table)
		var count int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM "+table).Scan(&count))
		require.Equal(t, len(rows), count, table)
		query := "SELECT JSON_ARRAY(" + strings.Join(fields, ",") + ") FROM " + table + " WHERE UUID=?"
		seen := make(map[string]bool, len(rows))
		for _, expected := range rows {
			require.NotContains(t, seen, expected.UUID, table)
			seen[expected.UUID] = true
			var actual string
			require.NoError(t, db.QueryRow(query, expected.UUID).Scan(&actual), "%s %s", table, expected.UUID)
			values := make([]any, 0, len(fields))
			for _, field := range fields {
				value, ok := expected.Fields[field]
				if field == "CachedTaskUUID" && !ok {
					// The captured contract records the same producer in legacy status metadata.
					status, _ := expected.Fields["StatusMetadata"].(map[string]any)
					properties, _ := status["customProperties"].(map[string]any)
					value = properties["cached_task_id"]
				}
				values = append(values, value)
			}
			want, err := json.Marshal(values)
			require.NoError(t, err)
			require.JSONEq(t, string(want), actual, "%s %s", table, expected.UUID)
		}
	}
}

func TestLegacyTransferIdentityResume(t *testing.T) {
	dsn := os.Getenv("KFP_MLMD_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("set KFP_MLMD_MYSQL_TEST_DSN to a disposable loopback MySQL service")
	}
	db, _ := releasedStartupDatabase(t, dsn)
	_, err := db.Exec("CREATE TABLE transfer_identities (ID tinyint unsigned NOT NULL PRIMARY KEY, UUID varchar(36) NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)
	const identity = "11111111-2222-4333-8444-555555555555"
	_, err = db.Exec("INSERT INTO transfer_identities (ID,UUID) VALUES (1,?)", identity)
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE transfer_identities_migration_tmp (`Key` varchar(32) NOT NULL PRIMARY KEY, UUID varchar(64) NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO transfer_identities_migration_tmp (`Key`,UUID) VALUES ('installation',?)", identity)
	require.NoError(t, err)
	require.NoError(t, reconcileLegacyTransferIdentity(context.Background(), db, nil))
	_, err = db.Exec("CREATE TABLE transfer_identities_pre_migration (ID tinyint unsigned NOT NULL PRIMARY KEY, UUID varchar(36) NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO transfer_identities_pre_migration (ID,UUID) VALUES (1,?)", identity)
	require.NoError(t, err)
	require.NoError(t, reconcileLegacyTransferIdentity(context.Background(), db, nil))
	require.NoError(t, reconcileLegacyTransferIdentity(context.Background(), db, nil))
	var actual string
	require.NoError(t, db.QueryRow("SELECT UUID FROM transfer_identities WHERE `Key`='installation'").Scan(&actual))
	require.Equal(t, identity, actual)
	for _, table := range []string{"transfer_identities_migration_tmp", "transfer_identities_pre_migration"} {
		present, err := transferTableExists(context.Background(), db, table)
		require.NoError(t, err)
		require.False(t, present)
	}
}

func TestLegacyTransferIdentityResumePreservesUnqualifiedBackup(t *testing.T) {
	dsn := os.Getenv("KFP_MLMD_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("set KFP_MLMD_MYSQL_TEST_DSN to a disposable loopback MySQL service")
	}
	db, _ := releasedStartupDatabase(t, dsn)
	_, err := db.Exec("CREATE TABLE transfer_identities (`Key` varchar(32) NOT NULL PRIMARY KEY, UUID varchar(64) NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE transfer_identities_pre_migration (ID tinyint unsigned NOT NULL PRIMARY KEY, UUID varchar(36) NOT NULL, ExtraData varchar(32) NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)
	const identity = "11111111-2222-4333-8444-555555555555"
	const extraData = "legacy data"
	_, err = db.Exec("INSERT INTO transfer_identities (`Key`,UUID) VALUES ('installation',?)", identity)
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO transfer_identities_pre_migration (ID,UUID,ExtraData) VALUES (1,?,?)", identity, extraData)
	require.NoError(t, err)

	err = reconcileLegacyTransferIdentity(context.Background(), db, nil)

	var preserved string
	require.NoError(t, db.QueryRow("SELECT ExtraData FROM transfer_identities_pre_migration WHERE ID=1").Scan(&preserved))
	require.Equal(t, extraData, preserved)
	require.ErrorContains(t, err, "transfer_identities_pre_migration has unexpected columns or indexes")
}

func TestLegacyTransferIdentityConcurrentReplicas(t *testing.T) {
	dsn := os.Getenv("KFP_MLMD_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("set KFP_MLMD_MYSQL_TEST_DSN to a disposable loopback MySQL service")
	}
	db, _ := releasedStartupDatabase(t, dsn)
	_, err := db.Exec("CREATE TABLE transfer_identities (ID tinyint unsigned NOT NULL PRIMARY KEY, UUID varchar(36) NOT NULL) ENGINE=InnoDB")
	require.NoError(t, err)
	const identity = "11111111-2222-4333-8444-555555555555"
	_, err = db.Exec("INSERT INTO transfer_identities (ID,UUID) VALUES (1,?)", identity)
	require.NoError(t, err)
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- reconcileLegacyTransferIdentity(context.Background(), db, nil) }()
	}
	for range 2 {
		require.NoError(t, <-results)
	}
	var actual string
	require.NoError(t, db.QueryRow("SELECT UUID FROM transfer_identities WHERE `Key`='installation'").Scan(&actual))
	require.Equal(t, identity, actual)
	backup, err := transferTableExists(context.Background(), db, "transfer_identities_pre_migration")
	require.NoError(t, err)
	require.False(t, backup)
}
