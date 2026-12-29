// Copyright 2025 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"strings"
	"testing"
	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Helper to create a simple run via resource manager and return its ID.
func seedOneRun(t *testing.T) (*resource.FakeClientManager, *resource.ResourceManager, string) {
	clients, manager, run := initWithOneTimeRunV2(t)
	return clients, manager, run.UUID
}

func TestTaskWritesValidateCacheProvenance(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })
	clients, manager, run := initWithOneTimeRunV2(t)
	t.Cleanup(func() { require.NoError(t, clients.Close()) })
	ctx := ctxWithUser()
	srv := createRunServer(manager)
	producerRun, err := manager.CreateRun(ctx, &model.Run{
		DisplayName: "producer-run", ExperimentId: run.ExperimentId,
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(testIRPipeline)},
	})
	require.NoError(t, err)
	const fingerprint = "cache-fingerprint"
	create := func(t *testing.T, runID string, task *apiv2.PipelineTask) *apiv2.PipelineTask {
		t.Helper()
		created, err := srv.CreateTask(ctx, &apiv2.CreateTaskRequest{RunId: runID, Task: task})
		require.NoError(t, err)
		return created
	}
	producer := create(t, producerRun.UUID, &apiv2.PipelineTask{
		Name: "producer", State: apiv2.PipelineTask_SUCCEEDED, CacheFingerprint: fingerprint,
	})
	newer := create(t, producerRun.UUID, &apiv2.PipelineTask{
		Name: "newer-producer", State: apiv2.PipelineTask_SUCCEEDED, CacheFingerprint: fingerprint,
		CreateTime: timestamppb.New(time.Unix(2_000_000_000, 0)),
	})
	wrongFingerprint := create(t, producerRun.UUID, &apiv2.PipelineTask{
		Name: "different-fingerprint", State: apiv2.PipelineTask_SUCCEEDED, CacheFingerprint: "different",
	})
	incomplete := create(t, producerRun.UUID, &apiv2.PipelineTask{
		Name: "incomplete", State: apiv2.PipelineTask_RUNNING, CacheFingerprint: fingerprint,
	})
	foreignExperiment, err := manager.CreateExperiment(&model.Experiment{Name: "foreign-exp", Namespace: "ns2"})
	require.NoError(t, err)
	foreignRun, err := manager.CreateRun(ctx, &model.Run{
		DisplayName: "foreign-run", ExperimentId: foreignExperiment.UUID, Namespace: "ns2",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(testIRPipeline)},
	})
	require.NoError(t, err)
	require.Equal(t, "ns2", foreignRun.Namespace)
	foreign, err := clients.TaskStore().CreateTask(&model.Task{
		RunUUID: foreignRun.UUID, Namespace: "ns1", Name: "foreign-producer",
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), Fingerprint: fingerprint,
	})
	require.NoError(t, err)

	for _, tt := range []struct{ name, id string }{
		{"missing", "missing-producer"}, {"foreign", foreign.UUID},
		{"fingerprint mismatch", wrongFingerprint.GetTaskId()}, {"incomplete", incomplete.GetTaskId()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claim := &apiv2.PipelineTask{Name: "rejected", State: apiv2.PipelineTask_CACHED,
				CacheFingerprint: fingerprint, CachedTaskId: proto.String(tt.id)}
			_, err := srv.CreateTask(ctx, &apiv2.CreateTaskRequest{RunId: run.UUID, Task: claim})
			assert.ErrorContains(t, err, "cache producer")
			consumer := create(t, run.UUID, &apiv2.PipelineTask{Name: "consumer", State: apiv2.PipelineTask_RUNNING})
			_, err = srv.UpdateTask(ctx, &apiv2.UpdateTaskRequest{RunId: run.UUID, TaskId: consumer.GetTaskId(), Task: claim})
			assert.ErrorContains(t, err, "cache producer")
			_, err = srv.UpdateTasksBulk(ctx, &apiv2.UpdateTasksBulkRequest{RunId: run.UUID,
				Tasks: map[string]*apiv2.PipelineTask{consumer.GetTaskId(): claim}})
			assert.ErrorContains(t, err, "cache producer")
			stored, err := srv.GetTask(ctx, &apiv2.GetTaskRequest{RunId: run.UUID, TaskId: consumer.GetTaskId()})
			require.NoError(t, err)
			assert.Equal(t, apiv2.PipelineTask_RUNNING, stored.GetState())
			assert.Nil(t, stored.CachedTaskId)
		})
	}

	hit, err := srv.FindCachedTask(ctx, &apiv2.FindCachedTaskRequest{Namespace: "ns1", CacheFingerprint: fingerprint})
	require.NoError(t, err)
	require.Equal(t, newer.GetTaskId(), hit.GetTask().GetTaskId())
	_, err = srv.UpdateTask(ctx, &apiv2.UpdateTaskRequest{RunId: producerRun.UUID, TaskId: producer.GetTaskId(),
		Task: &apiv2.PipelineTask{State: apiv2.PipelineTask_CACHED, CachedTaskId: proto.String(producer.GetTaskId())}})
	require.ErrorContains(t, err, "cache producer")
	// A legacy producer can inherit its owning namespace from the experiment.
	_, err = clients.DB().Exec("UPDATE run_details SET Namespace = ? WHERE UUID = ?", model.NoNamespace, producerRun.UUID)
	require.NoError(t, err)
	bulkConsumer := create(t, run.UUID, &apiv2.PipelineTask{Name: "bulk-hit", State: apiv2.PipelineTask_RUNNING,
		CacheFingerprint: fingerprint})
	bulk, err := srv.UpdateTasksBulk(ctx, &apiv2.UpdateTasksBulkRequest{RunId: run.UUID,
		Tasks: map[string]*apiv2.PipelineTask{bulkConsumer.GetTaskId(): {
			State: apiv2.PipelineTask_CACHED, CachedTaskId: proto.String(producer.GetTaskId()),
		}}})
	require.NoError(t, err)
	require.Equal(t, producer.GetTaskId(), bulk.GetTasks()[bulkConsumer.GetTaskId()].GetCachedTaskId())
	cacheHit := &apiv2.PipelineTask{Name: "hit", State: apiv2.PipelineTask_CACHED, Type: apiv2.PipelineTask_RUNTIME,
		ScopePath: "root.hit", CacheFingerprint: fingerprint, CachedTaskId: proto.String(producer.GetTaskId())}
	consumer := create(t, run.UUID, cacheHit)
	updated, err := srv.UpdateTask(ctx, &apiv2.UpdateTaskRequest{RunId: run.UUID, TaskId: consumer.GetTaskId(),
		Task: &apiv2.PipelineTask{CachedTaskId: proto.String(producer.GetTaskId())}})
	require.NoError(t, err)
	require.Equal(t, producer.GetTaskId(), updated.GetCachedTaskId())
	replay := proto.CloneOf(cacheHit)
	replay.CachedTaskId = proto.String(newer.GetTaskId())
	existing := create(t, run.UUID, replay)
	require.Equal(t, consumer.GetTaskId(), existing.GetTaskId())
	require.Equal(t, producer.GetTaskId(), existing.GetCachedTaskId())
	updated, err = srv.UpdateTask(ctx, &apiv2.UpdateTaskRequest{RunId: run.UUID, TaskId: consumer.GetTaskId(), Task: replay})
	require.NoError(t, err)
	require.Equal(t, newer.GetTaskId(), updated.GetCachedTaskId())

	_, err = srv.UpdateTasksBulk(ctx, &apiv2.UpdateTasksBulkRequest{RunId: run.UUID,
		Tasks: map[string]*apiv2.PipelineTask{consumer.GetTaskId(): {CachedTaskId: proto.String(foreign.UUID)}}})
	require.ErrorContains(t, err, "cache producer")
	stored, err := srv.GetTask(ctx, &apiv2.GetTaskRequest{RunId: run.UUID, TaskId: consumer.GetTaskId()})
	require.NoError(t, err)
	require.Equal(t, newer.GetTaskId(), stored.GetCachedTaskId())
}

type taskRecordingSubjectAccessReviewClient struct {
	lastReview *authzv1.SubjectAccessReview
	reviews    []*authzv1.SubjectAccessReview
}

