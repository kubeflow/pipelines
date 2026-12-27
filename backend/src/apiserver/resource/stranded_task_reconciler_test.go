// Copyright 2026 The Kubeflow Authors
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

package resource

import (
	"context"
	"testing"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func reconcilerTestWorkflow(run *model.Run, phase v1alpha1.WorkflowPhase, nodes map[string]v1alpha1.NodeStatus) *util.Workflow {
	return util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: v1.TypeMeta{APIVersion: "argoproj.io/v1alpha1", Kind: "Workflow"},
		ObjectMeta: v1.ObjectMeta{
			Name:        run.K8SName,
			UID:         types.UID(run.UUID),
			Namespace:   "ns1",
			Labels:      map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Annotations: map[string]string{"workflows.argoproj.io/pod-name-format": "v1"},
		},
		Status: v1alpha1.WorkflowStatus{Phase: phase, Nodes: nodes},
	})
}

func createReconcilerTestTask(t *testing.T, store *FakeClientManager, task *model.Task) *model.Task {
	t.Helper()
	task.Namespace = "ns1"
	if task.Fingerprint == "" {
		task.Fingerprint = "fp-" + task.Name
	}
	created, err := store.TaskStore().CreateTask(task)
	require.NoError(t, err)
	return created
}

func reconcilerTestPods(t *testing.T, pods ...*apiv2.PipelineTask_TaskPod) model.JSONSlice {
	t.Helper()
	slice, err := model.ProtoSliceToJSONSlice(pods)
	require.NoError(t, err)
	return slice
}

// A failed attempt inside a Retry group that is still running, for example during retry
// backoff, must not fail the task.
func TestReconcileStrandedTasks_FailedAttemptInActiveRetryGroupKeepsTaskRunning(t *testing.T) {
	retryNodes := func(attemptName string) map[string]v1alpha1.NodeStatus {
		return map[string]v1alpha1.NodeStatus{
			"step-driver": {
				ID: "step-driver", Name: "step-driver", DisplayName: "step-driver",
				Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded,
				Children: []string{"step-retry"},
			},
			"step-retry": {
				ID: "step-retry", Name: "step-retry", DisplayName: "step",
				Type: v1alpha1.NodeTypeRetry, Phase: v1alpha1.NodeRunning,
				Children: []string{attemptName},
			},
			attemptName: {
				ID: attemptName, Name: attemptName, DisplayName: "step(0)",
				Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed, Message: "OOMKilled",
			},
		}
	}

	for _, tc := range []struct {
		name string
		pods []*apiv2.PipelineTask_TaskPod
	}{
		{"attempt found through the driver", []*apiv2.PipelineTask_TaskPod{{Name: "step-driver", Type: apiv2.PipelineTask_DRIVER}}},
		{"attempt recorded on the task", []*apiv2.PipelineTask_TaskPod{{Name: "step-attempt-0", Type: apiv2.PipelineTask_EXECUTOR}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, manager, run := initWithOneTimeRunWithUUID(t)
			defer store.Close()
			task := createReconcilerTestTask(t, store, &model.Task{
				RunUUID: run.UUID, Name: "step", ScopePath: "root.step",
				Type:  model.TaskType(apiv2.PipelineTask_RUNTIME),
				State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
				Pods:  reconcilerTestPods(t, tc.pods...),
			})

			workflow := reconcilerTestWorkflow(run, v1alpha1.WorkflowRunning, retryNodes("step-attempt-0"))
			_, _, err := manager.reconcileStrandedTasks(context.Background(), run, workflow, false, true)
			require.NoError(t, err)

			got, err := manager.GetTask(task.UUID)
			require.NoError(t, err)
			assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), got.State)
		})
	}
}

