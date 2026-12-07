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
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

type fixtureClient struct {
	pb.MetadataStoreServiceClient
	executions   *pb.GetExecutionsResponse
	artifacts    *pb.GetArtifactsResponse
	events       *pb.GetEventsByExecutionIDsResponse
	contexts     map[int64]*pb.GetContextsByExecutionResponse
	attributions map[int64][]*pb.Context
}

type flakyClient struct {
	fixtureClient
	failures int
}

type pagedClient struct{ fixtureClient }

type observedExecutionReadClient struct {
	fixtureClient
	observe func(context.Context) error
}

func (client observedExecutionReadClient) GetExecutions(ctx context.Context, request *pb.GetExecutionsRequest, options ...grpc.CallOption) (*pb.GetExecutionsResponse, error) {
	if err := client.observe(ctx); err != nil {
		return nil, err
	}
	return client.fixtureClient.GetExecutions(ctx, request, options...)
}

func (client pagedClient) GetExecutions(_ context.Context, request *pb.GetExecutionsRequest, _ ...grpc.CallOption) (*pb.GetExecutionsResponse, error) {
	const nextPageToken = "next"
	switch token := request.GetOptions().GetNextPageToken(); token {
	case "":
		return &pb.GetExecutionsResponse{Executions: client.executions.Executions[2:3], NextPageToken: proto.String(nextPageToken)}, nil
	case nextPageToken:
		return &pb.GetExecutionsResponse{Executions: client.executions.Executions[0:1]}, nil
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unexpected page token %q", token)
	}
}

func (client *flakyClient) GetExecutions(ctx context.Context, request *pb.GetExecutionsRequest, options ...grpc.CallOption) (*pb.GetExecutionsResponse, error) {
	if client.failures > 0 {
		client.failures--
		return nil, status.Error(codes.Unavailable, "temporary MLMD disconnect")
	}
	return client.fixtureClient.GetExecutions(ctx, request, options...)
}

type fixtureServer struct {
	pb.UnimplementedMetadataStoreServiceServer
	fixtureClient
}

func (server fixtureServer) GetExecutions(ctx context.Context, request *pb.GetExecutionsRequest) (*pb.GetExecutionsResponse, error) {
	return server.fixtureClient.GetExecutions(ctx, request)
}
func (server fixtureServer) GetArtifacts(ctx context.Context, request *pb.GetArtifactsRequest) (*pb.GetArtifactsResponse, error) {
	return server.fixtureClient.GetArtifacts(ctx, request)
}
func (server fixtureServer) GetContextsByExecution(ctx context.Context, request *pb.GetContextsByExecutionRequest) (*pb.GetContextsByExecutionResponse, error) {
	return server.fixtureClient.GetContextsByExecution(ctx, request)
}
func (server fixtureServer) GetContextsByArtifact(ctx context.Context, request *pb.GetContextsByArtifactRequest) (*pb.GetContextsByArtifactResponse, error) {
	return server.fixtureClient.GetContextsByArtifact(ctx, request)
}
func (server fixtureServer) GetEventsByExecutionIDs(ctx context.Context, request *pb.GetEventsByExecutionIDsRequest) (*pb.GetEventsByExecutionIDsResponse, error) {
	return server.fixtureClient.GetEventsByExecutionIDs(ctx, request)
}

func (client fixtureClient) GetExecutions(context.Context, *pb.GetExecutionsRequest, ...grpc.CallOption) (*pb.GetExecutionsResponse, error) {
	return client.executions, nil
}
func (client fixtureClient) GetArtifacts(context.Context, *pb.GetArtifactsRequest, ...grpc.CallOption) (*pb.GetArtifactsResponse, error) {
	return client.artifacts, nil
}
func (client fixtureClient) GetContextsByExecution(_ context.Context, request *pb.GetContextsByExecutionRequest, _ ...grpc.CallOption) (*pb.GetContextsByExecutionResponse, error) {
	return client.contexts[request.GetExecutionId()], nil
}
func (client fixtureClient) GetContextsByArtifact(_ context.Context, request *pb.GetContextsByArtifactRequest, _ ...grpc.CallOption) (*pb.GetContextsByArtifactResponse, error) {
	return &pb.GetContextsByArtifactResponse{Contexts: client.attributions[request.GetArtifactId()]}, nil
}
func (client fixtureClient) GetEventsByExecutionIDs(_ context.Context, request *pb.GetEventsByExecutionIDsRequest, _ ...grpc.CallOption) (*pb.GetEventsByExecutionIDsResponse, error) {
	response := &pb.GetEventsByExecutionIDsResponse{}
	for _, event := range client.events.GetEvents() {
		if slices.Contains(request.GetExecutionIds(), event.GetExecutionId()) {
			response.Events = append(response.Events, event)
		}
	}
	return response, nil
}

func sourceClient(t *testing.T) fixtureClient {
	t.Helper()
	return pinnedReleaseClient(t, readMigrationFixture(t))
}

const unsupportedExecutionID = 2000

func sourceWithUnsupportedExecution(t *testing.T) fixtureClient {
	t.Helper()
	source := sourceClient(t)
	source.executions.Executions = append(source.executions.Executions, &pb.Execution{
		Id: proto.Int64(unsupportedExecutionID), Type: proto.String("unsupported.Execution"),
	})
	source.contexts[unsupportedExecutionID] = source.contexts[2]
	return source
}

