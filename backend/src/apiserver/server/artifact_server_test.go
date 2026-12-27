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
	"strconv"
	"strings"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	runid1 = "123e4567-e89b-12d3-a456-426655440001"
)

func createArtifactServer(resourceManager *resource.ResourceManager) *ArtifactServer {
	return NewArtifactServer(resourceManager)
}

// ctxWithUser returns a context with a fake user identity header so that
// authorization in multi-user mode passes in tests.
func ctxWithUser() context.Context {
	header := common.GetKubeflowUserIDHeader()
	prefix := common.GetKubeflowUserIDPrefix()
	// Typical header value is like: "accounts.google.com:alice@example.com"
	val := prefix + "test-user@example.com"
	md := metadata.New(map[string]string{header: val})
	return metadata.NewIncomingContext(context.Background(), md)
}

func strPTR(s string) *string {
	return &s
}

type countingSubjectAccessReviewClient struct {
	count int
}

func (c *countingSubjectAccessReviewClient) Create(_ context.Context, _ *authzv1.SubjectAccessReview, _ metav1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	c.count++
	return &authzv1.SubjectAccessReview{
		Status: authzv1.SubjectAccessReviewStatus{
			Allowed: true,
		},
	}, nil
}

type selectiveSubjectAccessReviewClient struct{}

func (c *selectiveSubjectAccessReviewClient) Create(_ context.Context, review *authzv1.SubjectAccessReview, _ metav1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	allowed := review.Spec.ResourceAttributes == nil ||
		review.Spec.ResourceAttributes.Resource != common.RbacResourceTypeRuns ||
		review.Spec.ResourceAttributes.Verb != common.RbacResourceVerbUpdate
	return &authzv1.SubjectAccessReview{
		Status: authzv1.SubjectAccessReviewStatus{
			Allowed: allowed,
		},
	}, nil
}

func TestArtifactServer_CreateArtifact_MultiUserCreateAndGet_Succeeds(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Create run
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "test-run",
		DisplayName:  "test-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	assert.NoError(t, err)

	// Create task for the run
	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "test-task",
		State:     1,
	})
	assert.NoError(t, err)

	req := &apiv2.CreateArtifactRequest{
		RunId:       runid1,
		TaskId:      task.UUID,
		ProducerKey: "producer-key",
		Artifact: &apiv2.Artifact{
			Namespace:   "ns1",
			Type:        apiv2.Artifact_Model,
			Uri:         strPTR("gs://b/f"),
			Name:        "a1",
			Description: "desc1",
		}}
	created, err := s.CreateArtifact(ctxWithUser(), req)
	assert.NoError(t, err)
	assert.NotEmpty(t, created.GetArtifactId())
	assert.Equal(t, "ns1", created.GetNamespace())
	assert.Equal(t, apiv2.Artifact_Model, created.GetType())
	assert.Equal(t, "gs://b/f", created.GetUri())
	assert.Equal(t, "a1", created.GetName())
	assert.Equal(t, "desc1", created.GetDescription())

	// Creating an artifact should create an artifact task
	// Fetch the artifact task
	artifactTasks, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{
		TaskIds:  []string{task.UUID},
		PageSize: 10,
	})
	assert.NoError(t, err)
	assert.Equal(t, int32(1), artifactTasks.GetTotalSize())
	assert.Equal(t, 1, len(artifactTasks.GetArtifactTasks()))

	at := artifactTasks.GetArtifactTasks()[0]
	assert.Equal(t, created.GetArtifactId(), at.GetArtifactId())
	assert.Equal(t, task.UUID, at.GetTaskId())
	assert.Equal(t, apiv2.IOType_OUTPUT, at.GetType())
	assert.NotNil(t, at.GetProducer())
	assert.Equal(t, task.Name, at.GetProducer().GetTaskName())
	assert.Equal(t, "producer-key", at.GetKey())

}

func TestArtifactServer_CreateArtifact_WithIterationIndex(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Create run
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "iteration-run",
		DisplayName:  "iteration-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	assert.NoError(t, err)

	// Create task for the run
	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "iteration-task",
		State:     1,
	})
	assert.NoError(t, err)

	// Create artifact with iteration_index
	iterationIndex := int64(5)
	req := &apiv2.CreateArtifactRequest{
		RunId:          runid1,
		TaskId:         task.UUID,
		ProducerKey:    "output-artifact",
		IterationIndex: &iterationIndex,
		Artifact: &apiv2.Artifact{
			Namespace:   "ns1",
			Type:        apiv2.Artifact_Dataset,
			Uri:         strPTR("gs://bucket/iteration-5/data"),
			Name:        "iteration-dataset",
			Description: "Dataset from iteration 5",
		}}
	created, err := s.CreateArtifact(ctxWithUser(), req)
	assert.NoError(t, err)
	assert.NotEmpty(t, created.GetArtifactId())
	assert.Equal(t, "ns1", created.GetNamespace())
	assert.Equal(t, apiv2.Artifact_Dataset, created.GetType())
	assert.Equal(t, "iteration-dataset", created.GetName())

	// Verify the artifact task was created with iteration in producer
	artifactTasks, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{
		TaskIds:  []string{task.UUID},
		PageSize: 10,
	})
	assert.NoError(t, err)
	assert.Equal(t, int32(1), artifactTasks.GetTotalSize())
	assert.Equal(t, 1, len(artifactTasks.GetArtifactTasks()))

	at := artifactTasks.GetArtifactTasks()[0]
	assert.Equal(t, created.GetArtifactId(), at.GetArtifactId())
	assert.Equal(t, task.UUID, at.GetTaskId())
	assert.Equal(t, apiv2.IOType_ITERATOR_OUTPUT, at.GetType())
	assert.Equal(t, "output-artifact", at.GetKey())
	assert.NotNil(t, at.GetProducer())
	assert.Equal(t, task.Name, at.GetProducer().GetTaskName())
	// Verify iteration was set
	assert.NotNil(t, at.GetProducer().Iteration)
	assert.Equal(t, int64(5), *at.GetProducer().Iteration)
}

func TestArtifactServer_CreateArtifact_RejectsReuseIfExistsWithOperationID(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(
		clientManager,
		&resource.ResourceManagerOptions{CollectMetrics: false},
	)
	s := createArtifactServer(resourceManager)

	// Create run.
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "reuse-operation-run",
		DisplayName:  "reuse-operation-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	// Create task for the run.
	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "reuse-operation-task",
		State:     1,
	})
	require.NoError(t, err)

	req := &apiv2.CreateArtifactRequest{
		RunId:         runid1,
		TaskId:        task.UUID,
		ProducerKey:   "reuse-output",
		ReuseIfExists: true,
		OperationId:   "operation-123",
		Artifact: &apiv2.Artifact{
			Namespace:   "ns1",
			Type:        apiv2.Artifact_Dataset,
			Uri:         strPTR("gs://bucket/reuse-operation/data"),
			Name:        "reuse-operation-dataset",
			Description: "Artifact for reuse_if_exists and operation_id validation",
		},
	}

	_, err = s.CreateArtifact(ctxWithUser(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reuse_if_exists cannot be combined with operation_id")
}

func TestArtifactServer_CreateArtifact_PreservesLegacyRetryGenerationBehavior(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() {
		viper.Set(common.MultiUserMode, "false")
	})

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(
		clientManager,
		&resource.ResourceManagerOptions{CollectMetrics: false},
	)
	s := createArtifactServer(resourceManager)

	runID := "retry-generation-run"

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runID,
		K8SName:      "retry-generation-run",
		DisplayName:  "retry-generation-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runID,
		Name:      "retry-generation-task",
		State:     1,
	})
	require.NoError(t, err)

	request := &apiv2.CreateArtifactRequest{
		RunId:       runID,
		TaskId:      task.UUID,
		ProducerKey: "output",
		Artifact: &apiv2.Artifact{
			Namespace: "ns1",
			Type:      apiv2.Artifact_Artifact,
			Uri:       strPTR("gs://bucket/output"),
			Name:      "output",
		},
	}

	first, err := s.CreateArtifact(context.Background(), request)
	require.NoError(t, err)
	require.NotNil(t, first)

	require.NotEmpty(t, first.GetArtifactId())

	// Change the persisted retry generation to simulate a new attempt.
	run, err := clientManager.RunStore().GetRun(runID, false)
	require.NoError(t, err)
	require.Equal(t, int64(0), run.RetryGeneration)

	// Move the run to a terminal state so it can be claimed for retry.
	run.State = model.RuntimeStateSucceeded
	require.NoError(t, clientManager.RunStore().UpdateRun(run))

	// Use the real retry-claim path. This advances RetryGeneration to 1.
	_, _, _, newGeneration, err :=
		clientManager.RunStore().ClaimRunForRetry(runID, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), newGeneration)

	// Same artifact request, but now the authoritative attempt identity
	// is RetryGeneration = 1, so this must create a different artifact.
	second, err := s.CreateArtifact(context.Background(), request)
	require.NoError(t, err)
	require.NotNil(t, second)

	require.NotEmpty(t, second.GetArtifactId())
	require.NotEqual(t, first.GetArtifactId(), second.GetArtifactId())
}