func (c *taskRecordingSubjectAccessReviewClient) Create(_ context.Context, sar *authzv1.SubjectAccessReview, _ metav1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	c.lastReview = sar
	c.reviews = append(c.reviews, sar)
	return &authzv1.SubjectAccessReview{
		Status: authzv1.SubjectAccessReviewStatus{
			Allowed: true,
		},
	}, nil
}

func TestTask_Create_Update_Get_List(t *testing.T) {
	// Single-user mode by default; keep it to bypass authz.
	clients, manager, run := initWithOneTimeRunV2(t)
	defer clients.Close()
	runID := run.UUID

	runSrv := createRunServer(manager)

	// Create task with inputs/outputs
	v1, err := structpb.NewValue("v1")
	assert.NoError(t, err)
	v2, err := structpb.NewValue("3.14")
	assert.NoError(t, err)
	inParams := []*apiv2.PipelineTask_InputOutputs_IOParameter{
		{
			Value:        v1,
			ParameterKey: "p1",
		},
	}
	outParams := []*apiv2.PipelineTask_InputOutputs_IOParameter{
		{
			Value:        v2,
			ParameterKey: "op1",
		},
	}
	createReq := &apiv2.CreateTaskRequest{RunId: runID, Task: &apiv2.PipelineTask{
		Name:             "trainer",
		State:            apiv2.PipelineTask_RUNNING,
		Type:             apiv2.PipelineTask_RUNTIME,
		CacheFingerprint: "fp-trainer-1",
		Inputs:           &apiv2.PipelineTask_InputOutputs{Parameters: inParams},
		Outputs:          &apiv2.PipelineTask_InputOutputs{Parameters: outParams},
	}}
	created, err := runSrv.CreateTask(context.Background(), createReq)
	assert.NoError(t, err)
	assert.NotEmpty(t, created.GetTaskId())
	assert.Equal(t, runID, created.GetRunId())
	assert.Equal(t, "trainer", created.GetName())
	assert.Equal(t, "fp-trainer-1", created.GetCacheFingerprint())
	// Verify inputs/outputs echoed back
	assert.Len(t, created.GetInputs().GetParameters(), 1)
	assert.Equal(t, "p1", created.GetInputs().GetParameters()[0].GetParameterKey())
	assert.Len(t, created.GetOutputs().GetParameters(), 1)
	assert.Equal(t, "op1", created.GetOutputs().GetParameters()[0].GetParameterKey())

	// Update task: change status and outputs
	updReq := &apiv2.UpdateTaskRequest{RunId: runID, TaskId: created.GetTaskId(), Task: &apiv2.PipelineTask{
		TaskId:           created.GetTaskId(),
		Name:             "trainer",
		State:            apiv2.PipelineTask_SUCCEEDED,
		CacheFingerprint: "fp-trainer-1",
		Outputs: &apiv2.PipelineTask_InputOutputs{Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
			{
				Value:        func() *structpb.Value { v, _ := structpb.NewValue("done"); return v }(),
				ParameterKey: "op1",
			},
		}},
	}}
	updated, err := runSrv.UpdateTask(context.Background(), updReq)
	assert.NoError(t, err)
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, updated.GetState())
	assert.Equal(t, "fp-trainer-1", updated.GetCacheFingerprint())
	// Ordinary parameter outputs with the same key later-wins (value is replaced).

	params := updated.GetOutputs().GetParameters()
	assert.Len(t, params, 1)
	assert.Equal(t, "op1", params[0].GetParameterKey())
	assert.Equal(t, "done", params[0].GetValue().AsInterface())

	// GetTask
	got, err := runSrv.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: created.GetTaskId()})
	assert.NoError(t, err)
	assert.Equal(t, created.GetTaskId(), got.GetTaskId())
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, got.GetState())
	assert.Equal(t, "fp-trainer-1", got.GetCacheFingerprint())

	// FindCachedTask must locate the API-created fingerprint.
	cached, err := runSrv.FindCachedTask(context.Background(), &apiv2.FindCachedTaskRequest{
		Namespace:        run.Namespace,
		CacheFingerprint: "fp-trainer-1",
	})
	assert.NoError(t, err)
	if assert.NotNil(t, cached.GetTask()) {
		assert.Equal(t, created.GetTaskId(), cached.GetTask().GetTaskId())
		assert.Equal(t, "fp-trainer-1", cached.GetTask().GetCacheFingerprint())
	}

	// ListTasks by run ID
	listResp, err := runSrv.ListTasks(context.Background(), &apiv2.ListTasksRequest{RunId: runID, PageSize: 50})
	assert.NoError(t, err)
	assert.GreaterOrEqual(t, int(listResp.GetTotalSize()), 1)
	found := false
	for _, tt := range listResp.GetTasks() {
		if tt.GetTaskId() == created.GetTaskId() {
			found = true
			break
		}
	}
	assert.True(t, found)
}

func TestTask_Create_PersistsDisplayNameAndStatusMetadata(t *testing.T) {
	clients, manager, runID := seedOneRun(t)
	defer clients.Close()

	runSrv := createRunServer(manager)
	statusMetadata := &apiv2.PipelineTask_StatusMetadata{
		Message: "task failed",
		CustomProperties: map[string]*structpb.Value{
			"reason": structpb.NewStringValue("oom"),
		},
	}

	created, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: runID,
		Task: &apiv2.PipelineTask{
			RunId:          runID,
			Name:           "trainer",
			DisplayName:    "Trainer Display",
			State:          apiv2.PipelineTask_FAILED,
			StatusMetadata: statusMetadata,
		},
	})
	assert.NoError(t, err)
	assert.Equal(t, "Trainer Display", created.GetDisplayName())
	assert.Equal(t, "task failed", created.GetStatusMetadata().GetMessage())

	got, err := runSrv.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: created.GetTaskId()})
	assert.NoError(t, err)
	assert.Equal(t, "Trainer Display", got.GetDisplayName())
	assert.Equal(t, "task failed", got.GetStatusMetadata().GetMessage())
	assert.Equal(t, "oom", got.GetStatusMetadata().GetCustomProperties()["reason"].GetStringValue())
}

func TestTask_Update_ClearsStatusMetadataWithExplicitEmptyStruct(t *testing.T) {
	clients, manager, runID := seedOneRun(t)
	defer clients.Close()

	runSrv := createRunServer(manager)

	created, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: runID,
		Task: &apiv2.PipelineTask{
			RunId:       runID,
			Name:        "trainer",
			State:       apiv2.PipelineTask_FAILED,
			DisplayName: "Trainer Display",
			StatusMetadata: &apiv2.PipelineTask_StatusMetadata{
				Message: "task failed",
				CustomProperties: map[string]*structpb.Value{
					"reason": structpb.NewStringValue("oom"),
				},
			},
		},
	})
	require.NoError(t, err)

	updated, err := runSrv.UpdateTask(context.Background(), &apiv2.UpdateTaskRequest{
		RunId:  runID,
		TaskId: created.GetTaskId(),
		Task: &apiv2.PipelineTask{
			TaskId:         created.GetTaskId(),
			RunId:          runID,
			State:          apiv2.PipelineTask_CACHED,
			StatusMetadata: &apiv2.PipelineTask_StatusMetadata{},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, updated.GetStatusMetadata())
	assert.Empty(t, updated.GetStatusMetadata().GetMessage())
	assert.Empty(t, updated.GetStatusMetadata().GetCustomProperties())

	got, err := runSrv.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: created.GetTaskId()})
	require.NoError(t, err)
	require.NotNil(t, got.GetStatusMetadata())
	assert.Equal(t, apiv2.PipelineTask_CACHED, got.GetState())
	assert.Empty(t, got.GetStatusMetadata().GetMessage())
	assert.Empty(t, got.GetStatusMetadata().GetCustomProperties())
}

