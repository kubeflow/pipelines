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
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmdfixture"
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
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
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

func (server fixtureServer) GetExecutionTypes(context.Context, *pb.GetExecutionTypesRequest) (*pb.GetExecutionTypesResponse, error) {
	return &pb.GetExecutionTypesResponse{}, nil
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
	source.contexts[unsupportedExecutionID] = source.contexts[releasedProducerID]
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

func TestPagedClientRejectsUnexpectedToken(t *testing.T) {
	client := pagedClient{fixtureClient: sourceClient(t)}
	_, err := client.GetExecutions(t.Context(), &pb.GetExecutionsRequest{
		Options: &pb.ListOperationOptions{NextPageToken: proto.String("wrong")},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

var fixtureMigrationOptions = mlmd.MigrationOptions{DiskBudget: mlmd.DiskBudget{AvailableBytes: 1 << 30, MLMDDatabaseBytes: 1 << 20}}

type largePageFixture struct {
	fixtureServer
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
	type pageCall struct {
		token string
		size  int32
		code  codes.Code
	}
	var pages []pageCall
	conn, err := grpc.NewClient("passthrough:///mlmd", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<10)),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, options ...grpc.CallOption) error {
			err := invoke(ctx, method, req, reply, conn, options...)
			if request, ok := req.(*pb.GetExecutionsRequest); ok {
				pages = append(pages, pageCall{
					token: request.GetOptions().GetNextPageToken(),
					size:  request.GetOptions().GetMaxResultSize(),
					code:  status.Code(err),
				})
			}
			return err
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	snapshot, err := mlmd.ReadSnapshot(t.Context(), pb.NewMetadataStoreServiceClient(conn))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(pages), 10)
	require.Empty(t, pages[0].token)
	require.Equal(t, codes.OK, pages[0].code)
	require.Equal(t, "1", pages[1].token)
	for _, page := range pages[1:8] {
		require.Equal(t, pages[1].token, page.token)
		require.Equal(t, codes.ResourceExhausted, page.code)
	}
	require.Equal(t, pages[1].token, pages[8].token)
	require.EqualValues(t, 1, pages[8].size)
	require.Equal(t, codes.OK, pages[8].code)
	require.Len(t, snapshot.Executions, recoveryFixtureExecutions)
	for i, execution := range snapshot.Executions {
		require.Equal(t, int64(i+1), execution.GetId())
	}
	require.Len(t, snapshot.Events, len(snapshot.Executions))
	for i, event := range snapshot.Events {
		require.Equal(t, snapshot.Executions[i].GetId(), event.GetExecutionId())
	}
	t.Logf("source RPCs: %d execution pages, %d event batches", len(pages), len(fixture.eventCalls))
	require.GreaterOrEqual(t, len(fixture.eventCalls), 8)
	pageSizes := make([]int32, 10)
	for index, page := range pages[:10] {
		pageSizes[index] = page.size
	}
	assert.Equal(t, []int32{100, 100, 50, 25, 12, 6, 3, 1, 1, 2}, pageSizes)
	assert.Equal(t, []int{50, 25, 12, 6, 3, 1, 1, 2}, fixture.eventCalls[:8])
	assert.Less(t, len(pages), 40, "execution page RPCs after the oversized reply")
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
	required, err := mlmd.NeedsMigration(t.Context(), db)
	require.NoError(t, err)
	require.True(t, required)
	fixture := readMigrationFixture(t)
	client := pinnedReleaseClient(t, fixture)
	options := fixtureMigrationOptions
	options.MultiUser = true
	report, err := mlmd.Migrate(context.Background(), client, db, options)
	require.NoError(t, err)
	require.Equal(t, fixture.Assertions.Counts.Target["tasks"], report.Tasks)
	require.Equal(t, fixture.Assertions.Counts.Target["artifacts"], report.Artifacts)
	require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"], report.Links)
	required, err = mlmd.NeedsMigration(context.Background(), db)
	require.NoError(t, err)
	require.False(t, required)
	_, err = db.Exec("RENAME TABLE artifact_tasks TO missing_artifact_tasks")
	require.NoError(t, err)
	_, err = mlmd.NeedsMigration(context.Background(), db)
	require.ErrorContains(t, err, "validation marker conflicts")
	_, err = mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "validation marker conflicts")
	_, err = db.Exec("RENAME TABLE missing_artifact_tasks TO artifact_tasks")
	require.NoError(t, err)
	_, err = db.Exec("DELETE FROM mlmd_migration_complete WHERE ID=1")
	require.NoError(t, err)
	_, err = mlmd.NeedsMigration(context.Background(), db)
	require.ErrorContains(t, err, "without a validation record or legacy task backup")
	_, err = mlmd.Migrate(context.Background(), client, db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "without a validation record or legacy task backup")
	_, err = db.Exec("INSERT INTO mlmd_migration_complete (ID) VALUES (1)")
	require.NoError(t, err)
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

func TestMySQLMigrationSkipsWorkflowManifestsForIneligibleRuns(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	db.SetMaxOpenConns(1)
	const unusedRun, prunedRun = "unused-run", "pruned-run"
	fixture := readMigrationFixture(t)
	retainedRun := releasedRunID(t, fixture, "intentional-failure")
	const manifestBytes = 2 << 20
	_, err := db.Exec("UPDATE run_details SET WorkflowRuntimeManifest=REPEAT('x', ?) WHERE UUID=?", manifestBytes, retainedRun)
	require.NoError(t, err)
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
	var retainedTasks, retainedManifestBytes int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks WHERE RunUUID=?", retainedRun).Scan(&retainedTasks))
	require.Positive(t, retainedTasks)
	require.NoError(t, db.QueryRow("SELECT OCTET_LENGTH(WorkflowRuntimeManifest) FROM run_details WHERE UUID=?", retainedRun).Scan(&retainedManifestBytes))
	require.Equal(t, manifestBytes, retainedManifestBytes)
	require.Contains(t, report.Skipped, mlmd.Skip{Kind: "execution", ID: prunedExecution, Reason: "parent execution 9999 is absent from the same run"})
	t.Logf("MySQL sent %d bytes during migration", after-before)
	require.Less(t, after-before, int64(manifestBytes), "migration fetched a manifest from a cache-ineligible run")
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
	t.Run("native no-op", func(t *testing.T) {
		report, err := mlmd.MigrateFenced(context.Background(), nil, nativeDB, mlmd.MigrationOptions{}, mlmd.DrainGate{})
		require.NoError(t, err)
		require.Zero(t, report.Tasks)
		require.Zero(t, report.Artifacts)
		require.Zero(t, report.Links)
	})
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

func TestMySQLStartupClassificationWaitsForMigrationRename(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	createStagedTasks(t, db)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	state, err := mlmd.ClassifyStartup(ctx, db, "mysql")
	require.NoError(t, err)
	require.Equal(t, mlmd.MigrationRequired, state)
	owner, err := db.Conn(ctx)
	require.NoError(t, err)
	defer owner.Close()
	release, err := mlmd.AcquireMigrationLock(ctx, owner)
	require.NoError(t, err)
	defer func() {
		if release != nil {
			release()
		}
	}()
	type classification struct {
		state mlmd.StartupState
		err   error
	}
	classified := make(chan classification, 1)
	go func() {
		state, err := mlmd.ClassifyStartup(ctx, db, "mysql")
		classified <- classification{state, err}
	}()
	require.Eventually(t, func() bool {
		var waiting int
		err := owner.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.PROCESSLIST
			WHERE DB=DATABASE() AND ID<>CONNECTION_ID() AND STATE='User lock' AND INFO LIKE 'SELECT GET_LOCK(%'`).Scan(&waiting)
		return err == nil && waiting == 1
	}, 2*time.Second, 20*time.Millisecond, "classification must wait for the migration's advisory lock")
	_, err = owner.ExecContext(ctx, "RENAME TABLE tasks TO tasks_pre_migration, tasks_migration_tmp TO tasks")
	require.NoError(t, err)
	_, err = owner.ExecContext(ctx, `CREATE TABLE artifacts (id int); CREATE TABLE artifact_tasks (id int);
		CREATE TABLE mlmd_migration_complete (ID int PRIMARY KEY); INSERT INTO mlmd_migration_complete VALUES (1)`)
	require.NoError(t, err)
	release()
	release = nil
	select {
	case result := <-classified:
		require.NoError(t, result.err)
		require.Equal(t, mlmd.CleanupPending, result.state, "classification must see the completed catalog transition")
	case <-ctx.Done():
		t.Fatal("classification did not return after migration released the lock")
	}
	_, err = db.ExecContext(ctx, "ALTER TABLE tasks ADD COLUMN MLMDExecutionID varchar(191)")
	require.NoError(t, err)
	_, err = mlmd.ClassifyStartup(ctx, db, "mysql")
	require.ErrorContains(t, err, "cannot be classified safely", "an actual mixed catalog must still be refused")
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
	required, err := mlmd.NeedsMigration(context.Background(), db)
	require.NoError(t, err)
	require.True(t, required, "a partial task copy must resume before serving")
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
	// One state row, one INSERT per target table, and one completion record.
	require.Equal(t, 5, inserts()-before)
}

func TestBuiltCLIOnReleasedMySQL(t *testing.T) {
	db, _, config, _ := releasedDatabase(t)
	runID := releasedRunID(t, readMigrationFixture(t), "success-first")
	var releasedState string
	var releasedFinish int64
	require.NoError(t, db.QueryRow("SELECT State, FinishedAtInSec FROM run_details WHERE UUID=?", runID).Scan(&releasedState, &releasedFinish))
	installDrainFixtureFence(t, db)
	var oldPodPresent atomic.Bool
	oldPodPresent.Store(true)
	var unreportedWorkflow atomic.Bool
	var activeWorkflow atomic.Bool
	var workflowLists atomic.Int32
	var scheduleList atomic.Value
	kubeconfig := mlmdfixture.ServeKubernetes(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/kubeflow/deployments/ml-pipeline-scheduledworkflow":
			_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"ml-pipeline-scheduledworkflow","namespace":"kubeflow","uid":"ml-pipeline-scheduledworkflow","generation":1},"spec":{"replicas":0,"selector":{"matchLabels":{"app":"ml-pipeline-scheduledworkflow"}}},"status":{"observedGeneration":1}}`))
		case "/apis/apps/v1/namespaces/kubeflow/deployments/ml-pipeline":
			_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"ml-pipeline","namespace":"kubeflow","uid":"ml-pipeline","generation":1},"spec":{"replicas":0,"selector":{"matchLabels":{"app":"ml-pipeline"}}},"status":{"observedGeneration":1}}`))
		case "/api/v1/namespaces/kubeflow/pods":
			if r.URL.Query().Get("labelSelector") == "app=ml-pipeline-scheduledworkflow" {
				_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","items":[]}`))
				return
			}
			if oldPodPresent.Load() {
				_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","items":[{"metadata":{"name":"old-api"}}]}`))
			} else {
				_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","items":[]}`))
			}
		case "/apis/kubeflow.org/v1beta1/namespaces/kubeflow/scheduledworkflows":
			_, _ = w.Write([]byte(scheduleList.Load().(string)))
		case "/apis/argoproj.io/v1alpha1/workflows":
			workflowLists.Add(1)
			switch {
			case activeWorkflow.Load():
				_, _ = w.Write([]byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"WorkflowList","items":[{"metadata":{"namespace":"kubeflow","name":"active","labels":{"pipeline/runid":"` + runID + `","pipeline/persistedFinalState":"true"}},"status":{"phase":"Running"}}]}`))
			case unreportedWorkflow.Load():
				_, _ = w.Write([]byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"WorkflowList","items":[{"metadata":{"namespace":"kubeflow","name":"unfinished","labels":{"pipeline/runid":"` + runID + `"}},"status":{"phase":"Succeeded"}}]}`))
			default:
				_, _ = w.Write([]byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"WorkflowList","items":[{"metadata":{"namespace":"another-installation","name":"unrelated","labels":{"pipeline/runid":"` + runID + `"}},"status":{"phase":"Running"}}]}`))
			}
		default:
			http.NotFound(w, r)
		}
	})
	endpoint := mlmdfixture.ServeMLMD(t, fixtureServer{fixtureClient: sourceWithUnsupportedExecution(t)})
	binary := filepath.Join(t.TempDir(), "mlmd-migrate")
	build := exec.Command("go", "build", "-tags=mlmd_migration_test", "-o", binary, "./cmd/mlmd-migrate")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))
	sourceOnly := func(database mysqlDriver.Config, flags ...string) *exec.Cmd {
		args := []string{"validate", "--source-only", "--mysql-dsn=" + database.FormatDSN()}
		command := exec.Command(binary, append(args, flags...)...)
		command.Env = append(os.Environ(), "KFP_MLMD_ADDRESS=")
		return command
	}
	insufficientBudget := []string{"--available-disk-bytes=1", "--mlmd-database-bytes=1"}
	assertSourceOnlyFailure := func(t *testing.T, command *exec.Cmd, diagnostic string) {
		t.Helper()
		output, err := command.Output()
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "stdout: %s", output)
		require.Equal(t, 1, exitErr.ExitCode())
		require.Contains(t, string(exitErr.Stderr), diagnostic)
		require.Empty(t, output)
	}
	t.Run("source-only preflight", func(t *testing.T) {
		const legacyReport = `{"version":1,"status":"classified","schema":"migrationRequired"}`
		output, err := sourceOnly(config).Output()
		require.NoError(t, err)
		require.JSONEq(t, legacyReport, string(output))
		output, err = sourceOnly(config, "--available-disk-bytes=1073741824", "--mlmd-database-bytes=1").Output()
		require.NoError(t, err)
		require.JSONEq(t, legacyReport, string(output))
		assertSourceOnlyFailure(t, sourceOnly(config, insufficientBudget...), "insufficient MySQL disk capacity")
		output, err = sourceOnly(config, "--mlmd-address="+endpoint, "--available-disk-bytes=1073741824", "--mlmd-database-bytes=1").Output()
		require.NoError(t, err)
		require.JSONEq(t, `{"version":1,"status":"validated","schema":"migrationRequired"}`, string(output))
	})
	t.Run("source-only preflight on an empty database", func(t *testing.T) {
		_, _, empty, _ := scratchMySQLDatabase(t)
		output, err := sourceOnly(empty).Output()
		require.NoError(t, err)
		require.JSONEq(t, `{"version":1,"status":"classified","schema":"fresh"}`, string(output))
		assertSourceOnlyFailure(t, sourceOnly(empty, insufficientBudget...), "KFP tasks table is missing")
	})
	t.Run("schedule inventory", func(t *testing.T) {
		const jobID = "cfbc9eda-eca2-4782-95cc-a5836606b708"
		_, err := db.Exec(`INSERT INTO jobs (UUID, DisplayName, Name, Namespace, ServiceAccount,
			Description, MaxConcurrency, NoCatchup, CreatedAtInSec, Enabled, ExperimentUUID, PipelineId,
			PipelineName, Conditions) VALUES (?, 'scheduled', 'scheduled', 'kubeflow', '', '', 1, false, 0, false, '', '', '', '')`, jobID)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := db.Exec("DELETE FROM jobs WHERE UUID=?", jobID)
			require.NoError(t, err)
		})
		for _, scenario := range []struct {
			uid, want string
			enabled   bool
		}{
			{jobID, "matched", false},
			{jobID, "enabledMismatch", true},
			{"replacement", "identityMismatch", false},
		} {
			scheduleList.Store(fmt.Sprintf(`{"apiVersion":"kubeflow.org/v1beta1","kind":"ScheduledWorkflowList","items":[{"metadata":{"name":"scheduled","namespace":"kubeflow","uid":%q},"spec":{"enabled":%t}}]}`,
				scenario.uid, scenario.enabled))
			command := exec.Command(binary, "--schedule-inventory", "--mysql-dsn="+config.FormatDSN())
			command.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
			output, err := command.Output()
			require.NoError(t, err)
			var report mlmd.ScheduleInventory
			require.NoError(t, json.Unmarshal(output, &report))
			require.Equal(t, scenario.want, report.Status)
			if scenario.want == "matched" {
				require.Len(t, report.Digest, 64)
			}
		}
	})
	t.Run("candidate image preflight", func(t *testing.T) {
		fixture := newCutoverImageFixture()
		makeCandidate := func(index string) []byte {
			t.Helper()
			candidate := fencedDeployment("kubeflow", "candidate-api")
			candidate.APIVersion, candidate.Kind = "apps/v1", "Deployment"
			candidate.Annotations = map[string]string{cutoverImageAnnotation: cutoverImageEvidence(t, index, nil)}
			candidate.Spec.Template.Spec.Containers = []corev1.Container{{Name: apiImageContainerName, Image: fixture.image}}
			data, err := json.Marshal(candidate)
			require.NoError(t, err)
			data, err = yaml.JSONToYAML(data)
			require.NoError(t, err)
			return data
		}
		run := func(data []byte) ([]byte, error) {
			command := exec.Command(binary, "validate-candidate")
			command.Env = append(os.Environ(), "KFP_MLMD_MYSQL_DSN=", "KUBECONFIG="+filepath.Join(t.TempDir(), "missing-kubeconfig"))
			command.Stdin = bytes.NewReader(data)
			return command.CombinedOutput()
		}
		candidate := makeCandidate(fixture.index)
		output, err := run(candidate)
		require.NoError(t, err, string(output))
		output, err = run(makeCandidate(fixture.index + " "))
		require.Error(t, err, string(output))
		require.Contains(t, string(output), "image index digest")
		twoDeployments := bytes.Join([][]byte{candidate, candidate}, []byte("---\n"))
		output, err = run(twoDeployments)
		require.Error(t, err, string(output))
		require.Contains(t, string(output), "exactly one candidate API Deployment")
	})
	t.Run("empty database", func(t *testing.T) {
		empty, _, emptyConfig, _ := scratchMySQLDatabase(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, binary, "--mysql-dsn="+emptyConfig.FormatDSN(), "--mlmd-address=")
		command.Env = append(os.Environ(), "MULTIUSER=", "KUBERNETES_SERVICE_HOST=", "KUBERNETES_SERVICE_PORT=",
			"KUBECONFIG="+filepath.Join(t.TempDir(), "missing-kubeconfig"))
		output, err := command.CombinedOutput()
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, string(output))
		require.Equal(t, 1, exitErr.ExitCode(), string(output))
		require.Contains(t, string(output), "KFP tasks table is missing. Verify the destination database. For a fresh installation, start the KFP API server to initialize the schema")
		var tables int
		require.NoError(t, empty.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE()").Scan(&tables))
		require.Zero(t, tables)
	})
	oldPodPresent.Store(false)
	var migrationObjects int
	assertNoMigrationObjects := func() {
		t.Helper()
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE()
			AND TABLE_NAME IN ('mlmd_migration_state','mlmd_migration_complete','tasks_migration_tmp','tasks_pre_migration','artifacts','artifact_tasks')`).Scan(&migrationObjects))
		require.Zero(t, migrationObjects)
	}
	var tableName, legacyDDL, afterDDL string
	require.NoError(t, db.QueryRow("SHOW CREATE TABLE tasks").Scan(&tableName, &legacyDDL))
	var legacyChecksum, afterChecksum uint64
	require.NoError(t, db.QueryRow("CHECKSUM TABLE tasks EXTENDED").Scan(&tableName, &legacyChecksum))
	runWithoutMode := func() ([]byte, error) {
		command := exec.Command(binary, "--mlmd-address="+endpoint, "--mysql-dsn="+config.FormatDSN(),
			"--available-disk-bytes=1073741824", "--mlmd-database-bytes=1048576")
		command.Env = append(os.Environ(), "MULTIUSER=true", "KUBECONFIG="+kubeconfig)
		return command.CombinedOutput()
	}
	output, err = runWithoutMode()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "--multi-user=true or --multi-user=false")
	require.NoError(t, db.QueryRow("SHOW CREATE TABLE tasks").Scan(&tableName, &afterDDL))
	require.Equal(t, legacyDDL, afterDDL)
	require.NoError(t, db.QueryRow("CHECKSUM TABLE tasks EXTENDED").Scan(&tableName, &afterChecksum))
	require.Equal(t, legacyChecksum, afterChecksum)
	assertNoMigrationObjects()
	missingCapacity := exec.Command(binary, "--mlmd-address="+endpoint, "--mysql-dsn="+config.FormatDSN(),
		"--multi-user=true")
	missingCapacity.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
	output, err = missingCapacity.CombinedOutput()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "supply positive values for both --available-disk-bytes and --mlmd-database-bytes")
	require.Contains(t, string(output), "--skip-capacity-check")
	assertNoMigrationObjects()
	require.NoError(t, db.QueryRow("CHECKSUM TABLE tasks EXTENDED").Scan(&tableName, &afterChecksum))
	require.Equal(t, legacyChecksum, afterChecksum)

	insufficient := exec.Command(binary, "--mlmd-address="+endpoint, "--mysql-dsn="+config.FormatDSN(),
		"--available-disk-bytes=1", "--mlmd-database-bytes=1024", "--multi-user=true")
	insufficient.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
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

	cutoverCapacity := func(availableBytes string) ([]byte, error) {
		return exec.Command(binary, "check-cutover-capacity", "--mysql-dsn="+config.FormatDSN(),
			"--available-disk-bytes="+availableBytes, "--mlmd-database-bytes=1048576").CombinedOutput()
	}
	output, err = cutoverCapacity("1")
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "insufficient MySQL disk capacity")
	output, err = cutoverCapacity("1073741824")
	require.NoError(t, err, string(output))
	var cutoverReport mlmd.CapacityReport
	require.NoError(t, json.Unmarshal(output, &cutoverReport))
	require.Equal(t, measured, cutoverReport)
	assertNoMigrationObjects()

	capacityFlags := []string{"--available-disk-bytes=1073741824", "--mlmd-database-bytes=1048576"}
	runMigration := func(database mysqlDriver.Config, multiUser bool, capacityFlags ...string) ([]byte, string, error) {
		args := []string{"--mlmd-address=" + endpoint, "--mysql-dsn=" + database.FormatDSN(),
			"--multi-user=" + strconv.FormatBool(multiUser)}
		command := exec.Command(binary, append(args, capacityFlags...)...)
		var diagnostics bytes.Buffer
		command.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
		command.Stderr = &diagnostics
		stdout, err := command.Output()
		return stdout, diagnostics.String(), err
	}
	oldPodPresent.Store(true)
	validate := func(endpoint string) *exec.Cmd {
		command := exec.Command(binary, "validate", "--mlmd-address="+endpoint, "--mysql-dsn="+config.FormatDSN())
		command.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
		return command
	}
	output, err = validate(endpoint).CombinedOutput()
	require.NoError(t, err, string(output))
	require.Contains(t, string(output), `"status":"validated"`)
	drainCheck := func() *exec.Cmd {
		command := exec.Command(binary, "--drain-check", "--mysql-dsn="+config.FormatDSN())
		command.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
		return command
	}
	t.Run("validate rejects a running SQL row", func(t *testing.T) {
		// Keep the finish time so the run's state alone blocks preflight.
		_, err := db.Exec("UPDATE run_details SET State='Running' WHERE UUID=?", runID)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := db.Exec("UPDATE run_details SET State=? WHERE UUID=?", releasedState, runID)
			require.NoError(t, err)
		})

		stdout, err := validate(endpoint).Output()
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "stdout: %s", stdout)
		require.NotZero(t, exitErr.ExitCode())
		var preflight struct {
			Status   string   `json:"status"`
			Blockers []string `json:"blockers"`
		}
		require.NoError(t, json.Unmarshal(stdout, &preflight), "stdout: %s, stderr: %s", stdout, exitErr.Stderr)
		require.Equal(t, "blocked", preflight.Status)
		require.Len(t, preflight.Blockers, 1)
		require.Contains(t, preflight.Blockers[0], fmt.Sprintf("KFP run %s is not terminal (%q)", runID, "Running"))

		listsBefore := workflowLists.Load()
		stdout, err = drainCheck().Output()
		require.Equal(t, listsBefore, workflowLists.Load())
		require.ErrorAs(t, err, &exitErr)
		require.NotZero(t, exitErr.ExitCode())
		require.Contains(t, string(exitErr.Stderr), "is not terminal")
		require.JSONEq(t, `{"status":"blocked","version":1,"activeRuns":1}`, string(stdout))
	})
	t.Run("drain blocks on a pending Workflow report even with zero active runs", func(t *testing.T) {
		unreportedWorkflow.Store(true)
		t.Cleanup(func() { unreportedWorkflow.Store(false) })
		listsBefore := workflowLists.Load()
		stdout, err := drainCheck().Output()
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		require.NotZero(t, exitErr.ExitCode())
		require.Contains(t, string(exitErr.Stderr), "has no stored terminal report")
		require.JSONEq(t, `{"status":"blocked","version":1,"activeRuns":0}`, string(stdout))
		require.Equal(t, listsBefore+1, workflowLists.Load())
	})
	_, err = db.Exec("UPDATE run_details SET FinishedAtInSec=NULL WHERE UUID=?", runID)
	require.NoError(t, err)
	activeWorkflow.Store(true)
	output, err = validate(endpoint).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "no persisted finish time")
	require.Contains(t, string(output), "Workflow kubeflow/active is not terminal")
	activeWorkflow.Store(false)
	_, err = db.Exec("UPDATE run_details SET FinishedAtInSec=? WHERE UUID=?", releasedFinish, runID)
	require.NoError(t, err)
	output, err = validate("127.0.0.1:1").CombinedOutput()
	require.ErrorContains(t, err, "exit status 1")
	require.Contains(t, string(output), "read MLMD execution types")
	_, err = db.Exec("ALTER TABLE tasks RENAME COLUMN PodName TO UnknownPodName")
	require.NoError(t, err)
	output, err = validate(endpoint).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "unqualified schema")
	_, err = db.Exec("ALTER TABLE tasks RENAME COLUMN UnknownPodName TO PodName")
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE()
		AND TABLE_NAME IN ('mlmd_migration_state','mlmd_migration_complete','tasks_migration_tmp','tasks_pre_migration','artifacts','artifact_tasks')`).Scan(&migrationObjects))
	require.Zero(t, migrationObjects, "preflight must not write")
	listsBefore := workflowLists.Load()
	output, err = drainCheck().Output()
	require.NoError(t, err)
	require.JSONEq(t, `{"status":"drained","version":1,"activeRuns":0}`, string(output))
	require.Equal(t, listsBefore+1, workflowLists.Load())
	command := exec.Command(binary, "--mlmd-address="+endpoint, "--mysql-dsn="+config.FormatDSN())
	command.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
	output, err = command.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "no remaining pods")
	oldPodPresent.Store(false)
	check := exec.Command(binary, "--gate-only", "--mysql-dsn="+config.FormatDSN())
	check.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
	output, err = check.CombinedOutput()
	require.NoError(t, err, string(output))
	require.Contains(t, string(output), `"status":"fenced"`)
	_, err = db.Exec("UPDATE run_details SET State='RUNNING', FinishedAtInSec=0 WHERE UUID=?", runID)
	require.NoError(t, err)
	var diagnostics string
	_, diagnostics, err = runMigration(config, true, capacityFlags...)
	require.Error(t, err)
	require.Contains(t, diagnostics, "lacks a stored terminal report")
	_, err = db.Exec("UPDATE run_details SET State=?, FinishedAtInSec=? WHERE UUID=?", releasedState, releasedFinish, runID)
	require.NoError(t, err)
	unreportedWorkflow.Store(true)
	_, diagnostics, err = runMigration(config, true, capacityFlags...)
	require.Error(t, err)
	require.Contains(t, diagnostics, "no stored terminal report")
	unreportedWorkflow.Store(false)
	activeWorkflow.Store(true)
	_, diagnostics, err = runMigration(config, true, capacityFlags...)
	require.Error(t, err)
	require.Contains(t, diagnostics, "is not terminal")
	activeWorkflow.Store(false)
	_, err = db.Exec("CREATE TABLE released_tasks LIKE tasks; INSERT INTO released_tasks SELECT * FROM tasks")
	require.NoError(t, err)
	output, diagnostics, err = runMigration(config, true, capacityFlags...)
	require.NoError(t, err, string(output))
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
	beforeRecovery := readNativeRows(t, db)
	_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
	require.NoError(t, err)
	t.Run("source-only preflight can verify cleanup below the copy budget", func(t *testing.T) {
		output, err := sourceOnly(config, insufficientBudget...).CombinedOutput()
		require.NoError(t, err, "%s", output)
		require.JSONEq(t, `{"version":1,"status":"classified","schema":"cleanupPending"}`, string(output))

		output, err = cutoverCapacity("1")
		require.NoError(t, err, "%s", output)
		var capacity mlmd.CapacityReport
		require.NoError(t, json.Unmarshal(output, &capacity))
		require.True(t, capacity.CleanupOnly)
		require.Zero(t, capacity.RequiredBytes)
		state, err := mlmd.ClassifyStartup(context.Background(), db, "mysql")
		require.NoError(t, err)
		require.Equal(t, mlmd.CleanupPending, state)
		require.Equal(t, beforeRecovery, readNativeRows(t, db))
	})
	_, err = db.Exec("DELETE FROM artifact_tasks ORDER BY UUID LIMIT 1")
	require.NoError(t, err)
	cleanup := exec.Command(binary, "--mlmd-address=", "--mysql-dsn="+config.FormatDSN())
	cleanup.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
	output, err = cleanup.CombinedOutput()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "cleanup evidence mismatch for artifact_tasks")
	state, err := mlmd.ClassifyStartup(context.Background(), db, "mysql")
	require.NoError(t, err)
	require.Equal(t, mlmd.CleanupPending, state)
	t.Run("source-only preflight with cleanup pending", func(t *testing.T) {
		output, err := sourceOnly(config).Output()
		require.NoError(t, err)
		require.JSONEq(t, `{"version":1,"status":"classified","schema":"cleanupPending"}`, string(output))
		assertSourceOnlyFailure(t, sourceOnly(config, insufficientBudget...), "insufficient MySQL disk capacity")
		output, err = cutoverCapacity("1")
		require.Error(t, err, "%s", output)
		require.Contains(t, string(output), "cleanup evidence mismatch for artifact_tasks")
	})
	beforeRefusal := readNativeRows(t, db)
	output, err = runWithoutMode()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "--multi-user=true or --multi-user=false")
	require.Equal(t, beforeRefusal, readNativeRows(t, db))
	state, err = mlmd.ClassifyStartup(context.Background(), db, "mysql")
	require.NoError(t, err)
	require.Equal(t, mlmd.CleanupPending, state)
	_, diagnostics, err = runMigration(config, true, capacityFlags...)
	require.NoError(t, err, diagnostics)
	require.Equal(t, beforeRecovery, readNativeRows(t, db))
	state, err = mlmd.ClassifyStartup(context.Background(), db, "mysql")
	require.NoError(t, err)
	require.Equal(t, mlmd.Native, state)
	t.Run("source-only preflight on a native database", func(t *testing.T) {
		output, err := sourceOnly(config, insufficientBudget...).Output()
		require.NoError(t, err)
		require.JSONEq(t, `{"version":1,"status":"classified","schema":"native"}`, string(output))
	})

	resumed, _, resumeConfig, _ := releasedDatabase(t)
	installDrainFixtureFence(t, resumed)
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
	installDrainFixtureFence(t, singleUser)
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
	_, err = mlmd.Migrate(context.Background(), sourceClient(t), db, fixtureMigrationOptions)
	require.ErrorContains(t, err, "is not terminal")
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

func TestMySQLCutoverRefusesConflictingMetadataLock(t *testing.T) {
	for _, table := range []string{"tasks", "run_details"} {
		t.Run(table, func(t *testing.T) {
			verifyGuardedTaskSwap(t, table, 500*time.Millisecond)
		})
	}
}

func verifyGuardedTaskSwap(t *testing.T, lockedTable string, budget time.Duration) {
	t.Helper()
	db, _, config, _ := releasedDatabase(t)
	createStagedTasks(t, db)
	db.SetMaxOpenConns(1)
	foreground, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	defer foreground.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	var taskID, runID, experimentID string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT UUID, RunUUID FROM tasks ORDER BY UUID LIMIT 1").Scan(&taskID, &runID))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT ExperimentUUID FROM run_details WHERE UUID=?", runID).Scan(&experimentID))
	tx, err := foreground.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var lockedID string
	if lockedTable == "run_details" {
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT UUID FROM run_details WHERE UUID=?", runID).Scan(&lockedID))
	} else {
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT UUID FROM tasks WHERE UUID=?", taskID).Scan(&lockedID))
	}

	var stat string
	var renamesBefore, renamesAfter int
	require.NoError(t, db.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Com_rename_table'").Scan(&stat, &renamesBefore))

	source := sourceClient(t)
	var evidence bytes.Buffer
	func() {
		previous := log.Writer()
		log.SetOutput(io.MultiWriter(previous, &evidence))
		defer log.SetOutput(previous)
		_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
	}()
	require.ErrorContains(t, err, "conflicting MySQL metadata lock on "+lockedTable)
	var owner uint64
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT PS_CURRENT_THREAD_ID()").Scan(&owner))
	require.Contains(t, evidence.String(), fmt.Sprintf("metadata lock on %s (owner_thread_id=%d, type=SHARED_READ, status=GRANTED)", lockedTable, owner))
	require.NoError(t, db.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Com_rename_table'").Scan(&stat, &renamesAfter))
	require.Equal(t, renamesBefore, renamesAfter, "the guarded attempt must not submit the rename")
	var staged int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks_migration_tmp").Scan(&staged))
	require.Equal(t, releasedTaskCount, staged)
	var legacyID string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT MLMDExecutionID FROM tasks WHERE UUID=?", taskID).Scan(&legacyID))

	for table, result := range probeForegroundCutoverWrites(t, ctx, foreground, budget, experimentID, taskID, runID) {
		require.NoError(t, result.err, "%s write must complete while the blocker is still held", table)
		require.EqualValues(t, 1, result.rows, table)
		require.LessOrEqual(t, result.elapsed, budget, table)
	}

	require.NoError(t, tx.Rollback())
	report, err := mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
	require.NoError(t, err)
	require.Equal(t, releasedTaskCount, report.Tasks)
}

func TestMySQLCutoverForegroundWriteQualificationControl(t *testing.T) {
	// This short control deadline is below the rename timeout. It is not a
	// proposed production latency budget.
	results := probePendingRenameWrites(t, 250*time.Millisecond)
	require.NoError(t, results["experiments"].err)
	require.EqualValues(t, 1, results["experiments"].rows)
	require.ErrorIs(t, results["run_details"].err, context.DeadlineExceeded, "the availability check must catch the known blocking control")
}

func TestMySQLCutoverForegroundWriteQualification(t *testing.T) {
	const budgetEnv = "KFP_MLMD_MYSQL_FOREGROUND_WRITE_BUDGET"
	value := os.Getenv(budgetEnv)
	if value == "" {
		t.Skip("set " + budgetEnv + " to the agreed foreground write budget to run production qualification")
	}
	require.NotEmpty(t, os.Getenv("KFP_MLMD_MYSQL_TEST_DSN"), "qualification requires disposable MySQL")
	budget, err := time.ParseDuration(value)
	require.NoError(t, err, budgetEnv)
	require.Positive(t, budget, budgetEnv)
	t.Logf("foreground write budget: %s", budget)

	for _, table := range []string{"tasks", "run_details"} {
		t.Run(table, func(t *testing.T) {
			verifyGuardedTaskSwap(t, table, budget)
		})
	}
	t.Run("late_lock", func(t *testing.T) {
		verifyLateMetadataLock(t, budget)
	})
}

type foregroundWriteResult struct {
	table   string
	elapsed time.Duration
	rows    int64
	err     error
}

func probePendingRenameWrites(t *testing.T, budget time.Duration) map[string]foregroundWriteResult {
	t.Helper()
	db, _, config, _ := releasedDatabase(t)
	createStagedTasks(t, db)
	foreground, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, foreground.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var experimentID string
	require.NoError(t, foreground.QueryRowContext(ctx, "SELECT UUID FROM experiments ORDER BY UUID LIMIT 1").Scan(&experimentID))
	reader, err := foreground.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer reader.Rollback()
	var taskID, runID string
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT UUID, RunUUID FROM tasks ORDER BY UUID LIMIT 1").Scan(&taskID, &runID))
	// Exercise the unguarded DDL as the blocking control and timeout backstop.
	connection, err := db.Conn(ctx)
	require.NoError(t, err)
	defer connection.Close()
	_, err = connection.ExecContext(ctx, "SET SESSION lock_wait_timeout=3")
	require.NoError(t, err)
	restore, err := mlmd.BoundMetadataLockWait(ctx, connection)
	require.NoError(t, err)
	migration := make(chan error, 1)
	go func() {
		_, err := connection.ExecContext(ctx, "RENAME TABLE tasks TO tasks_pre_migration, tasks_migration_tmp TO tasks")
		migration <- err
	}()

	waitingForRename := func() bool {
		var waiting int
		err := foreground.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.PROCESSLIST
			WHERE DB=? AND STATE='Waiting for table metadata lock' AND INFO LIKE 'RENAME TABLE tasks %'`, config.DBName).Scan(&waiting)
		return err == nil && waiting == 1
	}
	require.Eventually(t, waitingForRename, 5*time.Second, 20*time.Millisecond, "the writes must start with the task rename pending")

	results := probeForegroundCutoverWrites(t, ctx, foreground, budget, experimentID, taskID, runID)
	require.True(t, waitingForRename(), "the writes must be measured while the unguarded rename is pending")
	err = <-migration
	var mysqlError *mysqlDriver.MySQLError
	require.ErrorAs(t, err, &mysqlError)
	require.EqualValues(t, 1205, mysqlError.Number)
	restore()
	var timeout int
	require.NoError(t, connection.QueryRowContext(ctx, "SELECT @@SESSION.lock_wait_timeout").Scan(&timeout))
	require.Equal(t, 3, timeout)
	return results
}