// Covers the window between the retry claim and retry cleanup: the link still
// exists, so the replay returns the original result.
func TestArtifactServer_CreateArtifact_ReplayBeforeRetryCleanupReturnsOriginal(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() {
		viper.Set(common.MultiUserMode, "false")
	})

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(
		clientManager,
		&resource.ResourceManagerOptions{CollectMetrics: false},
	)
	s := createArtifactServer(resourceManager)

	runID := "retry-generation-run"

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runID,
		K8SName:      "retry-generation-run",
		DisplayName:  "retry-generation-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runID,
		Name:      "retry-generation-task",
		State:     1,
	})
	require.NoError(t, err)

	request := &apiv2.CreateArtifactRequest{
		RunId:       runID,
		TaskId:      task.UUID,
		ProducerKey: "output",
		OperationId: "operation-1",
		Artifact: &apiv2.Artifact{
			Namespace: "ns1",
			Type:      apiv2.Artifact_Artifact,
			Uri:       strPTR("gs://bucket/output"),
			Name:      "output",
		},
	}

	first, err := s.CreateArtifact(context.Background(), request)
	require.NoError(t, err)
	require.NotNil(t, first)

	require.NotEmpty(t, first.GetArtifactId())

	firstArtifactID := first.GetArtifactId()

	run, err := clientManager.RunStore().GetRun(runID, false)
	require.NoError(t, err)
	require.Equal(t, int64(0), run.RetryGeneration)

	// Move the run to a terminal state so it can be claimed for retry.
	run.State = model.RuntimeStateSucceeded
	require.NoError(t, clientManager.RunStore().UpdateRun(run))

	// Use the real retry-claim path. This advances RetryGeneration to 1.
	_, _, _, newGeneration, err :=
		clientManager.RunStore().ClaimRunForRetry(runID, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), newGeneration)

	// Replay the same logical write after the run's retry generation advances.
	// The caller-supplied operation ID must preserve the original artifact.
	replayed, err := s.CreateArtifact(context.Background(), request)
	require.NoError(t, err)
	require.NotNil(t, replayed)
	require.Equal(t, firstArtifactID, replayed.GetArtifactId())

	// A different operation ID represents a distinct logical write.
	request.OperationId = "operation-2"

	distinct, err := s.CreateArtifact(context.Background(), request)
	require.NoError(t, err)
	require.NotNil(t, distinct)
	require.NotEmpty(t, distinct.GetArtifactId())
	require.NotEqual(t, firstArtifactID, distinct.GetArtifactId())
}

func TestArtifactServer_ReplayAfterRetryCleanupFailsPrecondition(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() {
		viper.Set(common.MultiUserMode, "false")
	})

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(
		clientManager,
		&resource.ResourceManagerOptions{CollectMetrics: false},
	)
	s := createArtifactServer(resourceManager)

	runID := "retry-cleanup-run"
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runID,
		K8SName:      runID,
		DisplayName:  runID,
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateFailed,
		},
	})
	require.NoError(t, err)
	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runID,
		Name:      "retry-cleanup-task",
		State:     1,
	})
	require.NoError(t, err)

	newRequest := func(operationID, name string) *apiv2.CreateArtifactRequest {
		return &apiv2.CreateArtifactRequest{
			RunId:       runID,
			TaskId:      task.UUID,
			ProducerKey: name,
			OperationId: operationID,
			Artifact: &apiv2.Artifact{
				Namespace: "ns1",
				Type:      apiv2.Artifact_Artifact,
				Uri:       strPTR("gs://bucket/" + name),
				Name:      name,
			},
		}
	}
	staleRequest := newRequest("operation-1", "output")
	_, err = s.CreateArtifact(context.Background(), staleRequest)
	require.NoError(t, err)

	// Same storage steps RetryRun performs: claim, then reset the task attempt.
	_, _, _, generation, err := clientManager.RunStore().ClaimRunForRetry(runID, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), generation)
	require.NoError(t, clientManager.TaskStore().ResetTasksForRetry(runID, generation, []string{task.UUID}))

	_, err = s.CreateArtifact(context.Background(), staleRequest)
	require.Error(t, err)
	require.IsType(t, &util.UserError{}, err)
	assert.Equal(t, codes.FailedPrecondition, err.(*util.UserError).ExternalStatusCode())

	_, err = s.CreateArtifactsBulk(context.Background(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{newRequest("operation-2", "fresh-output"), staleRequest},
	})
	require.Error(t, err)
	require.IsType(t, &util.UserError{}, err)
	assert.Equal(t, codes.FailedPrecondition, err.(*util.UserError).ExternalStatusCode())

	artifactTasks, err := s.ListArtifactTasks(context.Background(), &apiv2.ListArtifactTasksRequest{
		TaskIds:  []string{task.UUID},
		PageSize: 10,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), artifactTasks.GetTotalSize(), "no stale or partially committed links")
}

func TestArtifactServer_CreateArtifact_RejectsNamespaceMismatch(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "namespace-mismatch-run",
		DisplayName:  "namespace-mismatch-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "namespace-mismatch-task",
		State:     1,
	})
	require.NoError(t, err)

	_, err = s.CreateArtifact(ctxWithUser(), &apiv2.CreateArtifactRequest{
		RunId:       runid1,
		TaskId:      task.UUID,
		ProducerKey: "producer-key",
		Artifact: &apiv2.Artifact{
			Namespace: "ns2",
			Type:      apiv2.Artifact_Model,
			Name:      "mismatched-artifact",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be in the same namespace")
	assert.NotContains(t, util.ToRpcStatus(err).String(), "ns1", "do not reveal the stored namespace")
}

func TestExactURIEqualsFilter(t *testing.T) {
	uri, ok := exactURIEqualsFilter(`{"predicates":[{"key":"uri","operation":"EQUALS","stringValue":"s3://bucket/a"}]}`)
	require.True(t, ok)
	assert.Equal(t, "s3://bucket/a", uri)

	_, ok = exactURIEqualsFilter("")
	assert.False(t, ok)

	_, ok = exactURIEqualsFilter(`{"predicates":[{"key":"name","operation":"EQUALS","stringValue":"a"}]}`)
	assert.False(t, ok)

	_, ok = exactURIEqualsFilter(`{"predicates":[{"key":"uri","operation":"EQUALS","stringValue":"s3://a"},{"key":"name","operation":"EQUALS","stringValue":"n"}]}`)
	assert.False(t, ok)
}

func TestArtifactServer_ListArtifacts_HappyPath(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Create required run and task for artifact creation
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "list-run",
		DisplayName:  "list-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails:   model.RunDetails{CreatedAtInSec: 1, ScheduledAtInSec: 1, State: model.RuntimeStateRunning},
	})
	assert.NoError(t, err)
	listTask, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "t-list",
		State:     1,
	})
	assert.NoError(t, err)
	_, err = s.CreateArtifact(ctxWithUser(),
		&apiv2.CreateArtifactRequest{
			RunId:       runid1,
			TaskId:      listTask.UUID,
			ProducerKey: "producer-key",
			Artifact: &apiv2.Artifact{
				Namespace:   "ns1",
				Type:        apiv2.Artifact_Model,
				Uri:         strPTR("gs://b/f"),
				Name:        "a1",
				Description: "desc-list",
			},
		},
	)
	require.NoError(t, err)
	listResp, err := s.ListArtifacts(ctxWithUser(), &apiv2.ListArtifactRequest{
		Namespace: "ns1",
		PageSize:  10,
	})
	assert.NoError(t, err)
	assert.GreaterOrEqual(t, int(listResp.GetTotalSize()), 1)
	assert.GreaterOrEqual(t, len(listResp.GetArtifacts()), 1)
}

func TestArtifactServer_GetArtifact_Errors(t *testing.T) {
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Missing ID
	_, err := s.GetArtifact(context.Background(), &apiv2.GetArtifactRequest{ArtifactId: ""})
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())

	// Non-existent
	_, err = s.GetArtifact(context.Background(), &apiv2.GetArtifactRequest{ArtifactId: "does-not-exist"})
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
}

func TestArtifactServer_Authorization_MultiUser(t *testing.T) {
	// Turn on MU mode by setting viper flag
	// Note: IsMultiUserMode() reads from viper, so configure it here
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	// In MU, Create should preserve namespace; and List with empty namespace should fail
	s := createArtifactServer(resourceManager)

	// By default FakeResourceManager authorizes everything in MU, unless namespace is empty
	// ListArtifacts with empty namespace should fail in MU
	_, err := s.ListArtifacts(ctxWithUser(), &apiv2.ListArtifactRequest{Namespace: ""})
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
}

func TestArtifactServer_SingleUserNamespaceEmpty(t *testing.T) {
	// Ensure single-user mode
	viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Even if request carries a namespace, in single-user mode it should be cleared/empty in stored artifact
	// Create run and task required by CreateArtifact
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         "single-run",
		K8SName:      "single-run",
		DisplayName:  "single-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails:   model.RunDetails{CreatedAtInSec: 1, ScheduledAtInSec: 1, State: model.RuntimeStateRunning},
	})
	assert.NoError(t, err)
	singleTask, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "single-run",
		Name:      "t-single",
		State:     1,
	})
	assert.NoError(t, err)
	created, err := s.CreateArtifact(context.Background(), &apiv2.CreateArtifactRequest{
		RunId:       "single-run",
		TaskId:      singleTask.UUID,
		ProducerKey: "producer-key",
		Artifact: &apiv2.Artifact{
			Namespace:   "ns1",
			Type:        apiv2.Artifact_Artifact,
			Uri:         strPTR("u"),
			Name:        "a",
			Description: "single-desc",
		},
	})
	assert.NoError(t, err)
	assert.Equal(t, "", created.GetNamespace())

	// Get artifact and verify it matches
	fetched, err := s.GetArtifact(context.Background(), &apiv2.GetArtifactRequest{
		ArtifactId: created.GetArtifactId(),
	})
	assert.NoError(t, err)
	assert.Equal(t, "", fetched.GetNamespace())
	assert.Equal(t, apiv2.Artifact_Artifact, fetched.GetType())
	assert.Equal(t, "u", fetched.GetUri())
	assert.Equal(t, "a", fetched.GetName())
	assert.Equal(t, "single-desc", fetched.GetDescription())
}

const (
	serverRunID1 = "run-1"
	serverRunID2 = "run-2"
)