func TestCreateTask_ReusesExistingLogicalIdentity(t *testing.T) {
	clients, manager, run := initWithOneTimeRunV2(t)
	defer clients.Close()

	runSrv := createRunServer(manager)
	request := &apiv2.CreateTaskRequest{
		RunId: run.UUID,
		Task: &apiv2.PipelineTask{
			RunId:     run.UUID,
			Name:      "trainer",
			State:     apiv2.PipelineTask_RUNNING,
			Type:      apiv2.PipelineTask_RUNTIME,
			ScopePath: "root.pipeline.trainer",
		},
	}

	firstTask, err := runSrv.CreateTask(context.Background(), request)
	assert.NoError(t, err)

	secondTask, err := runSrv.CreateTask(context.Background(), request)
	assert.NoError(t, err)
	assert.Equal(t, firstTask.GetTaskId(), secondTask.GetTaskId())
}

func TestCreateTask_DifferentIterationIndexCreatesDistinctTasks(t *testing.T) {
	clients, manager, run := initWithOneTimeRunV2(t)
	defer clients.Close()

	runSrv := createRunServer(manager)
	baseTask := &apiv2.PipelineTask{
		RunId:     run.UUID,
		Name:      "trainer",
		State:     apiv2.PipelineTask_RUNNING,
		Type:      apiv2.PipelineTask_RUNTIME,
		ScopePath: "root.pipeline.trainer",
	}

	firstTask, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run.UUID,
		Task: func() *apiv2.PipelineTask {
			task := proto.Clone(baseTask).(*apiv2.PipelineTask)
			task.TypeAttributes = &apiv2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(0)}
			return task
		}(),
	})
	assert.NoError(t, err)

	secondTask, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run.UUID,
		Task: func() *apiv2.PipelineTask {
			task := proto.Clone(baseTask).(*apiv2.PipelineTask)
			task.TypeAttributes = &apiv2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(1)}
			return task
		}(),
	})
	assert.NoError(t, err)
	assert.NotEqual(t, firstTask.GetTaskId(), secondTask.GetTaskId())
}

func TestFindCachedTask_ReturnsLatestSucceededMatch(t *testing.T) {
	clients, manager, run := initWithOneTimeRunV2(t)
	defer clients.Close()

	runSrv := createRunServer(manager)
	taskStore := clients.TaskStore()

	olderMatch, err := taskStore.CreateTask(&model.Task{
		Namespace:      run.Namespace,
		RunUUID:        run.UUID,
		Name:           "older-match",
		Fingerprint:    "cache-fp",
		State:          model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		CreatedAtInSec: 100,
	})
	assert.NoError(t, err)

	_, err = taskStore.CreateTask(&model.Task{
		Namespace:      run.Namespace,
		RunUUID:        run.UUID,
		Name:           "failed-match",
		Fingerprint:    "cache-fp",
		State:          model.TaskStatus(apiv2.PipelineTask_FAILED),
		CreatedAtInSec: 150,
	})
	assert.NoError(t, err)

	latestMatch, err := taskStore.CreateTask(&model.Task{
		Namespace:      run.Namespace,
		RunUUID:        run.UUID,
		Name:           "latest-match",
		Fingerprint:    "cache-fp",
		State:          model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		CreatedAtInSec: 200,
	})
	assert.NoError(t, err)

	response, err := runSrv.FindCachedTask(context.Background(), &apiv2.FindCachedTaskRequest{
		Namespace:        run.Namespace,
		CacheFingerprint: "cache-fp",
	})
	assert.NoError(t, err)
	if assert.NotNil(t, response.GetTask()) {
		assert.Equal(t, latestMatch.UUID, response.GetTask().GetTaskId())
		assert.NotEqual(t, olderMatch.UUID, response.GetTask().GetTaskId())
		assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, response.GetTask().GetState())
	}
}

func TestFindCachedTask_UsesListVerb(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clients, _, run := initWithOneTimeRunV2(t)
	defer clients.Close()

	_, err := clients.TaskStore().CreateTask(&model.Task{
		Namespace:      run.Namespace,
		RunUUID:        run.UUID,
		Name:           "cached-task",
		Fingerprint:    "cache-fp",
		State:          model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		CreatedAtInSec: 100,
	})
	assert.NoError(t, err)

	recorder := &taskRecordingSubjectAccessReviewClient{}
	clients.SubjectAccessReviewClientFake = recorder
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	runSrv := createRunServer(manager)

	_, err = runSrv.FindCachedTask(ctxWithUser(), &apiv2.FindCachedTaskRequest{
		Namespace:        run.Namespace,
		CacheFingerprint: "cache-fp",
	})
	assert.NoError(t, err)
	if assert.NotNil(t, recorder.lastReview) {
		assert.Equal(t, common.RbacResourceVerbList, recorder.lastReview.Spec.ResourceAttributes.Verb)
		assert.Equal(t, run.Namespace, recorder.lastReview.Spec.ResourceAttributes.Namespace)
	}
}

func TestFindCachedTask_BoundRunNamespaceMismatchReturnsPermissionDenied(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clients, _, run := initWithOneTimeRunV2(t)
	defer clients.Close()
	clients.SubjectAccessReviewClientFake = &taskRecordingSubjectAccessReviewClient{}
	runs := &countingRunServerStore{RunStoreInterface: clients.RunStore()}
	clients.SetRunStore(runs)
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	runSrv := createRunServer(manager)

	ctx := ctxWithUser()
	requestMetadata, _ := metadata.FromIncomingContext(ctx)
	requestMetadata = requestMetadata.Copy()
	requestMetadata.Set(auth.BoundRunIDMetadataKey, run.UUID)
	ctx = metadata.NewIncomingContext(ctx, requestMetadata)

	_, err := runSrv.FindCachedTask(ctx, &apiv2.FindCachedTaskRequest{
		Namespace:        "other-ns",
		CacheFingerprint: "cache-fp",
	})
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.NotContains(t, status.Convert(err).Proto().String(), run.Namespace)
	assert.NotContains(t, runs.hydrateTaskHistory, true, "namespace checks only need run ownership")

	// A legacy run inherits its effective namespace from the experiment.
	_, err = clients.DB().Exec(`UPDATE run_details SET Namespace = '' WHERE UUID = ?`, run.UUID)
	require.NoError(t, err)
	_, err = runSrv.FindCachedTask(ctx, &apiv2.FindCachedTaskRequest{Namespace: run.Namespace, CacheFingerprint: "cache-fp"})
	require.NoError(t, err)
	require.Equal(t, 2, runs.getRunCalls)
	require.Empty(t, runs.hydrateTaskHistory, "checking a bound namespace needs neither task counts nor payloads")
}

func TestCreateTask_CacheEntryStaysInAuthorizedRunNamespace(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clients, _, run := initWithOneTimeRunV2(t)
	defer clients.Close()
	require.Equal(t, "ns1", run.Namespace)
	// The stored run owner, not the experiment, authorizes task writes.
	_, err := clients.DB().Exec(`UPDATE experiments SET Namespace = ? WHERE UUID = ?`, "other-ns", run.ExperimentId)
	require.NoError(t, err)

	recorder := &taskRecordingSubjectAccessReviewClient{}
	clients.SubjectAccessReviewClientFake = recorder
	runs := &countingRunServerStore{RunStoreInterface: clients.RunStore()}
	clients.SetRunStore(runs)
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	runSrv := createRunServer(manager)
	ctx := ctxWithUser()

	created, err := runSrv.CreateTask(ctx, &apiv2.CreateTaskRequest{
		RunId: run.UUID,
		Task: &apiv2.PipelineTask{
			RunId:            run.UUID,
			Name:             "producer",
			State:            apiv2.PipelineTask_SUCCEEDED,
			CacheFingerprint: "shared-fp",
		},
	})
	require.NoError(t, err)
	assert.Empty(t, runs.hydrateTaskHistory, "creating a task only needs the run owner and import status")
	require.NotNil(t, recorder.lastReview)
	require.Equal(t, run.Namespace, recorder.lastReview.Spec.ResourceAttributes.Namespace)

	stored, err := manager.GetTask(created.GetTaskId())
	require.NoError(t, err)
	assert.Equal(t, run.Namespace, stored.Namespace)

	otherNamespace, err := runSrv.FindCachedTask(ctx, &apiv2.FindCachedTaskRequest{Namespace: "other-ns", CacheFingerprint: "shared-fp"})
	require.NoError(t, err)
	assert.Nil(t, otherNamespace.GetTask(), "another namespace must not reuse this run's cache entry")

	runNamespace, err := runSrv.FindCachedTask(ctx, &apiv2.FindCachedTaskRequest{Namespace: run.Namespace, CacheFingerprint: "shared-fp"})
	require.NoError(t, err)
	if assert.NotNil(t, runNamespace.GetTask()) {
		assert.Equal(t, created.GetTaskId(), runNamespace.GetTask().GetTaskId())
	}
}