// A driver that fails before creating its task leaves no record. The failed workflow must not
// turn into a SUCCEEDED root because the one recorded sibling succeeded.
func TestReconcileStrandedTasks_RootFollowsFailedWorkflowWhenAFailureHasNoRecord(t *testing.T) {
	store, manager, run := initWithOneTimeRunWithUUID(t)
	defer store.Close()
	root := createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "root", ScopePath: "root",
		Type:  model.TaskType(apiv2.PipelineTask_ROOT),
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
	})
	createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "ok", ScopePath: "root.ok", ParentTaskUUID: &root.UUID,
		Type:          model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:         model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		FinishedInSec: 5,
	})

	workflow := reconcilerTestWorkflow(run, v1alpha1.WorkflowFailed, map[string]v1alpha1.NodeStatus{
		"broken-driver": {
			ID: "broken-driver", Name: "broken-driver", DisplayName: "broken-driver",
			Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed, Message: "driver crashed",
		},
	})
	_, _, err := manager.reconcileStrandedTasks(context.Background(), run, workflow, true, false)
	require.NoError(t, err)

	got, err := manager.GetTask(root.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), got.State)
}

// When the engine reports a DAG scope as Succeeded, the authoritative sync settles it before the
// whole workflow ends, so an exit handler waiting on it can start. A routine report does not.
func TestReconcileStrandedTasks_CompletedScopeSettlesBeforeWorkflowEnds(t *testing.T) {
	for _, tc := range []struct {
		name          string
		authoritative bool
		want          apiv2.PipelineTask_TaskState
	}{
		{"authoritative sync", true, apiv2.PipelineTask_SUCCEEDED},
		{"routine report", false, apiv2.PipelineTask_RUNNING},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, manager, run := initWithOneTimeRunWithUUID(t)
			defer store.Close()
			dag := createReconcilerTestTask(t, store, &model.Task{
				RunUUID: run.UUID, Name: "producer", ScopePath: "root.producer",
				Type:  model.TaskType(apiv2.PipelineTask_DAG),
				State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
				Pods: reconcilerTestPods(t, &apiv2.PipelineTask_TaskPod{
					Name: "producer-driver-pod", Type: apiv2.PipelineTask_DRIVER,
				}),
			})
			createReconcilerTestTask(t, store, &model.Task{
				RunUUID: run.UUID, Name: "child", ScopePath: "root.producer.child", ParentTaskUUID: &dag.UUID,
				Type:          model.TaskType(apiv2.PipelineTask_RUNTIME),
				State:         model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
				FinishedInSec: 5,
			})

			workflow := reconcilerTestWorkflow(run, v1alpha1.WorkflowRunning, map[string]v1alpha1.NodeStatus{
				"producer-driver-pod": {
					ID: "producer-driver-pod", Name: "producer-driver-pod", DisplayName: "producer-driver",
					Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded, BoundaryID: "root-dag",
				},
				"producer-dag": {
					ID: "producer-dag", Name: "producer-dag", DisplayName: "producer",
					Type: v1alpha1.NodeTypeDAG, Phase: v1alpha1.NodeSucceeded, BoundaryID: "root-dag",
				},
				"exit-handler": {
					ID: "exit-handler", Name: "exit-handler", DisplayName: "exit-handler",
					Type: v1alpha1.NodeTypeDAG, Phase: v1alpha1.NodeRunning, BoundaryID: "root-dag",
				},
			})
			_, _, err := manager.reconcileStrandedTasks(context.Background(), run, workflow, false, tc.authoritative)
			require.NoError(t, err)

			got, err := manager.GetTask(dag.UUID)
			require.NoError(t, err)
			assert.Equal(t, model.TaskStatus(tc.want), got.State)
		})
	}
}

// A scope that recovers clears its old failure message and category. The fenced update keeps nil
// fields unchanged, so they have to be cleared with empty values; other metadata keys stay.
func TestReconcileStrandedTasks_RecoveredScopeClearsOldDiagnostics(t *testing.T) {
	store, manager, run := initWithOneTimeRunWithUUID(t)
	defer store.Close()
	root := createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "root", ScopePath: "root",
		Type:  model.TaskType(apiv2.PipelineTask_ROOT),
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
	})
	staleMessage := model.LargeText(`Back-off pulling image "example:v1"`)
	staleCategory := string(util.FailureCategoryImagePull)
	_, err := store.TaskStore().UpdateTask(&model.Task{
		UUID:              root.UUID,
		StatusMetadata:    model.JSONData{"message": "old failure", "log_uri": "s3://logs/root"},
		LifecycleMessage:  &staleMessage,
		LifecycleCategory: &staleCategory,
	})
	require.NoError(t, err)
	createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "ok", ScopePath: "root.ok", ParentTaskUUID: &root.UUID,
		Type:          model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:         model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		FinishedInSec: 5,
	})

	workflow := reconcilerTestWorkflow(run, v1alpha1.WorkflowSucceeded, map[string]v1alpha1.NodeStatus{
		"other": {ID: "other", Name: "other", DisplayName: "other", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded},
	})
	_, _, err = manager.reconcileStrandedTasks(context.Background(), run, workflow, true, false)
	require.NoError(t, err)

	got, err := manager.GetTask(root.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), got.State)
	if got.LifecycleMessage != nil {
		assert.Empty(t, string(*got.LifecycleMessage))
	}
	if got.LifecycleCategory != nil {
		assert.Empty(t, *got.LifecycleCategory)
	}
	assert.NotContains(t, got.StatusMetadata, "message")
	assert.Equal(t, "s3://logs/root", got.StatusMetadata["log_uri"])
}