// seedArtifactTasks sets up two runs, two tasks, two artifacts and three links.
// Returns server, clientManager, entities.
func seedArtifactTasks(t *testing.T) (*ArtifactServer, *resource.FakeClientManager, *model.Task, *model.Task, *model.Artifact, *model.Artifact) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Runs
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         serverRunID1,
		ExperimentId: "",
		K8SName:      "r1",
		DisplayName:  "r1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	assert.NoError(t, err)
	_, err = clientManager.RunStore().CreateRun(&model.Run{
		UUID:         serverRunID2,
		ExperimentId: "",
		K8SName:      "r2",
		DisplayName:  "r2",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   2,
			ScheduledAtInSec: 2,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	// Tasks
	t1, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   serverRunID1,
		Name:      "t1",
		State:     1,
	})
	assert.NoError(t, err)
	t2, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   serverRunID2,
		Name:      "t2",
		State:     1,
	})
	assert.NoError(t, err)

	// Artifacts
	art1, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace:   "ns1",
		Type:        model.ArtifactType(apiv2.Artifact_Artifact),
		URI:         strPTR("u"),
		Name:        "a1",
		Description: "d1",
	})
	assert.NoError(t, err)
	art2, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace:   "ns1",
		Type:        model.ArtifactType(apiv2.Artifact_Artifact),
		URI:         strPTR("u2"),
		Name:        "a2",
		Description: "d2",
	})
	assert.NoError(t, err)

	// Links
	_, err = s.CreateArtifactTask(ctxWithUser(), &apiv2.CreateArtifactTaskRequest{
		ArtifactTask: &apiv2.ArtifactTask{
			ArtifactId: art1.UUID,
			TaskId:     t1.UUID,
			RunId:      serverRunID1,
			Type:       apiv2.IOType_COMPONENT_INPUT,
			Producer: &apiv2.IOProducer{
				TaskName: "t1",
			},
			Key: "in1",
		},
	})
	assert.NoError(t, err)
	_, err = s.CreateArtifactTask(ctxWithUser(), &apiv2.CreateArtifactTaskRequest{
		ArtifactTask: &apiv2.ArtifactTask{
			ArtifactId: art2.UUID,
			TaskId:     t1.UUID,
			RunId:      serverRunID1,
			Type:       apiv2.IOType_OUTPUT,
			Producer: &apiv2.IOProducer{
				TaskName: "t1",
			},
			Key: "out1",
		},
	})
	assert.NoError(t, err)
	_, err = s.CreateArtifactTask(ctxWithUser(), &apiv2.CreateArtifactTaskRequest{
		ArtifactTask: &apiv2.ArtifactTask{
			ArtifactId: art2.UUID,
			TaskId:     t2.UUID,
			RunId:      serverRunID2,
			Type:       apiv2.IOType_COMPONENT_INPUT,
			Producer: &apiv2.IOProducer{
				TaskName: "t2",
			},
			Key: "in2",
		},
	})
	assert.NoError(t, err)

	return s, clientManager, t1, t2, art1, art2
}

func TestArtifactServer_ListArtifactTasks_FilterByTaskIds(t *testing.T) {
	s, _, t1, _, _, _ := seedArtifactTasks(t)
	resp, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{TaskIds: []string{t1.UUID}, PageSize: 50})
	assert.NoError(t, err)
	assert.Equal(t, int32(2), resp.GetTotalSize())
	assert.Equal(t, 2, len(resp.GetArtifactTasks()))
	// Ensure key values are present
	keys := []string{resp.GetArtifactTasks()[0].GetKey(), resp.GetArtifactTasks()[1].GetKey()}
	assert.Contains(t, keys, "in1")
	assert.Contains(t, keys, "out1")
	assert.Empty(t, resp.GetNextPageToken())
}

func TestArtifactServer_ListArtifactTasks_FilterByArtifactIds(t *testing.T) {
	s, _, _, _, _, art2 := seedArtifactTasks(t)
	resp, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{ArtifactIds: []string{art2.UUID}, PageSize: 50})
	assert.NoError(t, err)
	assert.Equal(t, int32(2), resp.GetTotalSize())
	assert.Equal(t, 2, len(resp.GetArtifactTasks()))
	// Ensure key values are as expected for art2 links
	keys := []string{resp.GetArtifactTasks()[0].GetKey(), resp.GetArtifactTasks()[1].GetKey()}
	assert.Contains(t, keys, "out1")
	assert.Contains(t, keys, "in2")
}

func TestArtifactServer_ListArtifactTasks_FilterByRunIds(t *testing.T) {
	s, _, _, t2, _, art2 := seedArtifactTasks(t)
	resp, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{RunIds: []string{serverRunID2}, PageSize: 50})
	assert.NoError(t, err)
	assert.Equal(t, int32(1), resp.GetTotalSize())
	assert.Equal(t, 1, len(resp.GetArtifactTasks()))
	at := resp.GetArtifactTasks()[0]
	assert.Equal(t, art2.UUID, at.GetArtifactId())
	assert.Equal(t, t2.UUID, at.GetTaskId())
	assert.Equal(t, "in2", at.GetKey())
}

func TestArtifactServer_ListArtifactTasks_ErrorWhenNoFilters(t *testing.T) {
	s, _, _, _, _, _ := seedArtifactTasks(t)
	_, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{PageSize: 2})
	assert.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
}

type countingArtifactTaskStore struct {
	inner     storage.ArtifactTaskStoreInterface
	listCalls int
}

func (s *countingArtifactTaskStore) CreateArtifactTask(artifactTask *model.ArtifactTask) (*model.ArtifactTask, error) {
	return s.inner.CreateArtifactTask(artifactTask)
}

func (s *countingArtifactTaskStore) CreateArtifactTasks(artifactTasks []*model.ArtifactTask) ([]*model.ArtifactTask, error) {
	return s.inner.CreateArtifactTasks(artifactTasks)
}

func (s *countingArtifactTaskStore) GetArtifactTask(id string) (*model.ArtifactTask, error) {
	return s.inner.GetArtifactTask(id)
}

func (s *countingArtifactTaskStore) ListArtifactTasks(filterContexts []*model.FilterContext, ioType *model.IOType, opts *list.Options) ([]*model.ArtifactTask, int, string, error) {
	s.listCalls++
	return s.inner.ListArtifactTasks(filterContexts, ioType, opts)
}

func TestArtifactServer_ListArtifactTasks_RejectsEmptyRunIDs(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	countingStore := &countingArtifactTaskStore{inner: clientManager.ArtifactTaskStore()}
	clientManager.SetArtifactTaskStore(countingStore)
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	_, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{
		RunIds:   []string{""},
		PageSize: 10,
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "run_ids must not contain empty values")
	assert.Equal(t, 0, countingStore.listCalls, "empty run_ids must not reach artifact-task storage")
}

func TestArtifactServer_ListArtifactTasks_Pagination_TaskIds(t *testing.T) {
	s, _, t1, _, _, _ := seedArtifactTasks(t)
	page1, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{TaskIds: []string{t1.UUID}, PageSize: 1})
	assert.NoError(t, err)
	assert.Equal(t, int32(2), page1.GetTotalSize())
	assert.Equal(t, 1, len(page1.GetArtifactTasks()))
	assert.NotEmpty(t, page1.GetNextPageToken())

	page2, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{TaskIds: []string{t1.UUID}, PageToken: page1.GetNextPageToken(), PageSize: 1})
	assert.NoError(t, err)
	assert.Equal(t, int32(2), page2.GetTotalSize())
	assert.Equal(t, 1, len(page2.GetArtifactTasks()))
	assert.Empty(t, page2.GetNextPageToken())

	id1 := page1.GetArtifactTasks()[0].GetId()
	id2 := page2.GetArtifactTasks()[0].GetId()
	assert.NotEqual(t, id1, id2)
}

func TestArtifactServer_CreateArtifactTask_RejectsRunIDMismatch(t *testing.T) {
	s, clientManager, t1, _, art1, _ := seedArtifactTasks(t)
	defer clientManager.Close()

	_, err := s.CreateArtifactTask(ctxWithUser(), &apiv2.CreateArtifactTaskRequest{
		ArtifactTask: &apiv2.ArtifactTask{
			ArtifactId: art1.UUID,
			TaskId:     t1.UUID,
			RunId:      serverRunID2,
			Type:       apiv2.IOType_COMPONENT_INPUT,
			Producer: &apiv2.IOProducer{
				TaskName: "t1",
			},
			Key: "bad-run",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "run_id must match")
}

func TestArtifactServer_CreateArtifactTask_RejectsEmptyArtifactNamespace(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "empty-art-ns-run",
		DisplayName:  "empty-art-ns-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "empty-art-ns-task",
		State:     1,
	})
	require.NoError(t, err)

	artifact, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		Name:      "empty-ns-artifact",
	})
	require.NoError(t, err)

	_, err = s.CreateArtifactTask(ctxWithUser(), &apiv2.CreateArtifactTaskRequest{
		ArtifactTask: &apiv2.ArtifactTask{
			ArtifactId: artifact.UUID,
			TaskId:     task.UUID,
			RunId:      runid1,
			Type:       apiv2.IOType_OUTPUT,
			Producer:   &apiv2.IOProducer{TaskName: task.Name},
			Key:        "model",
		},
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "must be in the same namespace")
}

func TestArtifactServer_CreateArtifactTask_RejectsEmptyTaskNamespace(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "empty-task-ns-run",
		DisplayName:  "empty-task-ns-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "",
		RunUUID:   runid1,
		Name:      "empty-task-ns-task",
		State:     1,
	})
	require.NoError(t, err)

	artifact, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		Name:      "ns1-artifact",
	})
	require.NoError(t, err)

	_, err = s.CreateArtifactTask(ctxWithUser(), &apiv2.CreateArtifactTaskRequest{
		ArtifactTask: &apiv2.ArtifactTask{
			ArtifactId: artifact.UUID,
			TaskId:     task.UUID,
			RunId:      runid1,
			Type:       apiv2.IOType_OUTPUT,
			Producer:   &apiv2.IOProducer{TaskName: task.Name},
			Key:        "model",
		},
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "must be in the same namespace")
}