func TestTask_RunHydration_WithInputsOutputs_ArtifactsAndMetrics(t *testing.T) {
	// Multi-user on to exercise auth paths, but use helper ctx for headers.
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clients, manager, run := initWithOneTimeRun(t)
	defer clients.Close()

	runSrv := createRunServer(manager)
	artSrv := createArtifactServer(manager)

	// Create a task with IO
	create := &apiv2.CreateTaskRequest{
		RunId: run.UUID,
		Task: &apiv2.PipelineTask{
			RunId: run.UUID,
			Name:  "preprocess",
			State: apiv2.PipelineTask_RUNNING,
			Inputs: &apiv2.PipelineTask_InputOutputs{Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
				{
					Value:        func() *structpb.Value { v, _ := structpb.NewValue("0.5"); return v }(),
					ParameterKey: "threshold",
				},
			}},
			Outputs: &apiv2.PipelineTask_InputOutputs{Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
				{
					Value:        func() *structpb.Value { v, _ := structpb.NewValue("100"); return v }(),
					ParameterKey: "rows",
				},
			}},
		}}
	created, err := runSrv.CreateTask(ctxWithUser(), create)
	assert.NoError(t, err)

	// Create an artifact and link it as output of the task
	_, err = artSrv.CreateArtifact(ctxWithUser(),
		&apiv2.CreateArtifactRequest{
			RunId:       run.UUID,
			TaskId:      created.GetTaskId(),
			ProducerKey: "some-parent-task-output",
			Artifact: &apiv2.Artifact{
				Namespace: run.Namespace,
				Type:      apiv2.Artifact_Model,
				Uri:       strPTR("gs://bucket/model"),
				Name:      "m1",
			}})
	assert.NoError(t, err)

	// Confirm a link was created between the task and the artifact
	artifactTasks, err := artSrv.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{
		TaskIds:  []string{created.GetTaskId()},
		RunIds:   []string{run.UUID},
		PageSize: 10,
	})
	assert.NoError(t, err)
	assert.Equal(t, int32(1), artifactTasks.GetTotalSize())
	assert.Equal(t, 1, len(artifactTasks.GetArtifactTasks()))

	// Both authorization and run-state checks need ownership only. The
	// response must still include the artifact linked before the update.
	counts := &countingTaskStore{TaskStoreInterface: clients.TaskStore()}
	clients.SetTaskStore(counts)
	runSrv = createRunServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))
	updated, err := runSrv.UpdateTask(ctxWithUser(),
		&apiv2.UpdateTaskRequest{
			RunId:  run.UUID,
			TaskId: created.GetTaskId(),
			Task: &apiv2.PipelineTask{
				TaskId:  created.GetTaskId(),
				RunId:   run.UUID,
				State:   apiv2.PipelineTask_SUCCEEDED,
				Outputs: &apiv2.PipelineTask_InputOutputs{},
			}})
	require.NoError(t, err)
	require.Zero(t, counts.singleCalls)
	require.Equal(t, []string{created.GetTaskId(), created.GetTaskId()}, counts.requestedIDs)
	require.Len(t, updated.GetOutputs().GetArtifacts(), 1)
	output := updated.GetOutputs().GetArtifacts()[0]
	require.Equal(t, "some-parent-task-output", output.GetArtifactKey())
	require.Len(t, output.GetArtifacts(), 1)
	require.Equal(t, "gs://bucket/model", output.GetArtifacts()[0].GetUri())

	// Now fetch the run and ensure tasks are hydrated with inputs/outputs
	fullView := apiv2.GetRunRequest_FULL
	gr, err := runSrv.GetRun(ctxWithUser(), &apiv2.GetRunRequest{RunId: run.UUID, View: &fullView})
	assert.NoError(t, err)
	assert.NotNil(t, gr)
	assert.GreaterOrEqual(t, len(gr.GetTasks()), 1)
	var taskFound *apiv2.PipelineTask
	for _, tt := range gr.GetTasks() {
		if tt.GetTaskId() == created.GetTaskId() {
			taskFound = tt
			break
		}
	}
	if assert.NotNil(t, taskFound, "created task not present in hydrated run") {
		// Parameters present
		assert.Equal(t, 1, len(taskFound.GetInputs().GetParameters()))
		if assert.NotNil(t, taskFound.GetInputs().GetParameters(), "parameters not present in hydrated task") {
			assert.Equal(t, "threshold", taskFound.GetInputs().GetParameters()[0].GetParameterKey())
			// Outputs updated and artifact reference present
			assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, taskFound.GetState())
		}
		assert.Equal(t, 1, len(taskFound.GetOutputs().GetArtifacts()))
		if assert.NotNil(t, taskFound.GetOutputs().GetArtifacts(), "artifacts not present in hydrated task") {
			ioArtifact := taskFound.GetOutputs().GetArtifacts()[0]
			assert.Equal(t, "some-parent-task-output", ioArtifact.GetArtifactKey())
			if assert.NotNil(t, ioArtifact.GetProducer()) {
				assert.Equal(t, taskFound.Name, ioArtifact.GetProducer().GetTaskName())
			}
			if assert.Len(t, ioArtifact.GetArtifacts(), 1, "expected exactly one hydrated artifact") {
				artifact := ioArtifact.GetArtifacts()[0]
				if assert.NotNil(t, artifact.Uri) {
					assert.Equal(t, "gs://bucket/model", *artifact.Uri)
				}
				assert.Equal(t, "m1", artifact.Name)
			}
		}
	}

}

func TestTaskArtifactConversionSharesRepeatedValues(t *testing.T) {
	artifact := &model.Artifact{UUID: "artifact", Metadata: model.JSONData{"kind": "model"}}
	task := &model.Task{
		InputArtifactsHydrated:  []model.TaskArtifactHydrated{{Value: artifact, Key: "input", Type: apiv2.IOType_COMPONENT_INPUT}},
		OutputArtifactsHydrated: []model.TaskArtifactHydrated{{Value: artifact, Key: "output", Type: apiv2.IOType_OUTPUT}},
	}
	converted, err := toAPITask(task, nil)
	require.NoError(t, err)
	input := converted.GetInputs().GetArtifacts()[0]
	output := converted.GetOutputs().GetArtifacts()[0]
	require.Equal(t, "input", input.GetArtifactKey())
	require.Equal(t, "output", output.GetArtifactKey())
	require.Same(t, input.GetArtifacts()[0], output.GetArtifacts()[0])
	wire, err := proto.Marshal(converted)
	require.NoError(t, err)
	var received apiv2.PipelineTask
	require.NoError(t, proto.Unmarshal(wire, &received))
	require.True(t, proto.Equal(converted, &received))
	require.NotSame(t, received.GetInputs().GetArtifacts()[0].GetArtifacts()[0], received.GetOutputs().GetArtifacts()[0].GetArtifacts()[0])
}

// A full run page can repeat an artifact on many links. Count the wire
// bytes without allocating a buffer for the full response.
func TestTaskArtifactConversionKeepsAllLinksAcrossRuns(t *testing.T) {
	shared := &model.Artifact{UUID: "model", URI: proto.String(strings.Repeat("x", 64<<10))}
	makeRun := func(id string) *model.Run {
		task := &model.Task{UUID: id + "-task", RunUUID: id}
		for range 800 {
			task.OutputArtifactsHydrated = append(task.OutputArtifactsHydrated, model.TaskArtifactHydrated{
				Key: "models", Type: apiv2.IOType_OUTPUT, Value: shared,
			})
		}
		return &model.Run{
			UUID: id, PipelineSpec: model.PipelineSpec{PipelineVersionId: "version"},
			Tasks: []*model.Task{task},
		}
	}
	runs := toAPIRuns([]*model.Run{makeRun("first"), makeRun("second")})
	require.Len(t, runs, 2)
	var first *apiv2.Artifact
	for _, run := range runs {
		require.Nil(t, run.GetError())
		require.Len(t, run.GetTasks(), 1)
		groups := run.GetTasks()[0].GetOutputs().GetArtifacts()
		require.Len(t, groups, 1)
		artifacts := groups[0].GetArtifacts()
		require.Len(t, artifacts, 800)
		if first == nil {
			first = artifacts[0]
		}
		require.Same(t, first, artifacts[799])
	}
	require.Greater(t, proto.Size(&apiv2.ListRunsResponse{Runs: runs}), 100<<20)
}