// A task that succeeds after an image-pull warning must have the warning cleared, even though it
// is terminal.
func TestReportWorkflowResource_SucceededTaskClearsRecoveredLifecycleWarning(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	pods := reconcilerTestPods(t, &apiv2.PipelineTask_TaskPod{Name: "executor-pod", Uid: "uid-1", Type: apiv2.PipelineTask_EXECUTOR})
	task := createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "train", DisplayName: "train",
		Type:  model.TaskType(apiv2.PipelineTask_RUNTIME),
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Pods:  pods, TypeAttrs: model.JSONData{}, StateHistory: model.JSONSlice{},
		InputParameters: model.JSONSlice{}, OutputParameters: model.JSONSlice{},
	})

	node := v1alpha1.NodeStatus{
		ID: "executor-pod", Name: "executor-pod", DisplayName: "train",
		Phase: v1alpha1.NodePending, Message: `Back-off pulling image "ghcr.io/example/missing:v1"`,
	}
	workflow := reconcilerTestWorkflow(run, v1alpha1.WorkflowRunning, map[string]v1alpha1.NodeStatus{"executor-pod": node})
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)
	got, err := manager.GetTask(task.UUID)
	require.NoError(t, err)
	require.NotNil(t, got.LifecycleMessage)

	// The image eventually pulls and the launcher reports success.
	_, err = store.TaskStore().UpdateTask(&model.Task{
		UUID: task.UUID, Pods: pods,
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), FinishedInSec: 20,
	})
	require.NoError(t, err)

	node.Phase = v1alpha1.NodeSucceeded
	node.Message = ""
	workflow.Status.Nodes["executor-pod"] = node
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)

	got, err = manager.GetTask(task.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), got.State)
	assert.Nil(t, got.LifecycleMessage, "a recovered warning must not stay on a succeeded task")
	assert.Nil(t, got.LifecycleCategory)
}