func TestArtifactServer_CreateArtifactTasksBulk_RejectsEmptyArtifactNamespace(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "bulk-empty-art-ns-run",
		DisplayName:  "bulk-empty-art-ns-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "bulk-empty-art-ns-task",
		State:     1,
	})
	require.NoError(t, err)

	artifact, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		Name:      "bulk-empty-ns-artifact",
	})
	require.NoError(t, err)

	_, err = s.CreateArtifactTasksBulk(ctxWithUser(), &apiv2.CreateArtifactTasksBulkRequest{
		ArtifactTasks: []*apiv2.ArtifactTask{
			{
				ArtifactId: artifact.UUID,
				TaskId:     task.UUID,
				RunId:      runid1,
				Type:       apiv2.IOType_OUTPUT,
				Producer:   &apiv2.IOProducer{TaskName: task.Name},
				Key:        "model",
			},
		},
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "must be in the same namespace")
}

func TestArtifactServer_CreateArtifactTask_RequiresRunUpdateAuthorization(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer clientManager.Close()
	artifacts := &countingArtifactStore{ArtifactStoreInterface: clientManager.ArtifactStore()}
	clientManager.SetArtifactStore(artifacts)
	clientManager.SubjectAccessReviewClientFake = &selectiveSubjectAccessReviewClient{}
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "authz-run",
		DisplayName:  "authz-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "authz-task",
		State:     1,
	})
	require.NoError(t, err)

	artifact, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		Name:      "authz-artifact",
	})
	require.NoError(t, err)

	_, err = s.CreateArtifactTask(ctxWithUser(), &apiv2.CreateArtifactTaskRequest{
		ArtifactTask: &apiv2.ArtifactTask{
			ArtifactId: artifact.UUID,
			TaskId:     task.UUID,
			RunId:      runid1,
			Type:       apiv2.IOType_OUTPUT,
			Producer:   &apiv2.IOProducer{TaskName: task.Name},
			Key:        "model",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Failed to authorize the request")
	assert.Zero(t, artifacts.singleCalls)
}

func TestArtifactServer_CreateArtifactTasksBulk_Success(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Create a run
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         serverRunID1,
		K8SName:      "bulk-run",
		DisplayName:  "bulk-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	assert.NoError(t, err)

	// Create tasks
	t1, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   serverRunID1,
		Name:      "task1",
		State:     1,
	})
	assert.NoError(t, err)

	t2, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   serverRunID1,
		Name:      "task2",
		State:     1,
	})
	assert.NoError(t, err)

	// Create artifacts
	art1, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("uri1"),
		Name:      "artifact1",
	})
	assert.NoError(t, err)

	art2, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("uri2"),
		Name:      "artifact2",
	})
	assert.NoError(t, err)

	// Create bulk artifact tasks
	req := &apiv2.CreateArtifactTasksBulkRequest{
		ArtifactTasks: []*apiv2.ArtifactTask{
			{
				ArtifactId: art1.UUID,
				TaskId:     t1.UUID,
				RunId:      serverRunID1,
				Type:       apiv2.IOType_COMPONENT_INPUT,
				Producer: &apiv2.IOProducer{
					TaskName: "task1",
				},
				Key: "input1",
			},
			{
				ArtifactId: art2.UUID,
				TaskId:     t1.UUID,
				RunId:      serverRunID1,
				Type:       apiv2.IOType_OUTPUT,
				Producer: &apiv2.IOProducer{
					TaskName: "task1",
				},
				Key: "output1",
			},
			{
				ArtifactId: art2.UUID,
				TaskId:     t2.UUID,
				RunId:      serverRunID1,
				Type:       apiv2.IOType_COMPONENT_INPUT,
				Producer: &apiv2.IOProducer{
					TaskName: "task2",
				},
				Key: "input2",
			},
		},
	}

	resp, err := s.CreateArtifactTasksBulk(ctxWithUser(), req)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, 3, len(resp.GetArtifactTasks()))

	// Verify all artifact tasks were created
	for i, at := range resp.GetArtifactTasks() {
		assert.NotEmpty(t, at.GetId())
		assert.Equal(t, req.ArtifactTasks[i].GetArtifactId(), at.GetArtifactId())
		assert.Equal(t, req.ArtifactTasks[i].GetTaskId(), at.GetTaskId())
		assert.Equal(t, req.ArtifactTasks[i].GetRunId(), at.GetRunId())
		assert.Equal(t, req.ArtifactTasks[i].GetType(), at.GetType())
		assert.Equal(t, req.ArtifactTasks[i].GetKey(), at.GetKey())
		assert.Equal(t, req.ArtifactTasks[i].GetProducer().GetTaskName(), at.GetProducer().GetTaskName())
	}

	// Verify they can be listed
	listResp, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{
		TaskIds:  []string{t1.UUID},
		PageSize: 10,
	})
	assert.NoError(t, err)
	assert.Equal(t, int32(2), listResp.GetTotalSize())
}

func artifactTaskLinks(task *model.Task, artifact *model.Artifact, count int) []*apiv2.ArtifactTask {
	links := make([]*apiv2.ArtifactTask, count)
	for i := range links {
		links[i] = &apiv2.ArtifactTask{
			TaskId: task.UUID, RunId: task.RunUUID, ArtifactId: artifact.UUID,
			Type: apiv2.IOType_COMPONENT_INPUT, Producer: &apiv2.IOProducer{TaskName: task.Name},
			Key: "input-" + strconv.Itoa(i),
		}
	}
	return links
}

func TestArtifactServer_CreateArtifactTasksBulk_UsesOwnershipSummaries(t *testing.T) {
	_, clients, task, _, artifact, _ := seedArtifactTasks(t)
	defer clients.Close()
	tasks := &countingTaskStore{TaskStoreInterface: clients.TaskStore()}
	artifacts := &countingArtifactStore{ArtifactStoreInterface: clients.ArtifactStore()}
	runs := &countingRunServerStore{RunStoreInterface: clients.RunStore()}
	clients.SetTaskStore(tasks)
	clients.SetArtifactStore(artifacts)
	clients.SetRunStore(runs)
	server := createArtifactServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))

	links := artifactTaskLinks(task, artifact, 5)
	response, err := server.CreateArtifactTasksBulk(ctxWithUser(), &apiv2.CreateArtifactTasksBulkRequest{ArtifactTasks: links})
	require.NoError(t, err)
	require.Len(t, response.GetArtifactTasks(), len(links))
	for i, link := range response.GetArtifactTasks() {
		require.Equal(t, links[i].GetKey(), link.GetKey())
		require.Equal(t, artifact.UUID, link.GetArtifactId())
	}
	assert.Equal(t, 1, tasks.batchCalls)
	assert.Zero(t, tasks.singleCalls)
	assert.Equal(t, 1, artifacts.batchCalls)
	assert.Zero(t, artifacts.singleCalls)
	assert.Empty(t, runs.hydrateTaskHistory, "link authorization needs neither task counts nor payloads")
	assert.Equal(t, 2, runs.getRunCalls, "one ownership and authorization lookup, one imported-history check")
}