func TestTask_RunHydration_GroupsArtifactsByKeyAndIteration(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clients, manager, run := initWithOneTimeRunV2(t)
	defer clients.Close()

	runSrv := createRunServer(manager)
	artSrv := createArtifactServer(manager)

	created, err := runSrv.CreateTask(ctxWithUser(), &apiv2.CreateTaskRequest{
		RunId: run.UUID,
		Task: &apiv2.PipelineTask{
			RunId: run.UUID,
			Name:  "trainer",
			State: apiv2.PipelineTask_RUNNING,
		},
	})
	require.NoError(t, err)

	iter0 := int64(0)
	iter1 := int64(1)
	_, err = artSrv.CreateArtifactsBulk(ctxWithUser(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       run.UUID,
				TaskId:      created.GetTaskId(),
				ProducerKey: "models",
				Artifact: &apiv2.Artifact{
					Namespace: run.Namespace,
					Type:      apiv2.Artifact_Model,
					Uri:       strPTR("gs://bucket/model-1"),
					Name:      "model-1",
				},
			},
			{
				RunId:       run.UUID,
				TaskId:      created.GetTaskId(),
				ProducerKey: "models",
				Artifact: &apiv2.Artifact{
					Namespace: run.Namespace,
					Type:      apiv2.Artifact_Model,
					Uri:       strPTR("gs://bucket/model-2"),
					Name:      "model-2",
				},
			},
			{
				RunId:          run.UUID,
				TaskId:         created.GetTaskId(),
				ProducerKey:    "iteration-output",
				IterationIndex: &iter0,
				Artifact: &apiv2.Artifact{
					Namespace: run.Namespace,
					Type:      apiv2.Artifact_Dataset,
					Uri:       strPTR("gs://bucket/iter-0"),
					Name:      "dataset-iter-0",
				},
			},
			{
				RunId:          run.UUID,
				TaskId:         created.GetTaskId(),
				ProducerKey:    "iteration-output",
				IterationIndex: &iter1,
				Artifact: &apiv2.Artifact{
					Namespace: run.Namespace,
					Type:      apiv2.Artifact_Dataset,
					Uri:       strPTR("gs://bucket/iter-1"),
					Name:      "dataset-iter-1",
				},
			},
		},
	})
	require.NoError(t, err)

	_, err = runSrv.UpdateTask(ctxWithUser(), &apiv2.UpdateTaskRequest{
		RunId:  run.UUID,
		TaskId: created.GetTaskId(),
		Task: &apiv2.PipelineTask{
			TaskId:  created.GetTaskId(),
			RunId:   run.UUID,
			State:   apiv2.PipelineTask_SUCCEEDED,
			Outputs: &apiv2.PipelineTask_InputOutputs{},
		},
	})
	require.NoError(t, err)

	fullView := apiv2.GetRunRequest_FULL
	gr, err := runSrv.GetRun(ctxWithUser(), &apiv2.GetRunRequest{RunId: run.UUID, View: &fullView})
	require.NoError(t, err)

	var hydratedTask *apiv2.PipelineTask
	for _, task := range gr.GetTasks() {
		if task.GetTaskId() == created.GetTaskId() {
			hydratedTask = task
			break
		}
	}
	require.NotNil(t, hydratedTask)

	require.Len(t, hydratedTask.GetOutputs().GetArtifacts(), 3)

	var modelGroup *apiv2.PipelineTask_InputOutputs_IOArtifact
	iterationGroups := make(map[int64]*apiv2.PipelineTask_InputOutputs_IOArtifact)
	for _, ioArtifact := range hydratedTask.GetOutputs().GetArtifacts() {
		require.NotNil(t, ioArtifact.GetProducer())
		assert.Equal(t, hydratedTask.GetName(), ioArtifact.GetProducer().GetTaskName())

		switch ioArtifact.GetArtifactKey() {
		case "models":
			modelGroup = ioArtifact
		case "iteration-output":
			require.NotNil(t, ioArtifact.GetProducer().Iteration)
			iterationGroups[*ioArtifact.GetProducer().Iteration] = ioArtifact
		default:
			t.Fatalf("unexpected artifact key %q", ioArtifact.GetArtifactKey())
		}
	}

	require.NotNil(t, modelGroup, "expected grouped non-iterator artifacts")
	require.Len(t, modelGroup.GetArtifacts(), 2)
	assert.Nil(t, modelGroup.GetProducer().Iteration)

	modelURIs := map[string]string{}
	for _, artifact := range modelGroup.GetArtifacts() {
		require.NotNil(t, artifact.Uri)
		modelURIs[artifact.GetName()] = artifact.GetUri()
	}
	assert.Equal(t, map[string]string{
		"model-1": "gs://bucket/model-1",
		"model-2": "gs://bucket/model-2",
	}, modelURIs)

	require.Len(t, iterationGroups, 2)
	for iteration, expected := range map[int64]struct {
		name string
		uri  string
	}{
		0: {name: "dataset-iter-0", uri: "gs://bucket/iter-0"},
		1: {name: "dataset-iter-1", uri: "gs://bucket/iter-1"},
	} {
		group := iterationGroups[iteration]
		require.NotNil(t, group, "expected hydrated iteration group %d", iteration)
		require.Len(t, group.GetArtifacts(), 1)
		require.NotNil(t, group.GetArtifacts()[0].Uri)
		assert.Equal(t, expected.name, group.GetArtifacts()[0].GetName())
		assert.Equal(t, expected.uri, group.GetArtifacts()[0].GetUri())
	}
}

func TestListTasks_ByParent(t *testing.T) {
	cm, rm, runID := seedOneRun(t)
	defer cm.Close()
	server := createRunServer(rm)

	// Create parent task
	parent, err := server.CreateTask(context.Background(),
		&apiv2.CreateTaskRequest{
			RunId: runID,
			Task: &apiv2.PipelineTask{
				RunId: runID,
				Name:  "parent",
			},
		},
	)
	assert.NoError(t, err)

	// Create child task with ParentTaskId
	child, err := server.CreateTask(context.Background(),
		&apiv2.CreateTaskRequest{
			RunId: runID,
			Task: &apiv2.PipelineTask{
				RunId:        runID,
				Name:         "child",
				ParentTaskId: strPTR(parent.GetTaskId()),
			},
		},
	)
	assert.NoError(t, err)
	assert.NotEmpty(t, child.GetTaskId())

	// List by parent ID
	resp, err := server.ListTasks(context.Background(),
		&apiv2.ListTasksRequest{
			RunId: runID,
			ParentFilter: &apiv2.ListTasksRequest_ParentId{
				ParentId: parent.GetTaskId(),
			},
			PageSize: 50,
		})
	assert.NoError(t, err)
	assert.Equal(t, int32(1), resp.GetTotalSize())
	assert.Equal(t, 1, len(resp.GetTasks()))
	assert.Equal(t, child.GetTaskId(), resp.GetTasks()[0].GetTaskId())
}