// The launcher stores FAILED before Argo decides on a retry. While the Retry group may still run
// another attempt, the failed child is active work and its parent must stay RUNNING. Once the
// group gives up, the failure is final.
func TestAggregateDAGTaskStatuses_FailedChildInActiveRetryGroupKeepsParentRunning(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retryPhase v1alpha1.NodePhase
		podPhase   v1alpha1.NodePhase
		want       apiv2.PipelineTask_TaskState
	}{
		{"attempt pod still exiting", v1alpha1.NodeRunning, v1alpha1.NodeRunning, apiv2.PipelineTask_RUNNING},
		{"retry backoff", v1alpha1.NodeRunning, v1alpha1.NodeFailed, apiv2.PipelineTask_RUNNING},
		{"retries exhausted", v1alpha1.NodeFailed, v1alpha1.NodeFailed, apiv2.PipelineTask_FAILED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, manager, run := initWithOneTimeRunWithUUID(t)
			defer store.Close()
			root := createReconcilerTestTask(t, store, &model.Task{
				RunUUID: run.UUID, Name: "root", ScopePath: "root",
				Type:  model.TaskType(apiv2.PipelineTask_ROOT),
				State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
			})
			createReconcilerTestTask(t, store, &model.Task{
				RunUUID: run.UUID, Name: "step", ScopePath: "root.step", ParentTaskUUID: &root.UUID,
				Type:          model.TaskType(apiv2.PipelineTask_RUNTIME),
				State:         model.TaskStatus(apiv2.PipelineTask_FAILED),
				FinishedInSec: 5,
				Pods:          reconcilerTestPods(t, &apiv2.PipelineTask_TaskPod{Name: "step-attempt-0", Type: apiv2.PipelineTask_EXECUTOR}),
			})

			workflow := reconcilerTestWorkflow(run, v1alpha1.WorkflowRunning, map[string]v1alpha1.NodeStatus{
				"step-retry": {
					ID: "step-retry", Name: "step-retry", DisplayName: "step",
					Type: v1alpha1.NodeTypeRetry, Phase: tc.retryPhase,
					Children: []string{"step-attempt-0"},
				},
				"step-attempt-0": {
					ID: "step-attempt-0", Name: "step-attempt-0", DisplayName: "step(0)",
					Type: v1alpha1.NodeTypePod, Phase: tc.podPhase, Message: "exit code 1",
				},
			})
			evidence := scopeEvidence{nodes: workflow.ExecutionStatus().NodeStatuses()}
			_, err := manager.aggregateDAGTaskStatuses(run.UUID, 0, false, evidence)
			require.NoError(t, err)

			got, err := manager.GetTask(root.UUID)
			require.NoError(t, err)
			assert.Equal(t, model.TaskStatus(tc.want), got.State)
		})
	}
}

// A scope whose first child driver fails before creating a record has no recorded children. It
// must still follow the engine's failed node, but never succeed from an empty child set.
func TestAggregateDAGTaskStatuses_ChildlessScopeUsesEngineEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dagPhase v1alpha1.NodePhase
		final    bool
		want     apiv2.PipelineTask_TaskState
	}{
		{"engine reports the scope failed", v1alpha1.NodeFailed, false, apiv2.PipelineTask_FAILED},
		{"no engine node at workflow end", "", true, apiv2.PipelineTask_RUNNING},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, manager, run := initWithOneTimeRunWithUUID(t)
			defer store.Close()
			dag := createReconcilerTestTask(t, store, &model.Task{
				RunUUID: run.UUID, Name: "producer", ScopePath: "root.producer",
				Type:  model.TaskType(apiv2.PipelineTask_DAG),
				State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
				Pods: reconcilerTestPods(t, &apiv2.PipelineTask_TaskPod{
					Name: "producer-driver-pod", Type: apiv2.PipelineTask_DRIVER,
				}),
			})

			nodes := map[string]v1alpha1.NodeStatus{
				"producer-driver-pod": {
					ID: "producer-driver-pod", Name: "producer-driver-pod", DisplayName: "producer-driver",
					Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded, BoundaryID: "root-dag",
				},
			}
			if tc.dagPhase != "" {
				nodes["producer-dag"] = v1alpha1.NodeStatus{
					ID: "producer-dag", Name: "producer-dag", DisplayName: "producer",
					Type: v1alpha1.NodeTypeDAG, Phase: tc.dagPhase, BoundaryID: "root-dag",
					Message: "child driver failed",
				}
			}
			workflow := reconcilerTestWorkflow(run, v1alpha1.WorkflowRunning, nodes)
			_, _, err := manager.reconcileStrandedTasks(context.Background(), run, workflow, tc.final, false)
			require.NoError(t, err)

			got, err := manager.GetTask(dag.UUID)
			require.NoError(t, err)
			assert.Equal(t, model.TaskStatus(tc.want), got.State)
		})
	}
}

// racingTaskStore stores SUCCEEDED for one task just before a conditional write to it, as a
// launcher report landing between the reconciler's read and its write would.
type racingTaskStore struct {
	storage.TaskStoreInterface
	taskUUID string
}

func (s *racingTaskStore) UpdateTaskWithRetryFenceIfState(task *model.Task, gen int64, expected model.TaskStatus) (*model.Task, bool, error) {
	if task.UUID == s.taskUUID {
		if _, err := s.UpdateTask(&model.Task{
			UUID: task.UUID, State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), FinishedInSec: 9,
		}); err != nil {
			return nil, false, err
		}
	}
	return s.TaskStoreInterface.UpdateTaskWithRetryFenceIfState(task, gen, expected)
}