func TestArtifactServer_CreateArtifactTasksBulk_RejectsRunIDMismatch(t *testing.T) {
	s, clientManager, t1, _, art1, _ := seedArtifactTasks(t)
	defer clientManager.Close()

	_, err := s.CreateArtifactTasksBulk(ctxWithUser(), &apiv2.CreateArtifactTasksBulkRequest{
		ArtifactTasks: []*apiv2.ArtifactTask{
			{
				ArtifactId: art1.UUID,
				TaskId:     t1.UUID,
				RunId:      serverRunID2,
				Type:       apiv2.IOType_COMPONENT_INPUT,
				Producer: &apiv2.IOProducer{
					TaskName: "t1",
				},
				Key: "bad-run",
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "run_id must match")
}

func TestArtifactServer_CreateArtifactTasksBulk_RejectsMixedRuns(t *testing.T) {
	s, clientManager, t1, t2, art1, art2 := seedArtifactTasks(t)
	defer clientManager.Close()

	_, err := s.CreateArtifactTasksBulk(ctxWithUser(), &apiv2.CreateArtifactTasksBulkRequest{
		ArtifactTasks: []*apiv2.ArtifactTask{
			{
				ArtifactId: art1.UUID,
				TaskId:     t1.UUID,
				RunId:      serverRunID1,
				Type:       apiv2.IOType_COMPONENT_INPUT,
				Producer: &apiv2.IOProducer{
					TaskName: "t1",
				},
				Key: "same-request-run-1",
			},
			{
				ArtifactId: art2.UUID,
				TaskId:     t2.UUID,
				RunId:      serverRunID2,
				Type:       apiv2.IOType_COMPONENT_INPUT,
				Producer: &apiv2.IOProducer{
					TaskName: "t2",
				},
				Key: "same-request-run-2",
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must use a single run_id")
}

func TestArtifactServer_CreateArtifactTasksBulk_RequiresRunUpdateAuthorization(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	clientManager.SubjectAccessReviewClientFake = &selectiveSubjectAccessReviewClient{}
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "bulk-authz-run",
		DisplayName:  "bulk-authz-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "bulk-authz-task",
		State:     1,
	})
	require.NoError(t, err)

	artifact, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		Name:      "bulk-authz-artifact",
	})
	require.NoError(t, err)

	_, err = s.CreateArtifactTasksBulk(ctxWithUser(), &apiv2.CreateArtifactTasksBulkRequest{
		ArtifactTasks: []*apiv2.ArtifactTask{
			{
				ArtifactId: artifact.UUID,
				TaskId:     task.UUID,
				RunId:      runid1,
				Type:       apiv2.IOType_OUTPUT,
				Producer:   &apiv2.IOProducer{TaskName: task.Name},
				Key:        "model",
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Failed to authorize the request")
}

func TestArtifactServer_CreateArtifactTasksBulk_EmptyRequest(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Empty request should fail with validation error
	_, err := s.CreateArtifactTasksBulk(ctxWithUser(), &apiv2.CreateArtifactTasksBulkRequest{
		ArtifactTasks: []*apiv2.ArtifactTask{},
	})
	assert.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
}

func TestArtifactServer_CreateArtifactTasksBulk_ValidationError(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Request with invalid artifact task (missing required fields)
	req := &apiv2.CreateArtifactTasksBulkRequest{
		ArtifactTasks: []*apiv2.ArtifactTask{
			{
				ArtifactId: "art1",
				// Missing TaskId, RunId, Type
			},
		},
	}

	_, err := s.CreateArtifactTasksBulk(ctxWithUser(), req)
	assert.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
}

func TestArtifactServer_CreateArtifactsBulk_Success(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Create run
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "bulk-run",
		DisplayName:  "bulk-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	assert.NoError(t, err)

	// Create three tasks for the run
	task1, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "task1",
		State:     1,
	})
	assert.NoError(t, err)

	task2, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "task2",
		State:     1,
	})
	assert.NoError(t, err)

	task3, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "task3",
		State:     1,
	})
	assert.NoError(t, err)

	// Create multiple artifacts in bulk
	req := &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       runid1,
				TaskId:      task1.UUID,
				ProducerKey: "output1",
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Model,
					Uri:         strPTR("gs://bucket/model1"),
					Name:        "model1",
					Description: "First model",
				},
			},
			{
				RunId:       runid1,
				TaskId:      task2.UUID,
				ProducerKey: "output2",
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Dataset,
					Uri:         strPTR("gs://bucket/dataset1"),
					Name:        "dataset1",
					Description: "First dataset",
				},
			},
			{
				RunId:       runid1,
				TaskId:      task3.UUID,
				ProducerKey: "output3",
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Metric,
					Uri:         strPTR("gs://bucket/metrics1"),
					Name:        "metrics1",
					Description: "First metrics",
					NumberValue: func() *float64 { v := 0.95; return &v }(),
				},
			},
		},
	}

	resp, err := s.CreateArtifactsBulk(ctxWithUser(), req)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, 3, len(resp.GetArtifacts()))

	// Verify all artifacts were created correctly
	artifact1 := resp.GetArtifacts()[0]
	assert.NotEmpty(t, artifact1.GetArtifactId())
	assert.Equal(t, "ns1", artifact1.GetNamespace())
	assert.Equal(t, apiv2.Artifact_Model, artifact1.GetType())
	assert.Equal(t, "gs://bucket/model1", artifact1.GetUri())
	assert.Equal(t, "model1", artifact1.GetName())
	assert.Equal(t, "First model", artifact1.GetDescription())

	artifact2 := resp.GetArtifacts()[1]
	assert.NotEmpty(t, artifact2.GetArtifactId())
	assert.Equal(t, "ns1", artifact2.GetNamespace())
	assert.Equal(t, apiv2.Artifact_Dataset, artifact2.GetType())
	assert.Equal(t, "gs://bucket/dataset1", artifact2.GetUri())
	assert.Equal(t, "dataset1", artifact2.GetName())

	artifact3 := resp.GetArtifacts()[2]
	assert.NotEmpty(t, artifact3.GetArtifactId())
	assert.Equal(t, "ns1", artifact3.GetNamespace())
	assert.Equal(t, apiv2.Artifact_Metric, artifact3.GetType())
	assert.Equal(t, "gs://bucket/metrics1", artifact3.GetUri())
	assert.Equal(t, "metrics1", artifact3.GetName())

	// Verify artifact-task relationships were created for each
	for i, artifact := range resp.GetArtifacts() {
		artifactTasks, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{
			ArtifactIds: []string{artifact.GetArtifactId()},
			PageSize:    10,
		})
		assert.NoError(t, err)
		assert.Equal(t, int32(1), artifactTasks.GetTotalSize())
		assert.Equal(t, 1, len(artifactTasks.GetArtifactTasks()))

		at := artifactTasks.GetArtifactTasks()[0]
		assert.Equal(t, artifact.GetArtifactId(), at.GetArtifactId())
		assert.Equal(t, apiv2.IOType_OUTPUT, at.GetType())
		assert.Equal(t, req.Artifacts[i].ProducerKey, at.GetKey())
	}

	// Verify artifacts can be listed
	listResp, err := s.ListArtifacts(ctxWithUser(), &apiv2.ListArtifactRequest{
		Namespace: "ns1",
		PageSize:  10,
	})
	assert.NoError(t, err)
	assert.GreaterOrEqual(t, int(listResp.GetTotalSize()), 3)
}

func TestArtifactServer_CreateArtifactsBulk_ReplayedWriteDoesNotDuplicate(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() {
		viper.Set(common.MultiUserMode, "false")
	})

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(
		clientManager,
		&resource.ResourceManagerOptions{CollectMetrics: false},
	)
	s := createArtifactServer(resourceManager)

	runID := "bulk-replay-run"

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runID,
		K8SName:      "bulk-replay-run",
		DisplayName:  "bulk-replay-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runID,
		Name:      "bulk-replay-task",
		State:     1,
	})
	require.NoError(t, err)

	request := &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       runID,
				TaskId:      task.UUID,
				ProducerKey: "output",
				OperationId: "bulk-replay-1",
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Model,
					Uri:         strPTR("gs://bucket/bulk-output"),
					Name:        "bulk-output",
					Description: "Bulk output",
				},
			},
		},
	}

	// First bulk write creates the artifact.
	first, err := s.CreateArtifactsBulk(context.Background(), request)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.Len(t, first.GetArtifacts(), 1)

	firstArtifactID := first.GetArtifacts()[0].GetArtifactId()
	require.NotEmpty(t, firstArtifactID)

	// Replay the exact same bulk request.
	second, err := s.CreateArtifactsBulk(context.Background(), request)
	require.NoError(t, err)
	require.NotNil(t, second)
	require.Len(t, second.GetArtifacts(), 1)

	// The replay must return the original artifact rather than create a duplicate.
	require.Equal(t, firstArtifactID, second.GetArtifacts()[0].GetArtifactId())

	// Verify exactly one artifact exists.
	listResp, err := s.ListArtifacts(context.Background(), &apiv2.ListArtifactRequest{
		Namespace: "ns1",
		PageSize:  100,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), listResp.GetTotalSize())

	// Verify exactly one artifact-task relationship exists.
	artifactTasks, err := s.ListArtifactTasks(
		context.Background(),
		&apiv2.ListArtifactTasksRequest{
			ArtifactIds: []string{firstArtifactID},
			PageSize:    10,
		},
	)
	require.NoError(t, err)
	require.Equal(t, int32(1), artifactTasks.GetTotalSize())
}

func TestArtifactServer_CreateArtifactsBulk_ReplayPayloadConflict(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() {
		viper.Set(common.MultiUserMode, "false")
	})

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(
		clientManager,
		&resource.ResourceManagerOptions{CollectMetrics: false},
	)
	s := createArtifactServer(resourceManager)

	runID := "bulk-conflict-run"

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runID,
		K8SName:      "bulk-conflict-run",
		DisplayName:  "bulk-conflict-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runID,
		Name:      "bulk-conflict-task",
		State:     1,
	})
	require.NoError(t, err)

	request := &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       runID,
				TaskId:      task.UUID,
				ProducerKey: "output",
				OperationId: "bulk-conflict-1",
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Model,
					Uri:         strPTR("gs://bucket/original"),
					Name:        "original",
					Description: "Original payload",
				},
			},
		},
	}

	first, err := s.CreateArtifactsBulk(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, first.GetArtifacts(), 1)

	firstArtifactID := first.GetArtifacts()[0].GetArtifactId()
	require.NotEmpty(t, firstArtifactID)

	// Change the payload while keeping the replay identity unchanged.
	request.Artifacts[0].Artifact.Name = "changed"

	_, err = s.CreateArtifactsBulk(context.Background(), request)
	require.Error(t, err)
	require.Contains(t, err.Error(), "different payload")
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())

	// Verify that no second artifact was created.
	listResp, err := s.ListArtifacts(context.Background(), &apiv2.ListArtifactRequest{
		Namespace: "ns1",
		PageSize:  100,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), listResp.GetTotalSize())

	// Verify the original artifact is still the only artifact.
	original, err := s.GetArtifact(context.Background(), &apiv2.GetArtifactRequest{
		ArtifactId: firstArtifactID,
	})
	require.NoError(t, err)
	require.Equal(t, "original", original.GetName())
}