func TestListTasks_ByRunIncludesChildTasks(t *testing.T) {
	cm, rm, runID := seedOneRun(t)
	defer cm.Close()
	server := createRunServer(rm)

	parent, err := server.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: runID,
		Task: &apiv2.PipelineTask{
			RunId: runID,
			Name:  "parent",
		},
	})
	assert.NoError(t, err)

	child, err := server.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: runID,
		Task: &apiv2.PipelineTask{
			RunId:        runID,
			Name:         "child",
			ParentTaskId: strPTR(parent.GetTaskId()),
		},
	})
	assert.NoError(t, err)

	resp, err := server.ListTasks(context.Background(), &apiv2.ListTasksRequest{
		RunId:    runID,
		PageSize: 50,
	})
	assert.NoError(t, err)

	var parentTask *apiv2.PipelineTask
	for _, task := range resp.GetTasks() {
		if task.GetTaskId() == parent.GetTaskId() {
			parentTask = task
			break
		}
	}
	if assert.NotNil(t, parentTask) {
		if assert.Len(t, parentTask.GetChildTasks(), 1) {
			assert.Equal(t, child.GetTaskId(), parentTask.GetChildTasks()[0].GetTaskId())
			assert.Equal(t, child.GetName(), parentTask.GetChildTasks()[0].GetName())
		}
	}
}

func TestCreateTask_RejectsParentFromDifferentRun(t *testing.T) {
	clients, manager, run1ID := seedOneRun(t)
	defer clients.Close()

	run2, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run-2",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(testIRPipeline),
		},
	})
	assert.NoError(t, err)

	runSrv := createRunServer(manager)
	parent, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run1ID,
		Task: &apiv2.PipelineTask{
			RunId: run1ID,
			Name:  "parent",
		},
	})
	assert.NoError(t, err)

	_, err = runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run2.UUID,
		Task: &apiv2.PipelineTask{
			RunId:        run2.UUID,
			Name:         "child",
			ParentTaskId: strPTR(parent.GetTaskId()),
		},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "parent_task_id must belong to the same run")
}

func TestUpdateTask_RejectsParentFromDifferentRun(t *testing.T) {
	clients, manager, run1ID := seedOneRun(t)
	defer clients.Close()

	run2, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run-2",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(testIRPipeline),
		},
	})
	assert.NoError(t, err)

	runSrv := createRunServer(manager)
	parent, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run1ID,
		Task: &apiv2.PipelineTask{
			RunId: run1ID,
			Name:  "parent",
		},
	})
	assert.NoError(t, err)
	child, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run2.UUID,
		Task: &apiv2.PipelineTask{
			RunId: run2.UUID,
			Name:  "child",
		},
	})
	assert.NoError(t, err)

	_, err = runSrv.UpdateTask(context.Background(), &apiv2.UpdateTaskRequest{
		RunId:  run2.UUID,
		TaskId: child.GetTaskId(),
		Task: &apiv2.PipelineTask{
			TaskId:       child.GetTaskId(),
			RunId:        run2.UUID,
			Name:         "child",
			ParentTaskId: strPTR(parent.GetTaskId()),
		},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "parent_task_id must belong to the same run")
}

func TestParentScopedReadsIgnoreChildrenFromOtherRuns(t *testing.T) {
	clients, manager, run1ID := seedOneRun(t)
	defer clients.Close()

	run2, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run-2",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(testIRPipeline),
		},
	})
	assert.NoError(t, err)

	runSrv := createRunServer(manager)
	parent, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run1ID,
		Task: &apiv2.PipelineTask{
			RunId: run1ID,
			Name:  "parent",
		},
	})
	assert.NoError(t, err)

	// Seed inconsistent data directly to make sure read paths stay scoped even if
	// a bad parent reference already exists in storage.
	_, err = manager.CreateTask(&model.Task{
		RunUUID:        run2.UUID,
		Name:           "cross-run-child",
		ParentTaskUUID: strPTR(parent.GetTaskId()),
	})
	assert.NoError(t, err)

	resp, err := runSrv.ListTasks(context.Background(), &apiv2.ListTasksRequest{
		RunId:        run1ID,
		ParentFilter: &apiv2.ListTasksRequest_ParentId{ParentId: parent.GetTaskId()},
		PageSize:     50,
	})
	assert.NoError(t, err)
	assert.Equal(t, int32(0), resp.GetTotalSize())
	assert.Len(t, resp.GetTasks(), 0)

	gotParent, err := runSrv.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: run1ID, TaskId: parent.GetTaskId()})
	assert.NoError(t, err)
	assert.Len(t, gotParent.GetChildTasks(), 0)
}

func TestUpdateTasksBulk_Success(t *testing.T) {
	// Single-user mode to bypass authz
	clients, manager, runID := seedOneRun(t)
	defer clients.Close()

	runSrv := createRunServer(manager)

	// Create three tasks
	v1, _ := structpb.NewValue("initial1")
	v2, _ := structpb.NewValue("initial2")
	v3, _ := structpb.NewValue("initial3")

	task1, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: runID,
		Task: &apiv2.PipelineTask{
			RunId: runID,
			Name:  "task1",
			State: apiv2.PipelineTask_RUNNING,
			Outputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
					{Value: v1, ParameterKey: "out1"},
				},
			},
		},
	})
	assert.NoError(t, err)

	task2, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: runID,
		Task: &apiv2.PipelineTask{
			RunId: runID,
			Name:  "task2",
			State: apiv2.PipelineTask_RUNNING,
			Outputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
					{Value: v2, ParameterKey: "out2"},
				},
			},
		},
	})
	assert.NoError(t, err)

	task3, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: runID,
		Task: &apiv2.PipelineTask{
			RunId: runID,
			Name:  "task3",
			State: apiv2.PipelineTask_RUNNING,
			Outputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
					{Value: v3, ParameterKey: "out3"},
				},
			},
		},
	})
	assert.NoError(t, err)

	// Update all three tasks in bulk
	updatedV1, _ := structpb.NewValue("updated1")
	updatedV2, _ := structpb.NewValue("updated2")
	updatedV3, _ := structpb.NewValue("updated3")

	bulkReq := &apiv2.UpdateTasksBulkRequest{
		RunId: runID,
		Tasks: map[string]*apiv2.PipelineTask{
			task1.GetTaskId(): {
				TaskId: task1.GetTaskId(),
				Name:   "task1",
				State:  apiv2.PipelineTask_SUCCEEDED,
				Outputs: &apiv2.PipelineTask_InputOutputs{
					Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
						{Value: updatedV1, ParameterKey: "out1"},
					},
				},
			},
			task2.GetTaskId(): {
				TaskId: task2.GetTaskId(),
				Name:   "task2",
				State:  apiv2.PipelineTask_FAILED,
				Outputs: &apiv2.PipelineTask_InputOutputs{
					Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
						{Value: updatedV2, ParameterKey: "out2"},
					},
				},
			},
			task3.GetTaskId(): {
				TaskId: task3.GetTaskId(),
				Name:   "task3",
				State:  apiv2.PipelineTask_SKIPPED,
				Outputs: &apiv2.PipelineTask_InputOutputs{
					Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
						{Value: updatedV3, ParameterKey: "out3"},
					},
				},
			},
		},
	}

	resp, err := runSrv.UpdateTasksBulk(context.Background(), bulkReq)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, 3, len(resp.GetTasks()))

	// Verify each task was updated correctly
	updatedTask1 := resp.GetTasks()[task1.GetTaskId()]
	assert.NotNil(t, updatedTask1)
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, updatedTask1.GetState())
	params := updatedTask1.GetOutputs().GetParameters()
	assert.Len(t, params, 1)
	assert.Equal(t, "out1", params[0].GetParameterKey())
	assert.Equal(t, "updated1", params[0].GetValue().AsInterface())

	updatedTask2 := resp.GetTasks()[task2.GetTaskId()]
	assert.NotNil(t, updatedTask2)
	assert.Equal(t, apiv2.PipelineTask_FAILED, updatedTask2.GetState())
	params = updatedTask2.GetOutputs().GetParameters()
	assert.Len(t, params, 1)
	assert.Equal(t, "out2", params[0].GetParameterKey())
	assert.Equal(t, "updated2", params[0].GetValue().AsInterface())

	updatedTask3 := resp.GetTasks()[task3.GetTaskId()]
	assert.NotNil(t, updatedTask3)
	assert.Equal(t, apiv2.PipelineTask_SKIPPED, updatedTask3.GetState())
	params = updatedTask3.GetOutputs().GetParameters()
	assert.Len(t, params, 1)
	assert.Equal(t, "out3", params[0].GetParameterKey())
	assert.Equal(t, "updated3", params[0].GetValue().AsInterface())

	// Verify updates persisted by fetching individually
	fetched1, err := runSrv.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: task1.GetTaskId()})
	assert.NoError(t, err)
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, fetched1.GetState())

	fetched2, err := runSrv.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: task2.GetTaskId()})
	assert.NoError(t, err)
	assert.Equal(t, apiv2.PipelineTask_FAILED, fetched2.GetState())

	fetched3, err := runSrv.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: runID, TaskId: task3.GetTaskId()})
	assert.NoError(t, err)
	assert.Equal(t, apiv2.PipelineTask_SKIPPED, fetched3.GetState())
}