// When another writer wins the race for a nested scope, its ancestors are aggregated from the
// stored state, not from the state the skipped write would have set.
func TestAggregateDAGTaskStatuses_SkippedWriteDoesNotFailAncestors(t *testing.T) {
	store, manager, run := initWithOneTimeRunWithUUID(t)
	defer store.Close()
	root := createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "root", ScopePath: "root",
		Type:  model.TaskType(apiv2.PipelineTask_ROOT),
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
	})
	dag := createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "producer", ScopePath: "root.producer", ParentTaskUUID: &root.UUID,
		Type:  model.TaskType(apiv2.PipelineTask_DAG),
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Pods: reconcilerTestPods(t, &apiv2.PipelineTask_TaskPod{
			Name: "producer-driver-pod", Type: apiv2.PipelineTask_DRIVER,
		}),
	})
	createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "child", ScopePath: "root.producer.child", ParentTaskUUID: &dag.UUID,
		Type:          model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:         model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		FinishedInSec: 5,
	})
	manager.taskStore = &racingTaskStore{TaskStoreInterface: manager.taskStore, taskUUID: dag.UUID}

	workflow := reconcilerTestWorkflow(run, v1alpha1.WorkflowRunning, map[string]v1alpha1.NodeStatus{
		"producer-driver-pod": {
			ID: "producer-driver-pod", Name: "producer-driver-pod", DisplayName: "producer-driver",
			Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded, BoundaryID: "root-dag",
		},
		"producer-dag": {
			ID: "producer-dag", Name: "producer-dag", DisplayName: "producer",
			Type: v1alpha1.NodeTypeDAG, Phase: v1alpha1.NodeFailed, BoundaryID: "root-dag",
		},
	})
	_, _, err := manager.reconcileStrandedTasks(context.Background(), run, workflow, false, false)
	require.NoError(t, err)

	got, err := manager.GetTask(dag.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), got.State, "the winning write must be kept")
	got, err = manager.GetTask(root.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), got.State, "the root must not fail from a rejected child state")
}

// Attempt 0 stored FAILED, then attempt 1 failed before registering its pod, so the task still
// records attempt 0. Once the Retry group has failed, the parent must fail too, rather than wait
// on an attempt that is no longer the group's last.
func TestAggregateDAGTaskStatuses_ExhaustedRetryGroupFailsParentWithOlderAttemptRecorded(t *testing.T) {
	store, manager, run := initWithOneTimeRunWithUUID(t)
	defer store.Close()
	root := createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "root", ScopePath: "root",
		Type:  model.TaskType(apiv2.PipelineTask_ROOT),
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
	})
	createReconcilerTestTask(t, store, &model.Task{
		RunUUID: run.UUID, Name: "step", ScopePath: "root.step", ParentTaskUUID: &root.UUID,
		Type:          model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:         model.TaskStatus(apiv2.PipelineTask_FAILED),
		FinishedInSec: 5,
		Pods:          reconcilerTestPods(t, &apiv2.PipelineTask_TaskPod{Name: "step-attempt-0", Type: apiv2.PipelineTask_EXECUTOR}),
	})

	workflow := reconcilerTestWorkflow(run, v1alpha1.WorkflowRunning, map[string]v1alpha1.NodeStatus{
		"step-retry": {
			ID: "step-retry", Name: "step-retry", DisplayName: "step",
			Type: v1alpha1.NodeTypeRetry, Phase: v1alpha1.NodeFailed,
			Children: []string{"step-attempt-0", "step-attempt-1"},
		},
		"step-attempt-0": {
			ID: "step-attempt-0", Name: "step-attempt-0", DisplayName: "step(0)",
			Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed, Message: "exit code 1",
		},
		"step-attempt-1": {
			ID: "step-attempt-1", Name: "step-attempt-1", DisplayName: "step(1)",
			Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed, Message: "exit code 1",
		},
	})
	evidence := scopeEvidence{nodes: workflow.ExecutionStatus().NodeStatuses()}
	_, err := manager.aggregateDAGTaskStatuses(run.UUID, 0, false, evidence)
	require.NoError(t, err)

	got, err := manager.GetTask(root.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), got.State)
}