func TestArtifactServer_CreateArtifactsBulk_ConflictRollsBackWholeBatch(t *testing.T) {
	stringPtr := func(value string) *string {
		return &value
	}
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() {
		viper.Set(common.MultiUserMode, "false")
	})

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(
		clientManager,
		&resource.ResourceManagerOptions{CollectMetrics: false},
	)
	s := createArtifactServer(resourceManager)

	runID := "bulk-atomicity-run"
	task1, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runID,
		Name:      "task1",
		State:     1,
	})
	require.NoError(t, err)

	task2, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runID,
		Name:      "task2",
		State:     1,
	})
	require.NoError(t, err)

	task3, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runID,
		Name:      "task3",
		State:     1,
	})
	require.NoError(t, err)

	run := &model.Run{
		UUID:       runID,
		Namespace:  "ns1",
		RunDetails: model.RunDetails{},
	}

	_, err = clientManager.RunStore().CreateRun(run)
	require.NoError(t, err)

	// Seed the identity that item 2 will conflict with.
	seedRequest := &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       runID,
				TaskId:      task2.UUID,
				ProducerKey: "output-2",
				OperationId: "bulk-atomicity-2",
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Model,
					Uri:         stringPtr("gs://bucket/original"),
					Name:        "original",
					Description: "original payload",
				},
			},
		},
	}

	seedResponse, err := s.CreateArtifactsBulk(context.Background(), seedRequest)
	require.NoError(t, err)
	require.Len(t, seedResponse.GetArtifacts(), 1)

	originalArtifactID := seedResponse.GetArtifacts()[0].GetArtifactId()
	require.NotEmpty(t, originalArtifactID)

	// The second request contains:
	//   item 1 -> new
	//   item 2 -> conflicting replay
	//   item 3 -> new
	request := &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       runID,
				TaskId:      task1.UUID,
				ProducerKey: "output-1",
				OperationId: "bulk-atomicity-1",
				Artifact: &apiv2.Artifact{
					Namespace: "ns1",
					Type:      apiv2.Artifact_Model,
					Uri:       stringPtr("gs://bucket/new-1"),
					Name:      "new-1",
				},
			},
			{
				RunId:       runID,
				TaskId:      task2.UUID,
				ProducerKey: "output-2",
				OperationId: "bulk-atomicity-2",
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Model,
					Uri:         stringPtr("gs://bucket/changed"),
					Name:        "changed",
					Description: "conflicting payload",
				},
			},
			{
				RunId:       runID,
				TaskId:      task3.UUID,
				ProducerKey: "output-3",
				OperationId: "bulk-atomicity-3",
				Artifact: &apiv2.Artifact{
					Namespace: "ns1",
					Type:      apiv2.Artifact_Model,
					Uri:       stringPtr("gs://bucket/new-3"),
					Name:      "new-3",
				},
			},
		},
	}

	_, err = s.CreateArtifactsBulk(context.Background(), request)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "different payload")
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())

	// The entire bulk transaction must have rolled back.
	listResp, err := s.ListArtifacts(
		context.Background(),
		&apiv2.ListArtifactRequest{
			Namespace: "ns1",
			PageSize:  100,
		},
	)
	require.NoError(t, err)
	require.Equal(t, int32(1), listResp.GetTotalSize())
	require.Equal(t, originalArtifactID, listResp.GetArtifacts()[0].GetArtifactId())

	// Only the pre-existing artifact-task relationship must remain.
	for _, taskID := range []string{task1.UUID, task2.UUID, task3.UUID} {
		artifactTasks, err := s.ListArtifactTasks(
			context.Background(),
			&apiv2.ListArtifactTasksRequest{
				TaskIds:  []string{taskID},
				PageSize: 10,
			},
		)
		require.NoError(t, err)

		if taskID == task2.UUID {
			require.Equal(t, int32(1), artifactTasks.GetTotalSize())
			assert.Equal(
				t,
				originalArtifactID,
				artifactTasks.GetArtifactTasks()[0].GetArtifactId(),
			)
		} else {
			assert.Equal(t, int32(0), artifactTasks.GetTotalSize())
		}
	}

	// The original artifact must remain unchanged.
	original, err := s.GetArtifact(
		context.Background(),
		&apiv2.GetArtifactRequest{
			ArtifactId: originalArtifactID,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, "original", original.GetName())
	assert.Equal(t, "gs://bucket/original", original.GetUri())
	assert.Equal(t, "original payload", original.GetDescription())
}

func TestArtifactServer_CreateArtifactsBulk_DeduplicatesRunAuthorization(t *testing.T) {
	_, clientManager, first, second, _, _ := seedArtifactTasks(t)
	defer clientManager.Close()
	tasks := &countingTaskStore{TaskStoreInterface: clientManager.TaskStore()}
	runs := &countingRunServerStore{RunStoreInterface: clientManager.RunStore()}
	clientManager.SetTaskStore(tasks)
	clientManager.SetRunStore(runs)
	recorder := &countingSubjectAccessReviewClient{}
	clientManager.SubjectAccessReviewClientFake = recorder
	s := createArtifactServer(resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{}))

	output := func(task *model.Task, key string) *apiv2.CreateArtifactRequest {
		return &apiv2.CreateArtifactRequest{
			RunId: task.RunUUID, TaskId: task.UUID, ProducerKey: key,
			Artifact: &apiv2.Artifact{Namespace: "ns1", Type: apiv2.Artifact_Model, Name: key},
		}
	}
	req := &apiv2.CreateArtifactsBulkRequest{Artifacts: []*apiv2.CreateArtifactRequest{
		output(first, "first"), output(second, "second"), output(first, "third"),
	}}
	resp, err := s.CreateArtifactsBulk(ctxWithUser(), req)
	require.NoError(t, err)
	require.Len(t, resp.Artifacts, 3)
	assert.Equal(t, 3, recorder.count, "one artifact create and one update per distinct run")
	assert.Equal(t, 1, tasks.batchCalls)
	assert.Zero(t, tasks.singleCalls)
	assert.Empty(t, runs.hydrateTaskHistory, "authorization needs neither task counts nor payloads")
	assert.Equal(t, 4, runs.getRunCalls, "one authorization and one imported-history check per run")

	// Authorization of the first task must not skip ownership checks on a later task.
	other, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "private", RunUUID: first.RunUUID, Name: "other", State: 1,
	})
	require.NoError(t, err)
	req.Artifacts = []*apiv2.CreateArtifactRequest{output(first, "ok"), output(other, "mismatched")}
	_, err = s.CreateArtifactsBulk(ctxWithUser(), req)
	require.ErrorContains(t, err, "must be in the same namespace")
	assert.NotContains(t, util.ToRpcStatus(err).String(), "private")
}

func TestArtifactServer_CreateArtifactsBulk_WithIterationIndex(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Create run
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "iteration-bulk-run",
		DisplayName:  "iteration-bulk-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	assert.NoError(t, err)

	// Create task for the run
	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "iteration-task",
		State:     1,
	})
	assert.NoError(t, err)

	// Create artifacts with iteration indices
	iter0 := int64(0)
	iter1 := int64(1)
	iter2 := int64(2)

	req := &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:          runid1,
				TaskId:         task.UUID,
				ProducerKey:    "iteration-output",
				IterationIndex: &iter0,
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Dataset,
					Uri:         strPTR("gs://bucket/iter-0"),
					Name:        "dataset-iter-0",
					Description: "Dataset from iteration 0",
				},
			},
			{
				RunId:          runid1,
				TaskId:         task.UUID,
				ProducerKey:    "iteration-output",
				IterationIndex: &iter1,
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Dataset,
					Uri:         strPTR("gs://bucket/iter-1"),
					Name:        "dataset-iter-1",
					Description: "Dataset from iteration 1",
				},
			},
			{
				RunId:          runid1,
				TaskId:         task.UUID,
				ProducerKey:    "iteration-output",
				IterationIndex: &iter2,
				Artifact: &apiv2.Artifact{
					Namespace:   "ns1",
					Type:        apiv2.Artifact_Dataset,
					Uri:         strPTR("gs://bucket/iter-2"),
					Name:        "dataset-iter-2",
					Description: "Dataset from iteration 2",
				},
			},
		},
	}

	resp, err := s.CreateArtifactsBulk(ctxWithUser(), req)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, 3, len(resp.GetArtifacts()))

	// Verify all artifacts were created with correct iteration indices
	for i, artifact := range resp.GetArtifacts() {
		artifactTasks, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{
			ArtifactIds: []string{artifact.GetArtifactId()},
			PageSize:    10,
		})
		assert.NoError(t, err)
		assert.Equal(t, int32(1), artifactTasks.GetTotalSize())

		at := artifactTasks.GetArtifactTasks()[0]
		assert.Equal(t, apiv2.IOType_ITERATOR_OUTPUT, at.GetType())
		assert.NotNil(t, at.GetProducer())
		assert.NotNil(t, at.GetProducer().Iteration)
		assert.Equal(t, int64(i), *at.GetProducer().Iteration)
	}
}

func TestArtifactServer_CreateArtifactsBulk_EmptyRequest(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Nil request should fail
	_, err := s.CreateArtifactsBulk(ctxWithUser(), nil)
	assert.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "must contain at least one artifact")

	// Empty artifacts list should fail
	_, err = s.CreateArtifactsBulk(ctxWithUser(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{},
	})
	assert.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "must contain at least one artifact")
}

func TestArtifactServer_CreateArtifactsBulk_RejectsReuseIfExists(t *testing.T) {
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	_, err := s.CreateArtifactsBulk(ctxWithUser(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				ReuseIfExists: true,
				Artifact: &apiv2.Artifact{
					Namespace: "ns1",
					Name:      "model",
					Type:      apiv2.Artifact_Model,
				},
				RunId:       "run-1",
				TaskId:      "task-1",
				ProducerKey: "artifact",
			},
		},
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "reuse_if_exists")
}

func TestArtifactServer_CreateArtifactsBulk_ValidationErrors(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Create run
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "validation-run",
		DisplayName:  "validation-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	assert.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "validation-task",
		State:     1,
	})
	assert.NoError(t, err)

	// Test with missing artifact
	_, err = s.CreateArtifactsBulk(ctxWithUser(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       runid1,
				TaskId:      task.UUID,
				ProducerKey: "output",
				Artifact:    nil, // Missing artifact!
			},
		},
	})
	assert.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Artifact is required")

	// Test with missing namespace
	_, err = s.CreateArtifactsBulk(ctxWithUser(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       runid1,
				TaskId:      task.UUID,
				ProducerKey: "output",
				Artifact: &apiv2.Artifact{
					Namespace: "", // Missing namespace!
					Type:      apiv2.Artifact_Model,
					Name:      "test",
				},
			},
		},
	})
	assert.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "namespace is required")

	// Test with wrong run ID
	otherTask, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "other-run-id",
		Name:      "other-task",
		State:     1,
	})
	assert.NoError(t, err)

	_, err = s.CreateArtifactsBulk(ctxWithUser(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       runid1,
				TaskId:      otherTask.UUID, // Task belongs to different run!
				ProducerKey: "output",
				Artifact: &apiv2.Artifact{
					Namespace: "ns1",
					Type:      apiv2.Artifact_Model,
					Name:      "test",
				},
			},
		},
	})
	assert.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "does not belong to this Run ID")
}