func TestUpdateTasksBulk_EmptyRequest(t *testing.T) {
	clients, manager, _ := seedOneRun(t)
	defer clients.Close()

	runSrv := createRunServer(manager)

	// Test with nil request
	_, err := runSrv.UpdateTasksBulk(context.Background(), nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "must contain at least one task")

	// Test with empty tasks map
	_, err = runSrv.UpdateTasksBulk(context.Background(), &apiv2.UpdateTasksBulkRequest{
		Tasks: map[string]*apiv2.PipelineTask{},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "must contain at least one task")
}

func TestUpdateTasksBulk_ValidationErrors(t *testing.T) {
	clients, manager, runID := seedOneRun(t)
	defer clients.Close()

	runSrv := createRunServer(manager)

	// Create a task first
	task, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: runID,
		Task: &apiv2.PipelineTask{
			RunId: runID,
			Name:  "test-task",
			State: apiv2.PipelineTask_RUNNING,
		},
	})
	assert.NoError(t, err)

	// Test with mismatched task IDs
	_, err = runSrv.UpdateTasksBulk(context.Background(), &apiv2.UpdateTasksBulkRequest{
		RunId: runID,
		Tasks: map[string]*apiv2.PipelineTask{
			task.GetTaskId(): {
				TaskId: "different-id", // Mismatch!
				RunId:  runID,
				State:  apiv2.PipelineTask_SUCCEEDED,
			},
		},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "does not match")

	// Test that run_id cannot be reassigned on single-task updates.
	_, err = runSrv.UpdateTask(context.Background(), &apiv2.UpdateTaskRequest{
		RunId:  runID,
		TaskId: task.GetTaskId(),
		Task: &apiv2.PipelineTask{
			TaskId: task.GetTaskId(),
			RunId:  "different-run-id",
			State:  apiv2.PipelineTask_SUCCEEDED,
		},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "request body does not match run_id in path parameter")

	// Test that run_id cannot be reassigned on bulk updates.
	_, err = runSrv.UpdateTasksBulk(context.Background(), &apiv2.UpdateTasksBulkRequest{
		RunId: runID,
		Tasks: map[string]*apiv2.PipelineTask{
			task.GetTaskId(): {
				TaskId: task.GetTaskId(),
				RunId:  "different-run-id",
				State:  apiv2.PipelineTask_SUCCEEDED,
			},
		},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "request body does not match run_id in path parameter")

	// Test with artifact updates
	tasksResp, err := runSrv.UpdateTasksBulk(context.Background(), &apiv2.UpdateTasksBulkRequest{
		RunId: runID,
		Tasks: map[string]*apiv2.PipelineTask{
			task.GetTaskId(): {
				TaskId: task.GetTaskId(),
				RunId:  runID,
				State:  apiv2.PipelineTask_SUCCEEDED,
				Outputs: &apiv2.PipelineTask_InputOutputs{
					Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{
						{ArtifactKey: "should-fail"},
					},
				},
			},
		},
	})
	assert.NoError(t, err)
	// Artifact updates should be ignored, these need to be created via Artifacts API.
	assert.Empty(t, tasksResp.GetTasks()[task.GetTaskId()].GetOutputs().GetArtifacts())

	// Test with non-existent task
	_, err = runSrv.UpdateTasksBulk(context.Background(), &apiv2.UpdateTasksBulkRequest{
		RunId: runID,
		Tasks: map[string]*apiv2.PipelineTask{
			"non-existent-task-id": {
				TaskId: "non-existent-task-id",
				RunId:  runID,
				State:  apiv2.PipelineTask_SUCCEEDED,
			},
		},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Failed to get existing task")

	clients2, manager2, firstRunID := seedOneRun(t)
	defer clients2.Close()
	runSrv2 := createRunServer(manager2)
	secondRun, err := manager2.CreateRun(context.Background(), &model.Run{
		DisplayName: "second-run",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(testIRPipeline),
		},
	})
	assert.NoError(t, err)

	firstTask, err := runSrv2.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: firstRunID,
		Task: &apiv2.PipelineTask{
			RunId: firstRunID,
			Name:  "first-run-task",
			State: apiv2.PipelineTask_RUNNING,
		},
	})
	assert.NoError(t, err)
	secondTask, err := runSrv2.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: secondRun.UUID,
		Task: &apiv2.PipelineTask{
			RunId: secondRun.UUID,
			Name:  "second-run-task",
			State: apiv2.PipelineTask_RUNNING,
		},
	})
	assert.NoError(t, err)

	_, err = runSrv2.UpdateTasksBulk(context.Background(), &apiv2.UpdateTasksBulkRequest{
		RunId: firstRunID,
		Tasks: map[string]*apiv2.PipelineTask{
			firstTask.GetTaskId(): {
				TaskId: firstTask.GetTaskId(),
				State:  apiv2.PipelineTask_SUCCEEDED,
			},
			secondTask.GetTaskId(): {
				TaskId: secondTask.GetTaskId(),
				State:  apiv2.PipelineTask_SUCCEEDED,
			},
		},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong to run")
}

func TestUpdateTasksBulk_RejectsCrossRunScopeBeforeForeignAuth(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clients, manager, firstRun := initWithOneTimeRunV2(t)
	defer clients.Close()
	ctx := ctxWithUser()

	secondRun, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:  "second-run",
		ExperimentId: firstRun.ExperimentId,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(testIRPipeline),
		},
	})
	assert.NoError(t, err)

	runSrv := createRunServer(manager)
	firstTask, err := runSrv.CreateTask(ctx, &apiv2.CreateTaskRequest{
		RunId: firstRun.UUID,
		Task: &apiv2.PipelineTask{
			RunId: firstRun.UUID,
			Name:  "first-run-task",
			State: apiv2.PipelineTask_RUNNING,
		},
	})
	assert.NoError(t, err)
	secondTask, err := runSrv.CreateTask(ctx, &apiv2.CreateTaskRequest{
		RunId: secondRun.UUID,
		Task: &apiv2.PipelineTask{
			RunId: secondRun.UUID,
			Name:  "second-run-task",
			State: apiv2.PipelineTask_RUNNING,
		},
	})
	assert.NoError(t, err)

	recorder := &taskRecordingSubjectAccessReviewClient{}
	clients.SubjectAccessReviewClientFake = recorder
	manager = resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	runSrv = createRunServer(manager)

	_, err = runSrv.UpdateTasksBulk(ctx, &apiv2.UpdateTasksBulkRequest{
		RunId: firstRun.UUID,
		Tasks: map[string]*apiv2.PipelineTask{
			firstTask.GetTaskId(): {
				TaskId: firstTask.GetTaskId(),
				State:  apiv2.PipelineTask_SUCCEEDED,
			},
			secondTask.GetTaskId(): {
				TaskId: secondTask.GetTaskId(),
				State:  apiv2.PipelineTask_SUCCEEDED,
			},
		},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong to run")
	assert.NotContains(t, err.Error(), "Failed to authorize task update")
	assert.Len(t, recorder.reviews, 1)
}

func TestListTasks_ByRunAndParentUseGetVerb(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clients, manager, run := initWithOneTimeRunV2(t)
	defer clients.Close()

	taskStore := clients.TaskStore()
	parentTask, err := taskStore.CreateTask(&model.Task{
		Namespace: run.Namespace,
		RunUUID:   run.UUID,
		Name:      "parent-task",
		State:     model.TaskStatus(apiv2.PipelineTask_RUNNING),
	})
	assert.NoError(t, err)

	tests := []struct {
		name         string
		buildRequest func() *apiv2.ListTasksRequest
	}{
		{
			name: "run-id filter",
			buildRequest: func() *apiv2.ListTasksRequest {
				return &apiv2.ListTasksRequest{
					RunId:    run.UUID,
					PageSize: 50,
				}
			},
		},
		{
			name: "parent-id filter",
			buildRequest: func() *apiv2.ListTasksRequest {
				return &apiv2.ListTasksRequest{
					RunId: run.UUID,
					ParentFilter: &apiv2.ListTasksRequest_ParentId{
						ParentId: parentTask.UUID,
					},
					PageSize: 50,
				}
			},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := &taskRecordingSubjectAccessReviewClient{}
			clients.SubjectAccessReviewClientFake = recorder
			manager = resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
			runSrv := createRunServer(manager)

			_, err := runSrv.ListTasks(ctxWithUser(), testCase.buildRequest())
			assert.NoError(t, err)
			if assert.NotNil(t, recorder.lastReview) {
				assert.Equal(t, common.RbacResourceVerbGet, recorder.lastReview.Spec.ResourceAttributes.Verb)
			}
		})
	}
}