func TestReaderFollowsPagesAndSortsSparseIDs(t *testing.T) {
	client := pagedClient{fixtureClient: fixtureClient{
		executions: &pb.GetExecutionsResponse{Executions: []*pb.Execution{
			{Id: proto.Int64(1), Type: proto.String("system.ContainerExecution")},
			{Id: proto.Int64(2), Type: proto.String("system.ContainerExecution")},
			{Id: proto.Int64(3), Type: proto.String("system.ContainerExecution")},
		}},
		artifacts: &pb.GetArtifactsResponse{},
		events:    &pb.GetEventsByExecutionIDsResponse{},
	}}
	_, err := client.GetExecutions(context.Background(), &pb.GetExecutionsRequest{
		Options: &pb.ListOperationOptions{NextPageToken: proto.String("wrong")},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	snapshot, err := mlmd.ReadSnapshot(context.Background(), client)
	require.NoError(t, err)
	require.Len(t, snapshot.Executions, 2)
	require.Equal(t, int64(1), snapshot.Executions[0].GetId())
	require.Equal(t, int64(3), snapshot.Executions[1].GetId())
}

var fixtureMigrationOptions = mlmd.MigrationOptions{DiskBudget: mlmd.DiskBudget{AvailableBytes: 1 << 30, MLMDDatabaseBytes: 1 << 20}}

type largePageFixture struct {
	fixtureServer
	calls      []int32
	eventCalls []int
}

const recoveryFixtureExecutions = 151

func (server *largePageFixture) GetEventsByExecutionIDs(_ context.Context, request *pb.GetEventsByExecutionIDsRequest) (*pb.GetEventsByExecutionIDsResponse, error) {
	ids := request.GetExecutionIds()
	server.eventCalls = append(server.eventCalls, len(ids))
	reply := &pb.GetEventsByExecutionIDsResponse{}
	for _, id := range ids {
		path := "artifact"
		if id == 1 {
			path = strings.Repeat("x", 128<<10)
		}
		reply.Events = append(reply.Events, &pb.Event{
			ExecutionId: proto.Int64(id),
			Path:        namedEventPath(path),
		})
	}
	return reply, nil
}

func (server *largePageFixture) GetExecutions(_ context.Context, request *pb.GetExecutionsRequest) (*pb.GetExecutionsResponse, error) {
	options := request.GetOptions()
	size := options.GetMaxResultSize()
	server.calls = append(server.calls, size)
	token := options.GetNextPageToken()
	start, end := 1, 1
	if token != "" {
		last, err := strconv.Atoi(token)
		if err != nil || last < 1 || last >= recoveryFixtureExecutions {
			return nil, status.Errorf(codes.InvalidArgument, "unexpected page token %q", token)
		}
		start = last + 1
		end = min(last+int(size), recoveryFixtureExecutions)
	}
	reply := &pb.GetExecutionsResponse{}
	for id := start; id <= end; id++ {
		execution := &pb.Execution{Id: proto.Int64(int64(id)), Type: proto.String("system.ContainerExecution")}
		if id == 2 {
			execution.CustomProperties = map[string]*pb.Value{"payload": stringValue(strings.Repeat("x", 128<<10))}
		}
		reply.Executions = append(reply.Executions, execution)
	}
	if end < recoveryFixtureExecutions {
		reply.NextPageToken = proto.String(strconv.Itoa(end))
	}
	return reply, nil
}

func TestReaderRecoversBatchSizeAfterOversizedMLMDReply(t *testing.T) {
	listener := bufconn.Listen(1 << 20)
	t.Cleanup(func() { _ = listener.Close() })
	server := grpc.NewServer()
	fixture := &largePageFixture{}
	pb.RegisterMetadataStoreServiceServer(server, fixture)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///mlmd", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<10)),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	snapshot, err := mlmd.ReadSnapshot(context.Background(), pb.NewMetadataStoreServiceClient(conn))
	require.NoError(t, err)
	require.Len(t, snapshot.Executions, recoveryFixtureExecutions)
	for i, execution := range snapshot.Executions {
		require.Equal(t, int64(i+1), execution.GetId())
	}
	require.Len(t, snapshot.Events, len(snapshot.Executions))
	for i, event := range snapshot.Events {
		require.Equal(t, snapshot.Executions[i].GetId(), event.GetExecutionId())
	}
	t.Logf("source RPCs: %d execution pages, %d event batches", len(fixture.calls), len(fixture.eventCalls))
	require.GreaterOrEqual(t, len(fixture.calls), 10)
	require.GreaterOrEqual(t, len(fixture.eventCalls), 8)
	assert.Equal(t, []int32{100, 100, 50, 25, 12, 6, 3, 1, 1, 2}, fixture.calls[:10])
	assert.Equal(t, []int{50, 25, 12, 6, 3, 1, 1, 2}, fixture.eventCalls[:8])
	assert.Less(t, len(fixture.calls), 40, "execution page RPCs after the oversized reply")
	assert.Less(t, len(fixture.eventCalls), 40, "event RPCs after the oversized reply")
}

type exhaustedReadClient struct {
	pb.MetadataStoreServiceClient
	calls int
}

func (client *exhaustedReadClient) GetExecutions(context.Context, *pb.GetExecutionsRequest, ...grpc.CallOption) (*pb.GetExecutionsResponse, error) {
	client.calls++
	return nil, status.Error(codes.ResourceExhausted, "source quota exhausted")
}

func TestReaderDoesNotRetryUnrelatedResourceExhaustion(t *testing.T) {
	client := &exhaustedReadClient{}
	_, err := mlmd.ReadSnapshot(context.Background(), client)
	require.ErrorContains(t, err, "source quota exhausted")
	require.Equal(t, 1, client.calls)
}

func scratchMySQLDatabase(t *testing.T) (*sql.DB, *sql.DB, mysqlDriver.Config, string) {
	t.Helper()
	return scratchMigrationDatabase(t, "KFP_MLMD_MYSQL_TEST_DSN")
}

func scratchMigrationDatabase(t *testing.T, variable string) (*sql.DB, *sql.DB, mysqlDriver.Config, string) {
	t.Helper()
	dsn := os.Getenv(variable)
	if dsn == "" {
		t.Skipf("set %s to a disposable loopback database service", variable)
	}
	config, err := mysqlDriver.ParseDSN(dsn)
	require.NoError(t, err)
	if config.Net == "tcp" {
		host, _, err := net.SplitHostPort(config.Addr)
		require.NoError(t, err)
		ip := net.ParseIP(host)
		require.True(t, host == "localhost" || ip != nil && ip.IsLoopback())
	} else {
		require.Equal(t, "unix", config.Net)
		require.True(t, strings.HasPrefix(config.Addr, "/tmp/"))
	}
	admin, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	name := "kfp_mlmd_migrate_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec("CREATE DATABASE `" + name + "`")
	require.NoError(t, err)
	t.Cleanup(func() { _, err := admin.Exec("DROP DATABASE `" + name + "`"); require.NoError(t, err) })
	config.DBName = name
	config.MultiStatements = true
	db, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db, admin, *config, name
}

func releasedDatabase(t *testing.T) (*sql.DB, *sql.DB, mysqlDriver.Config, string) {
	db, admin, config, name := scratchMySQLDatabase(t)
	restorePinnedReleaseDatabase(t, db)
	return db, admin, config, name
}

func TestMySQLReleasedSchemaMigration(t *testing.T) {
	db, _, config, _ := releasedDatabase(t)
	fixture := readMigrationFixture(t)
	client := pinnedReleaseClient(t, fixture)
	options := fixtureMigrationOptions
	options.MultiUser = true
	report, err := mlmd.Migrate(context.Background(), client, db, options)
	require.NoError(t, err)
	require.Equal(t, fixture.Assertions.Counts.Target["tasks"], report.Tasks)
	require.Equal(t, fixture.Assertions.Counts.Target["artifacts"], report.Artifacts)
	require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"], report.Links)
	var backupCount int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_pre_migration'").Scan(&backupCount))
	require.Zero(t, backupCount)
	// Reconcile the migration-owned tables before checking native detection without MLMD.
	startup, err := gorm.Open(mysql.Open(config.FormatDSN()), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, startup.AutoMigrate(&model.Task{}, &model.Artifact{}, &model.ArtifactTask{}))
	repeated, err := mlmd.Migrate(context.Background(), nil, db, options)
	require.NoError(t, err)
	require.Equal(t, report.Tasks, repeated.Tasks)
	require.Equal(t, report.Artifacts, repeated.Artifacts)
	require.Equal(t, report.Links, repeated.Links)
}

func TestMySQLMigrationLoadsPayloadsOnlyForRetainedRuns(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	db.SetMaxOpenConns(1)
	const unusedRun, prunedRun = "unused-run", "pruned-run"
	const manifestBytes = 2 << 20
	for _, runID := range []string{unusedRun, prunedRun} {
		_, err := db.Exec(`INSERT INTO run_details (
			UUID, DisplayName, Name, Description, Namespace, ExperimentUUID,
			StorageState, ServiceAccount, PipelineId, PipelineName, CreatedAtInSec,
			FinishedAtInSec, Conditions, State, PipelineRuntimeManifest, WorkflowRuntimeManifest
		) VALUES (?, '', '', '', 'kubeflow', (SELECT UUID FROM experiments ORDER BY UUID LIMIT 1),
			'', '', '', '', 0, 1700000003, '', 'SUCCEEDED', '', REPEAT('x', ?))`, runID, manifestBytes)
		require.NoError(t, err)
	}
	source := sourceClient(t)
	const prunedExecution int64 = 9998
	source.executions.Executions = append(source.executions.Executions, &pb.Execution{
		Id: proto.Int64(prunedExecution), Type: proto.String("system.ContainerExecution"),
		CustomProperties: map[string]*pb.Value{
			"parent_dag_id": {Value: &pb.Value_IntValue{IntValue: 9999}},
		},
	})
	source.contexts[prunedExecution] = &pb.GetContextsByExecutionResponse{Contexts: []*pb.Context{
		{Type: proto.String("system.PipelineRun"), Name: proto.String(prunedRun)},
	}}

	var connectionID, finalConnectionID int64
	require.NoError(t, db.QueryRow("SELECT CONNECTION_ID()").Scan(&connectionID))
	var name string
	var before, after int64
	require.NoError(t, db.QueryRow("SHOW SESSION STATUS LIKE 'Bytes_sent'").Scan(&name, &before))
	report, err := mlmd.Migrate(context.Background(), source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.NoError(t, db.QueryRow("SHOW SESSION STATUS LIKE 'Bytes_sent'").Scan(&name, &after))
	require.NoError(t, db.QueryRow("SELECT CONNECTION_ID()").Scan(&finalConnectionID))
	require.Equal(t, connectionID, finalConnectionID, "measure the same migration session")
	require.Equal(t, releasedTaskCount, report.Tasks)
	require.Contains(t, report.Skipped, mlmd.Skip{Kind: "execution", ID: prunedExecution, Reason: "parent execution 9999 is absent from the same run"})
	t.Logf("MySQL sent %d bytes during migration", after-before)
	require.Less(t, after-before, int64(manifestBytes), "migration fetched a manifest from an unused or pruned run")
}

func TestArtifactTaskSQLDoesNotIndexMissingTimestamp(t *testing.T) {
	data, err := os.ReadFile("schema.sql")
	require.NoError(t, err)
	_, statement, found := strings.Cut(string(data), "CREATE TABLE `artifact_tasks`")
	require.True(t, found)
	statement, _, found = strings.Cut(statement, ";")
	require.True(t, found)
	require.NotContains(t, statement, "`CreatedAtInSec`",
		"artifact_tasks has no creation timestamp column to index")
}

func TestLegacyPostgreSQLIsRejectedWithoutChanges(t *testing.T) {
	// Opening a database/sql pool is lazy. The engine must reject the
	// PostgreSQL driver even when no server is reachable.
	db, err := sql.Open("pgx", "postgres://127.0.0.1:1/legacy")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = mlmd.Migrate(context.Background(), nil, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "legacy MLMD migration requires MySQL")
}

func assertFreshNativeMigrationSchema(t *testing.T, migrated *sql.DB) {
	t.Helper()
	nativeDB, _, _, _ := scratchMySQLDatabase(t)
	native, err := gorm.Open(mysql.New(mysql.Config{Conn: nativeDB}), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, native.AutoMigrate(model.AllModels()...))
	for _, table := range []string{"tasks", "artifacts", "artifact_tasks"} {
		t.Run("schema/"+table, func(t *testing.T) {
			var tableName, migratedDDL, nativeDDL string
			statement := "SHOW CREATE TABLE `" + table + "`"
			require.NoError(t, migrated.QueryRow(statement).Scan(&tableName, &migratedDDL))
			require.NoError(t, nativeDB.QueryRow(statement).Scan(&tableName, &nativeDDL))
			require.Equal(t, nativeDDL, migratedDDL)
		})
	}
}

type nativeFixture struct {
	Tasks     []model.Task
	Artifacts []model.Artifact
	Links     []model.ArtifactTask
}

func readNativeRows(t *testing.T, db *sql.DB) nativeFixture {
	t.Helper()
	store, err := gorm.Open(mysql.New(mysql.Config{Conn: db}), &gorm.Config{})
	require.NoError(t, err)
	var rows nativeFixture
	require.NoError(t, store.Table("tasks").Order("UUID").Find(&rows.Tasks).Error)
	require.NoError(t, store.Table("artifacts").Order("UUID").Find(&rows.Artifacts).Error)
	require.NoError(t, store.Table("artifact_tasks").Order("UUID").Find(&rows.Links).Error)
	return rows
}

func createStagedTasks(t *testing.T, db *sql.DB) {
	t.Helper()
	data, err := os.ReadFile("schema.sql")
	require.NoError(t, err)
	copyDDL := strings.SplitN(string(data), ";", 2)[0]
	copyDDL = strings.ReplaceAll(copyDDL, "`tasks`", "`tasks_migration_tmp`")
	_, err = db.Exec(copyDDL)
	require.NoError(t, err)
}

const taskCopyInterrupted = "task copy interrupted"

func interruptTaskCopy(t *testing.T, db *sql.DB) func() {
	t.Helper()
	createStagedTasks(t, db)
	_, err := db.Exec(`CREATE TRIGGER interrupt_copy BEFORE INSERT ON tasks_migration_tmp FOR EACH ROW
		SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = '` + taskCopyInterrupted + `'`)
	require.NoError(t, err)
	return func() {
		t.Helper()
		_, err := db.Exec("DROP TRIGGER interrupt_copy")
		require.NoError(t, err)
	}
}

func TestMySQLResumeAfterInterruptedTaskCopy(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	client := sourceClient(t)
	createStagedTasks(t, db)
	id := mlmd.ExecutionUUID(1)
	var runID string
	require.NoError(t, db.QueryRow("SELECT RunUUID FROM tasks WHERE MLMDExecutionID=?", releasedProducerID).Scan(&runID))
	_, err := db.Exec("INSERT INTO tasks_migration_tmp (UUID,Namespace,RunUUID,pods,CreatedAtInSec,Fingerprint,State,Type,TypeAttrs,DisplayName) VALUES (?,?,?,?,?,?,?,?,?,?)",
		id, "kubeflow", runID, "[]", 1700000000, "", 2, 1, "{}", "conflicting-target")
	require.NoError(t, err)

	_, err = mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "conflicting migrated fields")
	require.ErrorContains(t, err, "MLMD execution 1")
	require.ErrorContains(t, err, id)
	require.ErrorContains(t, err, "DisplayName")
	var legacyID string
	require.NoError(t, db.QueryRow("SELECT MLMDExecutionID FROM tasks WHERE MLMDExecutionID <> '' LIMIT 1").Scan(&legacyID))
	_, err = db.Exec("DELETE FROM tasks_migration_tmp WHERE UUID=?", id)
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_migration_tmp'").Scan(&count))
	require.Equal(t, 1, count)
	report, err := mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, releasedTaskCount, report.Tasks)
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks").Scan(&count))
	require.Equal(t, releasedTaskCount, count)
}

func TestMySQLResumeTaskCopyRepairsInteriorGap(t *testing.T) {
	clean, _, _, cleanName := releasedDatabase(t)
	client := sourceClient(t)
	report, err := mlmd.Migrate(context.Background(), client, clean, fixtureMigrationOptions)
	require.NoError(t, err)

	resumed, _, _, _ := releasedDatabase(t)
	createStagedTasks(t, resumed)
	// The first producer lies before the binary search probes near the beginning of the ordered stream.
	// Parent links and native fingerprints are applied after the task copy.
	missingID := mlmd.ExecutionUUID(releasedProducerID)
	result, err := resumed.Exec(`INSERT INTO tasks_migration_tmp
		(UUID, Namespace, RunUUID, pods, CreatedAtInSec, StartedInSec, FinishedInSec,
		 Fingerprint, CachedTaskUUID, Name, DisplayName, State, StateHistory, InputParameters,
		 OutputParameters, Type, TypeAttrs, StatusMetadata)
		SELECT UUID, Namespace, RunUUID, pods, CreatedAtInSec, StartedInSec, FinishedInSec,
		 '', CachedTaskUUID, Name, DisplayName, State, StateHistory, InputParameters,
		 OutputParameters, Type, TypeAttrs, StatusMetadata
		FROM `+"`"+cleanName+"`"+`.tasks WHERE UUID<>?`, missingID)
	require.NoError(t, err)
	staged, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, report.Tasks-1, staged)

	_, err = mlmd.Migrate(context.Background(), client, resumed, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, readNativeRows(t, clean), readNativeRows(t, resumed))
}