func TestArtifactServer_CreateArtifactsBulk_RejectsMixedNamespaces(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runid1,
		K8SName:      "mixed-ns-run",
		DisplayName:  "mixed-ns-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	assert.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runid1,
		Name:      "mixed-ns-task",
		State:     1,
	})
	assert.NoError(t, err)

	_, err = s.CreateArtifactsBulk(ctxWithUser(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				RunId:       runid1,
				TaskId:      task.UUID,
				ProducerKey: "output1",
				Artifact: &apiv2.Artifact{
					Namespace: "ns1",
					Type:      apiv2.Artifact_Model,
					Name:      "model1",
				},
			},
			{
				RunId:       runid1,
				TaskId:      task.UUID,
				ProducerKey: "output2",
				Artifact: &apiv2.Artifact{
					Namespace: "ns2",
					Type:      apiv2.Artifact_Model,
					Name:      "model2",
				},
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must use a single namespace")
}

func TestArtifactServer_AuthorizeArtifactTaskAccess_BulkSuccessAndErrors(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	s, _, t1, t2, art1, art2 := seedArtifactTasks(t)

	// Bulk authorization with multiple tasks, runs, and artifacts succeeds
	err := s.authorizeArtifactTaskAccess(ctxWithUser(), []string{t1.UUID, t2.UUID}, []string{serverRunID1, serverRunID2}, []string{art1.UUID, art2.UUID})
	assert.NoError(t, err)

	// Non-existent task ID returns error
	err = s.authorizeArtifactTaskAccess(ctxWithUser(), []string{"non-existent-task-id"}, nil, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Failed to get task for authorization")

	// Non-existent artifact ID returns error
	err = s.authorizeArtifactTaskAccess(ctxWithUser(), nil, nil, []string{"non-existent-art-id"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Failed to get artifact for authorization")
}

type countingTaskStore struct {
	storage.TaskStoreInterface
	requestedIDs []string
	batchCalls   int
	singleCalls  int
}

func (c *countingTaskStore) GetTasksByIDs(taskIDs []string) (map[string]*model.Task, error) {
	c.batchCalls++
	c.requestedIDs = append(c.requestedIDs, taskIDs...)
	return c.TaskStoreInterface.GetTasksByIDs(taskIDs)
}

func (c *countingTaskStore) GetTask(id string) (*model.Task, error) {
	c.singleCalls++
	return c.TaskStoreInterface.GetTask(id)
}

type countingArtifactStore struct {
	storage.ArtifactStoreInterface
	batchCalls  int
	singleCalls int
}

func (c *countingArtifactStore) GetArtifactsByIDs(artifactIDs []string) (map[string]*model.Artifact, error) {
	c.batchCalls++
	return c.ArtifactStoreInterface.GetArtifactsByIDs(artifactIDs)
}

func (c *countingArtifactStore) GetArtifact(id string) (*model.Artifact, error) {
	c.singleCalls++
	return c.ArtifactStoreInterface.GetArtifact(id)
}

type runSelectiveSubjectAccessReviewClient struct {
	deniedRunK8SName string
}

func (c *runSelectiveSubjectAccessReviewClient) Create(_ context.Context, review *authzv1.SubjectAccessReview, _ metav1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	allowed := review.Spec.ResourceAttributes == nil || review.Spec.ResourceAttributes.Name != c.deniedRunK8SName
	return &authzv1.SubjectAccessReview{
		Status: authzv1.SubjectAccessReviewStatus{
			Allowed: allowed,
		},
	}, nil
}

func TestArtifactServer_ListArtifactTasks_BatchesTaskAndArtifactLookups(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clientManager := resource.NewFakeClientManagerOrFatalV2()

	// Runs
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         serverRunID1,
		K8SName:      "r1",
		DisplayName:  "r1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	_, err = clientManager.RunStore().CreateRun(&model.Run{
		UUID:         serverRunID2,
		K8SName:      "r2",
		DisplayName:  "r2",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   2,
			ScheduledAtInSec: 2,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	// Tasks
	t1, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   serverRunID1,
		Name:      "t1",
		State:     1,
	})
	require.NoError(t, err)
	t2, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   serverRunID2,
		Name:      "t2",
		State:     1,
	})
	require.NoError(t, err)
	t3, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   serverRunID1,
		Name:      "t3",
		State:     1,
	})
	require.NoError(t, err)

	// Artifacts
	art1, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace:   "ns1",
		Type:        model.ArtifactType(apiv2.Artifact_Artifact),
		URI:         strPTR("u1"),
		Name:        "a1",
		Description: "d1",
	})
	require.NoError(t, err)
	art2, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace:   "ns1",
		Type:        model.ArtifactType(apiv2.Artifact_Artifact),
		URI:         strPTR("u2"),
		Name:        "a2",
		Description: "d2",
	})
	require.NoError(t, err)
	art3, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace:   "ns1",
		Type:        model.ArtifactType(apiv2.Artifact_Artifact),
		URI:         strPTR("u3"),
		Name:        "a3",
		Description: "d3",
	})
	require.NoError(t, err)

	// Wrap stores to count lookups
	taskStoreWrapper := &countingTaskStore{TaskStoreInterface: clientManager.TaskStore()}
	clientManager.SetTaskStore(taskStoreWrapper)

	artifactStoreWrapper := &countingArtifactStore{ArtifactStoreInterface: clientManager.ArtifactStore()}
	clientManager.SetArtifactStore(artifactStoreWrapper)

	runStoreWrapper := &countingRunServerStore{RunStoreInterface: clientManager.RunStore()}
	clientManager.SetRunStore(runStoreWrapper)

	atsWrapper := &countingArtifactTaskStore{inner: clientManager.ArtifactTaskStore()}
	clientManager.SetArtifactTaskStore(atsWrapper)

	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	resp, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{
		TaskIds:     []string{t1.UUID, t2.UUID, t3.UUID},
		ArtifactIds: []string{art1.UUID, art2.UUID, art3.UUID},
		PageSize:    50,
	})
	require.NoError(t, err)
	assert.NotNil(t, resp)

	// Assert: exactly 1 batch lookup and 0 per-ID lookups for tasks
	assert.Equal(t, 1, taskStoreWrapper.batchCalls, "expected exactly 1 task batch lookup")
	assert.Equal(t, 0, taskStoreWrapper.singleCalls, "expected 0 per-ID task lookups")

	// Assert: exactly 1 batch lookup and 0 per-ID lookups for artifacts
	assert.Equal(t, 1, artifactStoreWrapper.batchCalls, "expected exactly 1 artifact batch lookup")
	assert.Equal(t, 0, artifactStoreWrapper.singleCalls, "expected 0 per-ID artifact lookups")

	assert.Equal(t, 2, runStoreWrapper.getRunCalls, "one ownership lookup per distinct run")
	assert.Empty(t, runStoreWrapper.hydrateTaskHistory, "authorization only needs run ownership")

	// Assert: list query counted separately
	assert.Equal(t, 1, atsWrapper.listCalls, "list query counted separately")
}

func TestArtifactServer_ListArtifactTasks_PartialDenialOnTasks(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clientManager := resource.NewFakeClientManagerOrFatalV2()

	// Seed two runs in the same namespace "ns1"
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         serverRunID1,
		K8SName:      "r1",
		DisplayName:  "r1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	_, err = clientManager.RunStore().CreateRun(&model.Run{
		UUID:         serverRunID2,
		K8SName:      "r2",
		DisplayName:  "r2",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   2,
			ScheduledAtInSec: 2,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	// Seed two tasks resolving to the two different runs
	t1, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   serverRunID1,
		Name:      "t1",
		State:     1,
	})
	require.NoError(t, err)

	t2, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   serverRunID2,
		Name:      "t2",
		State:     1,
	})
	require.NoError(t, err)

	// Configure SubjectAccessReview to authorize r1 but deny r2
	clientManager.SubjectAccessReviewClientFake = &runSelectiveSubjectAccessReviewClient{deniedRunK8SName: "r2"}

	atsWrapper := &countingArtifactTaskStore{inner: clientManager.ArtifactTaskStore()}
	clientManager.SetArtifactTaskStore(atsWrapper)

	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Exercise partial denial using two task IDs resolving to different runs in the same namespace
	// with an empty explicit RunIds filter
	resp, err := s.ListArtifactTasks(ctxWithUser(), &apiv2.ListArtifactTasksRequest{
		TaskIds: []string{t1.UUID, t2.UUID},
		RunIds:  []string{},
	})

	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied), "expected PermissionDenied, got %v", err)
	assert.Nil(t, resp, "expected no associations returned on denial")
	assert.Equal(t, 0, atsWrapper.listCalls, "expected storage list query not to be executed on denial")
}