func TestListTasks_MutualExclusivity(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clients, manager, runID := seedOneRun(t)
	defer clients.Close()

	runSrv := createRunServer(manager)

	// Create a parent task
	parent, err := runSrv.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: runID,
		Task: &apiv2.PipelineTask{
			RunId: runID,
			Name:  "parent",
		},
	})
	assert.NoError(t, err)

	// Test: No run_id provided - should fail.
	_, err = runSrv.ListTasks(context.Background(), &apiv2.ListTasksRequest{
		PageSize: 50,
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Run ID is required")

	// Test: Providing run_id succeeds
	_, err = runSrv.ListTasks(context.Background(), &apiv2.ListTasksRequest{
		RunId:    runID,
		PageSize: 50,
	})
	assert.NoError(t, err)

	// Test: Providing parent_id without run_id fails
	_, err = runSrv.ListTasks(context.Background(), &apiv2.ListTasksRequest{
		ParentFilter: &apiv2.ListTasksRequest_ParentId{
			ParentId: parent.GetTaskId(),
		},
		PageSize: 50,
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "parent_id filter requires run_id")

	// Test: Providing parent_id with run_id succeeds
	_, err = runSrv.ListTasks(context.Background(), &apiv2.ListTasksRequest{
		RunId: runID,
		ParentFilter: &apiv2.ListTasksRequest_ParentId{
			ParentId: parent.GetTaskId(),
		},
		PageSize: 50,
	})
	assert.NoError(t, err)

}

func TestGetTaskDenialDoesNotHydrateTask(t *testing.T) {
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, false) })
	clients, manager, run := initWithOneTimeRunV2(t)
	defer clients.Close()
	taskID := seedRunningTask(t, manager, run.UUID, "private")
	tasks := &countingTaskStore{TaskStoreInterface: clients.TaskStore()}
	clients.SetTaskStore(tasks)
	clients.SubjectAccessReviewClientFake = &taskAccessReview{deny: true}
	server := createRunServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))
	response, err := server.GetTask(ctxWithUser(), &apiv2.GetTaskRequest{RunId: run.UUID, TaskId: taskID})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Nil(t, response)
	require.Zero(t, tasks.singleCalls)
}

func TestUpdateTasksBulkAvoidsHydratingCommonParent(t *testing.T) {
	clients, original, runID := seedOneRun(t)
	defer clients.Close()
	server := createRunServer(original)
	parent := createRunningTaskForBulkTest(t, server, runID, "parent")
	children := make(map[string]*apiv2.PipelineTask)
	for _, name := range []string{"left", "right"} {
		id := createRunningTaskForBulkTest(t, server, runID, name)
		children[id] = &apiv2.PipelineTask{Name: name, State: apiv2.PipelineTask_SUCCEEDED, ParentTaskId: &parent}
	}

	counts := &countingTaskStore{TaskStoreInterface: clients.TaskStore()}
	clients.SetTaskStore(counts)
	server = createRunServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))
	res, err := server.UpdateTasksBulk(context.Background(), &apiv2.UpdateTasksBulkRequest{RunId: runID, Tasks: children})
	require.NoError(t, err)
	require.Len(t, res.GetTasks(), 2)
	require.Zero(t, counts.singleCalls, "ownership checks should not load task payloads")
	parentReads := 0
	for _, id := range counts.requestedIDs {
		if id == parent {
			parentReads++
		}
	}
	require.Equal(t, 1, parentReads)
}

func TestGetRunDenialDoesNotHydrateTasks(t *testing.T) {
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, false) })
	clients, _, run := initWithOneTimeRunV2(t)
	defer clients.Close()
	runs := &countingRunServerStore{RunStoreInterface: clients.RunStore()}
	clients.SetRunStore(runs)
	clients.SubjectAccessReviewClientFake = &taskAccessReview{deny: true}
	server := createRunServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))
	full := apiv2.GetRunRequest_FULL
	response, err := server.GetRun(ctxWithUser(), &apiv2.GetRunRequest{RunId: run.UUID, View: &full})
	require.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied), "%v", err)
	require.Nil(t, response)
	require.Equal(t, 1, runs.getRunCalls)
	require.Empty(t, runs.hydrateTaskHistory)
}

func TestUpdateTasksBulkSharesUnchangedArtifacts(t *testing.T) {
	clients, manager, runID := seedOneRun(t)
	defer clients.Close()
	srv := createRunServer(manager)
	artifact, err := clients.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "ns1", Name: "model", URI: proto.String("s3://bucket/model"),
		Metadata: model.JSONData{"note": strings.Repeat("x", 16<<10)},
	})
	require.NoError(t, err)
	updates := make(map[string]*apiv2.PipelineTask)
	for _, name := range []string{"left", "right"} {
		id := createRunningTaskForBulkTest(t, srv, runID, name)
		_, err := clients.ArtifactTaskStore().CreateArtifactTask(&model.ArtifactTask{
			ArtifactID: artifact.UUID, TaskID: id, RunUUID: runID, ArtifactKey: name, Type: model.IOType(apiv2.IOType_COMPONENT_INPUT),
		})
		require.NoError(t, err)
		updates[id] = &apiv2.PipelineTask{Name: name, State: apiv2.PipelineTask_SUCCEEDED}
	}
	response, err := srv.UpdateTasksBulk(context.Background(), &apiv2.UpdateTasksBulkRequest{RunId: runID, Tasks: updates})
	require.NoError(t, err)
	require.Len(t, response.Tasks, len(updates))
	var first *apiv2.Artifact
	for id, update := range updates {
		links := response.Tasks[id].GetInputs().GetArtifacts()
		require.Len(t, links, 1)
		require.Equal(t, update.Name, links[0].ArtifactKey)
		require.Len(t, links[0].Artifacts, 1)
		value := links[0].Artifacts[0]
		require.Equal(t, artifact.UUID, value.ArtifactId)
		require.Equal(t, artifact.Metadata["note"], value.Metadata["note"].GetStringValue())
		if first == nil {
			first = value
		}
		require.Same(t, first, value, "retain one copy of unchanged metadata across task updates")
	}
	wire, err := proto.Marshal(response)
	require.NoError(t, err)
	var decoded apiv2.UpdateTasksBulkResponse
	require.NoError(t, proto.Unmarshal(wire, &decoded))
	require.True(t, proto.Equal(response, &decoded))
}

func TestBulkArtifactSnapshots(t *testing.T) {
	artifactsByID := make(map[string]*apiv2.Artifact)
	convert := func(id, note string) *apiv2.Artifact {
		t.Helper()
		cache := newTaskArtifactCache(artifactsByID)
		artifact, err := cache.linkedArtifact(&model.Artifact{UUID: id, Metadata: model.JSONData{"note": note}})
		require.NoError(t, err)
		return artifact
	}
	first := convert("shared", "initial")
	require.Same(t, first, convert("shared", "initial"))
	changed := convert("shared", "updated")
	require.NotSame(t, first, changed)
	require.Equal(t, "initial", first.Metadata["note"].GetStringValue())
	require.Equal(t, "updated", changed.Metadata["note"].GetStringValue())
	require.Same(t, changed, convert("shared", "updated"))
	require.NotSame(t, changed, convert("other", "updated"))
}