func probeForegroundCutoverWrites(t *testing.T, ctx context.Context, foreground *sql.DB, budget time.Duration, experimentID, taskID, runID string) map[string]foregroundWriteResult {
	t.Helper()
	probes := []struct {
		table, query, id string
		conn             *sql.Conn
	}{
		{table: "experiments", query: "UPDATE experiments SET Description='foreground qualification' WHERE UUID=?", id: experimentID},
		{table: "tasks", query: "UPDATE tasks SET Name='foreground qualification' WHERE UUID=?", id: taskID},
		{table: "run_details", query: "UPDATE run_details SET DisplayName='foreground qualification' WHERE UUID=?", id: runID},
	}
	for i := range probes {
		conn, err := foreground.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()
		probes[i].conn = conn
	}

	completed := make(chan foregroundWriteResult, len(probes))
	for _, probe := range probes {
		go func() {
			writeCtx, cancelWrite := context.WithTimeout(ctx, budget)
			defer cancelWrite()
			started := time.Now()
			write, err := probe.conn.ExecContext(writeCtx, probe.query, probe.id)
			result := foregroundWriteResult{table: probe.table, elapsed: time.Since(started), err: err}
			if err == nil {
				result.rows, result.err = write.RowsAffected()
			}
			completed <- result
		}()
	}
	results := make(map[string]foregroundWriteResult, len(probes))
	for range probes {
		result := <-completed
		t.Logf("%s foreground update: elapsed=%s rows=%d error=%v", result.table, result.elapsed, result.rows, result.err)
		results[result.table] = result
	}
	return results
}