func TestArtifactServer_ListArtifactTasks_RejectsEmptyNamespaceArtifactInMultiUser(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         serverRunID1,
		K8SName:      "r1",
		DisplayName:  "r1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)

	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "",
		RunUUID:   serverRunID1,
		Name:      "t1",
		State:     1,
	})
	require.NoError(t, err)

	emptyNsArtifact, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace:   "",
		Type:        model.ArtifactType(apiv2.Artifact_Artifact),
		URI:         strPTR("u1"),
		Name:        "legacy-art",
		Description: "single-user/legacy artifact",
	})
	require.NoError(t, err)

	dashNsArtifact, err := clientManager.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace:   "-",
		Type:        model.ArtifactType(apiv2.Artifact_Artifact),
		URI:         strPTR("u2"),
		Name:        "dash-art",
		Description: "dash sentinel artifact",
	})
	require.NoError(t, err)

	_, err = clientManager.ArtifactTaskStore().CreateArtifactTask(&model.ArtifactTask{
		ArtifactID:  emptyNsArtifact.UUID,
		TaskID:      task.UUID,
		RunUUID:     serverRunID1,
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
	})
	require.NoError(t, err)

	atsWrapper := &countingArtifactTaskStore{inner: clientManager.ArtifactTaskStore()}
	clientManager.SetArtifactTaskStore(atsWrapper)
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	// Single-user mode continues to allow querying legacy empty-namespace artifacts.
	singleResp, err := s.ListArtifactTasks(context.Background(), &apiv2.ListArtifactTasksRequest{
		ArtifactIds: []string{emptyNsArtifact.UUID},
	})
	require.NoError(t, err)
	require.Len(t, singleResp.GetArtifactTasks(), 1)
	assert.Equal(t, 1, atsWrapper.listCalls)

	// Multi-user mode must fail closed for both authenticated and unauthenticated requests.
	viper.Set(common.MultiUserMode, "true")
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		artifactID string
	}{
		{"empty namespace unauthenticated", context.Background(), emptyNsArtifact.UUID},
		{"empty namespace authenticated", ctxWithUser(), emptyNsArtifact.UUID},
		{"dash namespace unauthenticated", context.Background(), dashNsArtifact.UUID},
		{"dash namespace authenticated", ctxWithUser(), dashNsArtifact.UUID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atsWrapper.listCalls = 0
			resp, err := s.ListArtifactTasks(tc.ctx, &apiv2.ListArtifactTasksRequest{
				ArtifactIds: []string{tc.artifactID},
			})
			require.Error(t, err)
			assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), "expected InvalidArgument, got %v", err)
			assert.Contains(t, err.Error(), "empty namespace")
			assert.Nil(t, resp)
			assert.Equal(t, 0, atsWrapper.listCalls, "storage list query must not run on authz rejection")
		})
	}
}

func TestArtifactServer_ListArtifactTasks_RejectsTaskWithEmptyRunIDInMultiUser(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	orphanTask, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "",
		RunUUID:   "",
		Name:      "orphan",
		State:     1,
	})
	require.NoError(t, err)

	atsWrapper := &countingArtifactTaskStore{inner: clientManager.ArtifactTaskStore()}
	clientManager.SetArtifactTaskStore(atsWrapper)
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	s := createArtifactServer(resourceManager)

	resp, err := s.ListArtifactTasks(context.Background(), &apiv2.ListArtifactTasksRequest{
		TaskIds: []string{orphanTask.UUID},
	})
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), "expected InvalidArgument, got %v", err)
	assert.Contains(t, err.Error(), "empty run ID")
	assert.Contains(t, err.Error(), orphanTask.UUID)
	assert.Nil(t, resp)
	assert.Equal(t, 0, atsWrapper.listCalls, "storage list query must not run on authz rejection")
}

func TestArtifactServer_RejectsOverlongOperationID(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() {
		viper.Set(common.MultiUserMode, "false")
	})

	clientManager := resource.NewFakeClientManagerOrFatalV2()
	resourceManager := resource.NewResourceManager(
		clientManager,
		&resource.ResourceManagerOptions{CollectMetrics: false},
	)
	s := createArtifactServer(resourceManager)

	runID := "operation-id-length-run"
	_, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         runID,
		K8SName:      runID,
		DisplayName:  runID,
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)
	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   runID,
		Name:      "operation-id-length-task",
		State:     1,
	})
	require.NoError(t, err)

	newRequest := func(operationID, name string) *apiv2.CreateArtifactRequest {
		return &apiv2.CreateArtifactRequest{
			RunId:       runID,
			TaskId:      task.UUID,
			ProducerKey: name,
			OperationId: operationID,
			Artifact: &apiv2.Artifact{
				Namespace: "ns1",
				Type:      apiv2.Artifact_Artifact,
				Uri:       strPTR("gs://bucket/" + name),
				Name:      name,
			},
		}
	}

	_, err = s.CreateArtifact(context.Background(), newRequest(strings.Repeat("a", 191), "max-length"))
	require.NoError(t, err)

	_, err = s.CreateArtifact(context.Background(), newRequest(strings.Repeat("a", 192), "too-long"))
	require.Error(t, err)
	require.IsType(t, &util.UserError{}, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())

	_, err = s.CreateArtifact(context.Background(), newRequest("op\x00id", "nul"))
	require.Error(t, err)
	require.IsType(t, &util.UserError{}, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())

	_, err = s.CreateArtifactsBulk(context.Background(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{newRequest(strings.Repeat("b", 192), "bulk-too-long")},
	})
	require.Error(t, err)
	require.IsType(t, &util.UserError{}, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
}

// The producer task name is filled in from the current task row, so renaming the
// task between the original write and its replay must not turn an identical
// replay into a payload conflict.
func TestArtifactServer_ReplayAfterTaskRenameReturnsOriginal(t *testing.T) {
	for name, bulk := range map[string]bool{"single": false, "bulk": true} {
		t.Run(name, func(t *testing.T) {
			viper.Set(common.MultiUserMode, "false")
			t.Cleanup(func() {
				viper.Set(common.MultiUserMode, "false")
			})

			clientManager := resource.NewFakeClientManagerOrFatalV2()
			resourceManager := resource.NewResourceManager(
				clientManager,
				&resource.ResourceManagerOptions{CollectMetrics: false},
			)
			s := createArtifactServer(resourceManager)

			runID := "rename-replay-run"
			_, err := clientManager.RunStore().CreateRun(&model.Run{
				UUID:         runID,
				K8SName:      runID,
				DisplayName:  runID,
				StorageState: model.StorageStateAvailable,
				Namespace:    "ns1",
				RunDetails: model.RunDetails{
					CreatedAtInSec:   1,
					ScheduledAtInSec: 1,
					State:            model.RuntimeStateRunning,
				},
			})
			require.NoError(t, err)

			task, err := clientManager.TaskStore().CreateTask(&model.Task{
				Namespace: "ns1",
				RunUUID:   runID,
				Name:      "train",
				State:     1,
			})
			require.NoError(t, err)

			request := &apiv2.CreateArtifactRequest{
				RunId:       runID,
				TaskId:      task.UUID,
				ProducerKey: "output",
				OperationId: "rename-replay-1",
				Artifact: &apiv2.Artifact{
					Namespace: "ns1",
					Type:      apiv2.Artifact_Model,
					Uri:       strPTR("gs://bucket/rename-output"),
					Name:      "rename-output",
				},
			}
			write := func() (string, error) {
				if bulk {
					resp, err := s.CreateArtifactsBulk(context.Background(), &apiv2.CreateArtifactsBulkRequest{
						Artifacts: []*apiv2.CreateArtifactRequest{request},
					})
					if err != nil {
						return "", err
					}
					return resp.GetArtifacts()[0].GetArtifactId(), nil
				}
				resp, err := s.CreateArtifact(context.Background(), request)
				if err != nil {
					return "", err
				}
				return resp.GetArtifactId(), nil
			}

			firstID, err := write()
			require.NoError(t, err)

			_, err = clientManager.TaskStore().UpdateTask(&model.Task{UUID: task.UUID, Name: "train-renamed"})
			require.NoError(t, err)

			replayID, err := write()
			require.NoError(t, err, "an identical replay after a task rename must not be a payload conflict")
			assert.Equal(t, firstID, replayID)
		})
	}
}

func TestArtifactServer_LargeBulkWritesPreserveOrder(t *testing.T) {
	const count = 1001
	_, clients, task, _, artifact, _ := seedArtifactTasks(t)
	defer clients.Close()
	recorder := &countingSubjectAccessReviewClient{}
	clients.SubjectAccessReviewClientFake = recorder
	server := createArtifactServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))

	t.Run("outputs", func(t *testing.T) {
		requests := make([]*apiv2.CreateArtifactRequest, count)
		for i := range requests {
			requests[i] = &apiv2.CreateArtifactRequest{
				RunId: task.RunUUID, TaskId: task.UUID, ProducerKey: "models",
				Artifact: &apiv2.Artifact{Namespace: task.Namespace, Name: "model-" + strconv.Itoa(i), Type: apiv2.Artifact_Model},
			}
		}
		before := recorder.count
		response, err := server.CreateArtifactsBulk(ctxWithUser(), &apiv2.CreateArtifactsBulkRequest{Artifacts: requests})
		require.NoError(t, err)
		require.Equal(t, 2, recorder.count-before, "authorize the namespace and the run once each")
		require.Len(t, response.GetArtifacts(), count)
		ids := make(map[string]bool)
		for i, result := range response.GetArtifacts() {
			require.Equal(t, requests[i].GetArtifact().GetName(), result.GetName())
			require.NotEmpty(t, result.GetArtifactId())
			ids[result.GetArtifactId()] = true
		}
		require.Len(t, ids, count)
	})

	t.Run("links", func(t *testing.T) {
		links := artifactTaskLinks(task, artifact, count)
		before := recorder.count
		response, err := server.CreateArtifactTasksBulk(ctxWithUser(), &apiv2.CreateArtifactTasksBulkRequest{ArtifactTasks: links})
		require.NoError(t, err)
		require.Equal(t, 2, recorder.count-before)
		require.Len(t, response.GetArtifactTasks(), count)
		for i, result := range response.GetArtifactTasks() {
			require.Equal(t, links[i].GetKey(), result.GetKey())
			require.Equal(t, artifact.UUID, result.GetArtifactId())
			require.NotEmpty(t, result.GetId())
		}
	})
}