func TestMySQLBatchesMigrationInserts(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	db.SetMaxOpenConns(1)
	inserts := func() int {
		var name string
		var count int
		require.NoError(t, db.QueryRow("SHOW SESSION STATUS LIKE 'Com_insert'").Scan(&name, &count))
		return count
	}
	before := inserts()
	_, err := mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
	require.NoError(t, err)
	// One state row plus one INSERT per target table for this fixture.
	require.Equal(t, 4, inserts()-before)
}

func TestBuiltCLIOnReleasedMySQL(t *testing.T) {
	t.Setenv("MULTIUSER", "")
	db, _, config, _ := releasedDatabase(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	pb.RegisterMetadataStoreServiceServer(server, fixtureServer{fixtureClient: sourceWithUnsupportedExecution(t)})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	binary := filepath.Join(t.TempDir(), "mlmd-migrate")
	build := exec.Command("go", "build", "-o", binary, "./cmd/mlmd-migrate")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))
	assertNoMigrationObjects := func() {
		t.Helper()
		var migrationObjects int
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES
			WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME IN
			('mlmd_migration_state','tasks_migration_tmp','tasks_pre_migration','artifacts','artifact_tasks')`).Scan(&migrationObjects))
		require.Zero(t, migrationObjects)
	}
	var tableName, legacyDDL, afterDDL string
	require.NoError(t, db.QueryRow("SHOW CREATE TABLE tasks").Scan(&tableName, &legacyDDL))
	var legacyChecksum, afterChecksum uint64
	require.NoError(t, db.QueryRow("CHECKSUM TABLE tasks EXTENDED").Scan(&tableName, &legacyChecksum))
	missingMode := exec.Command(binary, "--mlmd-address="+listener.Addr().String(), "--mysql-dsn="+config.FormatDSN(),
		"--available-disk-bytes=1073741824", "--mlmd-database-bytes=1048576")
	output, err = missingMode.CombinedOutput()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "--multi-user=true or --multi-user=false")
	require.NoError(t, db.QueryRow("SHOW CREATE TABLE tasks").Scan(&tableName, &afterDDL))
	require.Equal(t, legacyDDL, afterDDL)
	require.NoError(t, db.QueryRow("CHECKSUM TABLE tasks EXTENDED").Scan(&tableName, &afterChecksum))
	require.Equal(t, legacyChecksum, afterChecksum)
	assertNoMigrationObjects()
	missingCapacity := exec.Command(binary, "--mlmd-address="+listener.Addr().String(), "--mysql-dsn="+config.FormatDSN(),
		"--multi-user=true")
	output, err = missingCapacity.CombinedOutput()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "supply positive values for both --available-disk-bytes and --mlmd-database-bytes")
	require.Contains(t, string(output), "--skip-capacity-check")
	assertNoMigrationObjects()
	require.NoError(t, db.QueryRow("CHECKSUM TABLE tasks EXTENDED").Scan(&tableName, &afterChecksum))
	require.Equal(t, legacyChecksum, afterChecksum)

	insufficient := exec.Command(binary, "--mlmd-address="+listener.Addr().String(), "--mysql-dsn="+config.FormatDSN(),
		"--available-disk-bytes=1", "--mlmd-database-bytes=1024", "--multi-user=true")
	output, err = insufficient.CombinedOutput()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "insufficient MySQL disk capacity")
	assertNoMigrationObjects()
	capacity := exec.Command(binary, "--check-capacity", "--mysql-dsn="+config.FormatDSN(),
		"--available-disk-bytes=1073741824", "--mlmd-database-bytes=1048576")
	output, err = capacity.CombinedOutput()
	require.NoError(t, err, string(output))
	var measured mlmd.CapacityReport
	require.NoError(t, json.Unmarshal(output, &measured))
	require.Equal(t, 2*fixtureMigrationOptions.DiskBudget.MLMDDatabaseBytes+measured.LegacyTasksBytes, measured.RequiredBytes)
	assertNoMigrationObjects()

	capacityFlags := []string{"--available-disk-bytes=1073741824", "--mlmd-database-bytes=1048576"}
	runMigration := func(database mysqlDriver.Config, multiUser bool, capacityFlags ...string) ([]byte, string, error) {
		args := []string{"--mlmd-address=" + listener.Addr().String(), "--mysql-dsn=" + database.FormatDSN(),
			"--multi-user=" + strconv.FormatBool(multiUser)}
		command := exec.Command(binary, append(args, capacityFlags...)...)
		var diagnostics bytes.Buffer
		command.Stderr = &diagnostics
		stdout, err := command.Output()
		return stdout, diagnostics.String(), err
	}
	output, diagnostics, err := runMigration(config, true, capacityFlags...)
	require.NoError(t, err, diagnostics)
	var report struct {
		Status string
		mlmd.Report
		CacheKeysWritten   *int `json:"cache_keys_written"`
		CacheKeysPreserved *int `json:"cache_keys_preserved"`
	}
	require.NoError(t, json.Unmarshal(output, &report))
	require.Equal(t, "complete", report.Status)
	require.Equal(t, releasedTaskCount, report.Tasks)
	require.NotNil(t, report.DiskCapacity)
	require.False(t, report.DiskCapacitySkipped)
	require.NotNil(t, report.CacheKeysWritten, "CLI report must include cache_keys_written")
	require.NotNil(t, report.DiskCapacity)
	require.False(t, report.DiskCapacitySkipped)
	require.NotNil(t, report.CacheKeysPreserved, "CLI report must include cache_keys_preserved")
	require.Equal(t, 1, report.SkippedByKind["execution"])
	require.Contains(t, report.Skipped, mlmd.Skip{
		Kind: "execution", ID: unsupportedExecutionID, Reason: `execution 2000 has unsupported type "unsupported.Execution"`,
	})
	for _, phase := range []string{"preflight", "read_source", "plan", "copy_tasks", "copy_lineage", "fix_task_parents", "backfill_cache", "validate", "finalize"} {
		require.Contains(t, diagnostics, "MLMD migration phase="+phase+" attempt=1 outcome=success elapsed=")
	}
	for _, skip := range report.Skipped {
		require.Contains(t, diagnostics, fmt.Sprintf("WARNING: skipped MLMD record kind=%s source_id=%d source=%q reason=%q",
			skip.Kind, skip.ID, skip.Source, skip.Reason))
	}
	require.Equal(t, len(report.Skipped), strings.Count(diagnostics, "WARNING: skipped MLMD record"))
	require.Contains(t, diagnostics, fmt.Sprintf("MLMD migration complete copied_tasks=%d copied_artifacts=%d copied_links=%d skipped_records=%d",
		report.Tasks, report.Artifacts, report.Links, len(report.Skipped)))
	var count int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks").Scan(&count))
	require.Equal(t, releasedTaskCount, count)
	assertArtifactNamespace := func(db *sql.DB, expectedNamespace string) {
		t.Helper()
		id := mlmd.ArtifactUUID(releasedExecutorLogsID)
		var namespace, uri string
		require.NoError(t, db.QueryRow("SELECT Namespace, URI FROM artifacts WHERE UUID=?", id).Scan(&namespace, &uri))
		require.Equal(t, expectedNamespace, namespace)
		store := storage.NewArtifactStore(db, nil, nil, dialect.NewDBDialect("mysql"))
		matches, err := store.GetArtifactsByURI(expectedNamespace, uri)
		require.NoError(t, err)
		require.Len(t, matches, 1)
		require.Equal(t, id, matches[0].UUID)
	}
	assertArtifactNamespace(db, "kubeflow")
	// Compare the CLI output before any startup reconciliation can alter it.
	assertFreshNativeMigrationSchema(t, db)

	resumed, _, resumeConfig, _ := releasedDatabase(t)
	resumeTaskCopy := interruptTaskCopy(t, resumed)
	_, diagnostics, err = runMigration(resumeConfig, true, capacityFlags...)
	require.Error(t, err)
	require.Contains(t, diagnostics, taskCopyInterrupted)
	require.Contains(t, diagnostics, "MLMD migration phase=copy_tasks attempt=1 outcome=failure elapsed=")
	require.NotContains(t, diagnostics, "MLMD migration phase=copy_lineage")
	require.NotContains(t, diagnostics, "MLMD migration complete")
	require.NoError(t, resumed.QueryRow("SELECT COUNT(*) FROM tasks_migration_tmp").Scan(&count))
	require.Zero(t, count, "the first task batch should roll back")
	var cutoff int64
	require.NoError(t, resumed.QueryRow("SELECT CacheCutoffInSec FROM mlmd_migration_state WHERE ID=1").Scan(&cutoff))
	resumeTaskCopy()
	output, diagnostics, err = runMigration(resumeConfig, true, capacityFlags...)
	require.NoError(t, err, diagnostics)
	require.NoError(t, json.Unmarshal(output, &report))
	require.Equal(t, "complete", report.Status)
	require.Equal(t, releasedTaskCount, report.Tasks)
	require.Contains(t, diagnostics, "MLMD migration complete")
	var resumedCutoff int64
	require.NoError(t, resumed.QueryRow("SELECT CacheCutoffInSec FROM mlmd_migration_state WHERE ID=1").Scan(&resumedCutoff))
	require.Equal(t, cutoff, resumedCutoff)
	require.Equal(t, readNativeRows(t, db), readNativeRows(t, resumed))

	completed := exec.Command(binary, "--mysql-dsn="+config.FormatDSN())
	output, err = completed.Output()
	require.NoError(t, err, string(output))
	require.NoError(t, json.Unmarshal(output, &report))
	require.Equal(t, "complete", report.Status)
	require.Equal(t, releasedTaskCount, report.Tasks)

	singleUser, _, singleUserConfig, _ := releasedDatabase(t)
	_, diagnostics, err = runMigration(singleUserConfig, false, "--skip-capacity-check=false")
	require.Error(t, err, diagnostics)
	require.Contains(t, diagnostics, "supply positive values for both --available-disk-bytes and --mlmd-database-bytes")
	output, diagnostics, err = runMigration(singleUserConfig, false, "--skip-capacity-check")
	require.NoError(t, err, diagnostics)
	require.Contains(t, diagnostics, "WARNING: disk capacity check skipped; verify available space on the destination database volume")
	var skippedCapacityReport mlmd.Report
	require.NoError(t, json.Unmarshal(output, &skippedCapacityReport))
	require.True(t, skippedCapacityReport.DiskCapacitySkipped)
	require.Nil(t, skippedCapacityReport.DiskCapacity)
	require.Equal(t, releasedTaskCount, skippedCapacityReport.Tasks)
	assertArtifactNamespace(singleUser, "")
}

func TestMySQLMigrationRetriesTransientMLMDErrors(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	client := &flakyClient{fixtureClient: sourceClient(t), failures: 2}
	report, err := mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Zero(t, client.failures)
	require.Equal(t, releasedTaskCount, report.Tasks)
}

func TestMySQLMigrationFailsBeforeDDLWhenMLMDUnavailable(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	client := &flakyClient{fixtureClient: sourceClient(t), failures: 3}
	_, err := mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "exhausted connection retries")
	var legacyColumnCount, temporaryTableCount int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks' AND COLUMN_NAME='MLMDExecutionID'").Scan(&legacyColumnCount))
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME IN ('tasks_migration_tmp','mlmd_migration_state')").Scan(&temporaryTableCount))
	require.Equal(t, 1, legacyColumnCount)
	require.Zero(t, temporaryTableCount)
}

func TestMySQLMigrationRefusesActiveRunBeforeDDL(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	_, err := db.Exec("UPDATE run_details SET State='RUNNING', FinishedAtInSec=0")
	require.NoError(t, err)
	_, err = mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "drain runs before migration")
	var temporaryTables int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks_migration_tmp'").Scan(&temporaryTables))
	require.Zero(t, temporaryTables)
	_, err = db.Exec("UPDATE run_details SET State='SUCCEEDED', FinishedAtInSec=0")
	require.NoError(t, err)
	_, err = mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "no persisted finish time")
}

func TestMySQLMigrationAllowsMissingSavedSpec(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	_, err := db.Exec("UPDATE run_details SET PipelineSpecManifest=NULL")
	require.NoError(t, err)
	report, err := mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, releasedTaskCount, report.Tasks)
}

func TestMySQLMigrationBackfillsCacheWithoutImportedFromColumn(t *testing.T) {
	db, _, _, _ := scratchMySQLDatabase(t)
	fixture := readMigrationFixture(t)
	loadPinnedReleaseDatabase(t, db, fixture)
	_, err := db.Exec("ALTER TABLE run_details DROP COLUMN ImportedFrom")
	require.NoError(t, err)

	report, err := mlmd.Migrate(context.Background(), pinnedReleaseClient(t, fixture), db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, len(fixture.Expected.CacheBackfill), report.CacheKeysWritten)
	require.Positive(t, report.CacheKeysWritten)
}

func TestMySQLReportsRejectedLegacyTaskRow(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	const executionID = releasedProducerID
	var legacyID string
	require.NoError(t, db.QueryRow("SELECT UUID FROM tasks WHERE MLMDExecutionID=?", executionID).Scan(&legacyID))
	result, err := db.Exec("UPDATE tasks SET StateHistory='{}' WHERE UUID=?", legacyID)
	require.NoError(t, err)
	updated, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, updated)

	report, err := mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
	require.NoError(t, err)
	var retainedID string
	require.NoError(t, db.QueryRow("SELECT UUID FROM tasks WHERE UUID=?", mlmd.ExecutionUUID(executionID)).Scan(&retainedID))
	require.Equal(t, mlmd.ExecutionUUID(executionID), retainedID)
	require.Equal(t, 1, report.SkippedByKind["legacy_cache_row"])
	for _, skip := range report.Skipped {
		if skip.Kind == "legacy_cache_row" {
			require.EqualValues(t, executionID, skip.ID)
			require.Equal(t, legacyID, skip.Source)
			require.Contains(t, skip.Reason, "decode KFP state history")
			require.Equal(t, 1, report.SkippedByReason[skip.Kind][skip.Reason])
			return
		}
	}
	t.Fatal("missing legacy cache row skip")
}

func TestMySQLRestorePreMigrationDatabaseDump(t *testing.T) {
	db, _, config, _ := releasedDatabase(t)
	before := dumpMySQLDatabase(t, config)
	_, err := mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.False(t, bytes.Equal(before, dumpMySQLDatabase(t, config)), "migration must change the schema and data")

	restored, _, restoreConfig, _ := scratchMySQLDatabase(t)
	_, err = restored.Exec(string(before))
	require.NoError(t, err)
	require.True(t, bytes.Equal(before, dumpMySQLDatabase(t, restoreConfig)), "restored schema and data must match the pre-migration dump")
	var state, executionID string
	require.NoError(t, restored.QueryRow("SELECT State, MLMDExecutionID FROM tasks WHERE MLMDExecutionID=?", releasedProducerID).Scan(&state, &executionID))
	require.Equal(t, "RUNTIME_STATE_UNSPECIFIED", state)
	require.Equal(t, strconv.Itoa(releasedProducerID), executionID)
	var nativeColumn int
	require.NoError(t, restored.QueryRow("SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='tasks' AND COLUMN_NAME='TypeAttrs'").Scan(&nativeColumn))
	require.Zero(t, nativeColumn)
}

func dumpMySQLDatabase(t *testing.T, config mysqlDriver.Config) []byte {
	t.Helper()
	args := []string{"--no-defaults", "--single-transaction", "--no-tablespaces", "--column-statistics=0",
		"--set-gtid-purged=OFF", "--skip-comments", "--order-by-primary", "--user=" + config.User}
	if config.Net == "unix" {
		args = append(args, "--protocol=socket", "--socket="+config.Addr)
	} else {
		host, port, err := net.SplitHostPort(config.Addr)
		require.NoError(t, err)
		args = append(args, "--protocol=tcp", "--host="+host, "--port="+port)
	}
	command := exec.Command("mysqldump", append(args, config.DBName)...)
	command.Env = append(os.Environ(), "MYSQL_PWD="+config.Passwd)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	dump, err := command.Output()
	require.NoError(t, err, "mysqldump: %s", stderr.String())
	return dump
}

func TestMySQLUnqualifiedSchemaFailsBeforeDDL(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	_, err := db.Exec("ALTER TABLE tasks DROP COLUMN PodName")
	require.NoError(t, err)
	_, err = mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "refusing unqualified schema")
	assertLegacyTasksUnchanged(t, db, releasedLegacyTaskCount)
}

func releasedDatabaseWithMigrationBackup(t *testing.T) (*sql.DB, fixtureClient) {
	t.Helper()
	db, _, _, _ := releasedDatabase(t)
	_, err := db.Exec("CREATE TABLE released_tasks LIKE tasks")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO released_tasks SELECT * FROM tasks")
	require.NoError(t, err)
	client := sourceClient(t)
	_, err = mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.NoError(t, err)
	_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
	require.NoError(t, err)
	return db, client
}

func TestMySQLRejectsChangedMigrationIndex(t *testing.T) {
	db, client := releasedDatabaseWithMigrationBackup(t)
	_, err := db.Exec("ALTER TABLE artifact_tasks DROP INDEX UniqueLink")
	require.NoError(t, err)

	_, err = mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "index UniqueLink")
	var legacyRows int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks_pre_migration").Scan(&legacyRows))
	require.Positive(t, legacyRows)

	_, err = db.Exec("ALTER TABLE artifact_tasks ADD UNIQUE KEY UniqueLink (ArtifactID, TaskID, Type, Iteration, ArtifactKey)")
	require.NoError(t, err)
	_, err = db.Exec("ALTER TABLE artifact_tasks DROP FOREIGN KEY fk_artifact_tasks_task_run")
	require.NoError(t, err)

	_, err = mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "foreign key fk_artifact_tasks_task_run")
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks_pre_migration").Scan(&legacyRows))
	require.Positive(t, legacyRows)
}

func TestMySQLRejectsNarrowedMigrationColumn(t *testing.T) {
	db, client := releasedDatabaseWithMigrationBackup(t)
	_, err := db.Exec("ALTER TABLE artifacts MODIFY COLUMN Name varchar(127)")
	require.NoError(t, err)

	_, err = mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "artifacts column Name")
	var legacyRows int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks_pre_migration").Scan(&legacyRows))
	require.Positive(t, legacyRows)
}

func TestMySQLCutoverRespectsSessionLockTimeout(t *testing.T) {
	db, _, config, _ := releasedDatabase(t)
	db.SetMaxOpenConns(1)
	_, err := db.Exec("SET SESSION lock_wait_timeout=1")
	require.NoError(t, err)
	blocker, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	defer blocker.Close()
	tx, err := blocker.Begin()
	require.NoError(t, err)
	defer tx.Rollback()
	var taskID string
	require.NoError(t, tx.QueryRow("SELECT UUID FROM tasks LIMIT 1").Scan(&taskID))

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	client := sourceClient(t)
	_, err = mlmd.Migrate(ctx, client, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "MySQL lock wait expired during MLMD migration")
	var timeout int
	require.NoError(t, db.QueryRow("SELECT @@SESSION.lock_wait_timeout").Scan(&timeout))
	require.Equal(t, 1, timeout)
	var legacyID string
	require.NoError(t, db.QueryRow("SELECT MLMDExecutionID FROM tasks WHERE UUID=?", taskID).Scan(&legacyID))

	require.NoError(t, tx.Rollback())
	report, err := mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, releasedTaskCount, report.Tasks)
}
