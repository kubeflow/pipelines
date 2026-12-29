// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resource

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func reconcileTestTask(t *testing.T, state apiv2.PipelineTask_TaskState, taskType apiv2.PipelineTask_TaskType, pods ...*apiv2.PipelineTask_TaskPod) *model.Task {
	t.Helper()
	podSlice, err := model.ProtoSliceToJSONSlice(pods)
	require.NoError(t, err)
	return &model.Task{Name: "oom", Type: model.TaskType(taskType), State: model.TaskStatus(state), Pods: podSlice}
}

func executorPod(name string) *apiv2.PipelineTask_TaskPod {
	return &apiv2.PipelineTask_TaskPod{Name: name, Type: apiv2.PipelineTask_EXECUTOR}
}

func driverPod(name string) *apiv2.PipelineTask_TaskPod {
	return &apiv2.PipelineTask_TaskPod{Name: name, Type: apiv2.PipelineTask_DRIVER}
}

// retryNodes builds the Argo layout of one task: a Retry group whose children are the attempts.
func retryNodes(retryState string, attempts ...util.NodeStatus) map[string]util.NodeStatus {
	nodes := map[string]util.NodeStatus{}
	retry := util.NodeStatus{ID: "retry", Type: "Retry", State: retryState}
	for i, attempt := range attempts {
		key := "attempt-" + string(rune('0'+i))
		attempt.Type = "Pod"
		nodes[key] = attempt
		retry.Children = append(retry.Children, key)
	}
	nodes["retry"] = retry
	return nodes
}

func TestExecutorFailureForTask(t *testing.T) {
	running := apiv2.PipelineTask_RUNNING
	oomMsg := "main: OOMKilled (exit code 137)"

	tests := []struct {
		name     string
		task     *model.Task
		nodes    map[string]util.NodeStatus
		resolved map[string]string
		want     bool
	}{
		{
			name: "executor pod failed and the retry group gave up",
			task: reconcileTestTask(t, running, apiv2.PipelineTask_RUNTIME, executorPod("p1")),
			nodes: retryNodes("Failed",
				util.NodeStatus{ID: "p1", State: "Failed", CreateTime: 10, FinishTime: 20, Message: oomMsg}),
			want: true,
		},
		{
			name: "executor pod errored without a retry group",
			task: reconcileTestTask(t, running, apiv2.PipelineTask_RUNTIME, executorPod("p1")),
			nodes: map[string]util.NodeStatus{
				"p1": {ID: "p1", Type: "Pod", State: "Error", CreateTime: 10, FinishTime: 20},
			},
			want: true,
		},
		{
			name: "only the last attempt counts when an older attempt failed and the newest is still running",
			task: reconcileTestTask(t, running, apiv2.PipelineTask_RUNTIME, executorPod("p1"), executorPod("p2")),
			nodes: retryNodes("Running",
				util.NodeStatus{ID: "p1", State: "Failed", CreateTime: 10, FinishTime: 20, Message: oomMsg},
				util.NodeStatus{ID: "p2", State: "Running", CreateTime: 30}),
			want: false,
		},
		{
			name: "recovered retry: older failure, newest attempt succeeded",
			task: reconcileTestTask(t, running, apiv2.PipelineTask_RUNTIME, executorPod("p1"), executorPod("p2")),
			nodes: retryNodes("Succeeded",
				util.NodeStatus{ID: "p1", State: "Failed", CreateTime: 10, FinishTime: 20, Message: oomMsg},
				util.NodeStatus{ID: "p2", State: "Succeeded", CreateTime: 30, FinishTime: 40}),
			want: false,
		},
		{
			name: "failed attempt that is not the last child of its retry group",
			task: reconcileTestTask(t, running, apiv2.PipelineTask_RUNTIME, executorPod("p1")),
			nodes: retryNodes("Running",
				util.NodeStatus{ID: "p1", State: "Failed", CreateTime: 10, FinishTime: 20},
				util.NodeStatus{ID: "other", State: "Pending", CreateTime: 30}),
			want: false,
		},
		{
			name: "failed attempt while the retry group is still retrying",
			task: reconcileTestTask(t, running, apiv2.PipelineTask_RUNTIME, executorPod("p1")),
			nodes: retryNodes("Running",
				util.NodeStatus{ID: "p1", State: "Failed", CreateTime: 10, FinishTime: 20}),
			want: false,
		},
		{
			name: "driver pod failure is not executor evidence",
			task: reconcileTestTask(t, running, apiv2.PipelineTask_RUNTIME, driverPod("d1")),
			nodes: map[string]util.NodeStatus{
				"d1": {ID: "d1", Type: "Pod", State: "Failed", CreateTime: 10, FinishTime: 20},
			},
			want: false,
		},
		{
			name: "a successful parent does not matter and nothing failed",
			task: reconcileTestTask(t, running, apiv2.PipelineTask_RUNTIME, executorPod("p1")),
			nodes: map[string]util.NodeStatus{
				"dag": {ID: "dag", Type: "DAG", State: "Succeeded", Children: []string{"p1"}},
				"p1":  {ID: "p1", Type: "Pod", State: "Running", CreateTime: 10},
			},
			want: false,
		},
		{
			name: "DAG tasks are never reconciled from a pod",
			task: reconcileTestTask(t, running, apiv2.PipelineTask_DAG, executorPod("p1")),
			nodes: map[string]util.NodeStatus{
				"p1": {ID: "p1", Type: "Pod", State: "Failed", CreateTime: 10, FinishTime: 20},
			},
			want: false,
		},
		{
			name: "task already succeeded is left alone",
			task: reconcileTestTask(t, apiv2.PipelineTask_SUCCEEDED, apiv2.PipelineTask_RUNTIME, executorPod("p1")),
			nodes: map[string]util.NodeStatus{
				"p1": {ID: "p1", Type: "Pod", State: "Failed", CreateTime: 10, FinishTime: 20},
			},
			want: false,
		},
		{
			name:  "no executor pod in the workflow yet",
			task:  reconcileTestTask(t, running, apiv2.PipelineTask_RUNTIME, executorPod("p1")),
			nodes: map[string]util.NodeStatus{},
			want:  false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := newTaskNodeIndex(tc.nodes, tc.resolved).executorFailureForTask(tc.task)
			assert.Equal(t, tc.want, ok)
			if ok {
				assert.NotEmpty(t, got.message)
				assert.Positive(t, got.finishedAt)
			}
		})
	}
}

func TestExecutorFailureForTask_UsesResolvedMessageAndFinishTime(t *testing.T) {
	task := reconcileTestTask(t, apiv2.PipelineTask_RUNNING, apiv2.PipelineTask_RUNTIME, executorPod("p1"))
	nodes := retryNodes("Failed", util.NodeStatus{ID: "p1", State: "Failed", CreateTime: 10, FinishTime: 99})
	got, ok := newTaskNodeIndex(nodes, map[string]string{"attempt-0": "main: OOMKilled (exit code 137)"}).executorFailureForTask(task)
	require.True(t, ok)
	assert.Equal(t, "main: OOMKilled (exit code 137)", got.message)
	assert.Equal(t, int64(99), got.finishedAt)
	assert.Equal(t, "p1", got.podName, "the write is fenced on the pod the evidence is about")
}

func TestExecutorFailureForTask_UnfinishedNodeFallsBackToNow(t *testing.T) {
	task := reconcileTestTask(t, apiv2.PipelineTask_RUNNING, apiv2.PipelineTask_RUNTIME, executorPod("p1"))
	// An Argo node that has no finishedAt converts to a large negative Unix time, not zero.
	nodes := map[string]util.NodeStatus{
		"p1": {ID: "p1", Type: "Pod", State: "Error", CreateTime: 10, FinishTime: time.Time{}.Unix()},
	}
	before := time.Now().Unix()
	got, ok := newTaskNodeIndex(nodes, nil).executorFailureForTask(task)
	require.True(t, ok)
	assert.GreaterOrEqual(t, got.finishedAt, before)
}

func TestLifecycleMessageSameSecondAttempts(t *testing.T) {
	task := reconcileTestTask(t, apiv2.PipelineTask_RUNNING, apiv2.PipelineTask_RUNTIME, executorPod("old"), executorPod("new"))
	nodes := map[string]util.NodeStatus{
		"first":  {ID: "old", Type: "Pod", State: "Failed", CreateTime: 10, Message: "stale"},
		"second": {ID: "new", Type: "Pod", State: "Succeeded", CreateTime: 10},
	}
	idx := newTaskNodeIndex(nodes, util.ResolveNodeLifecycleMessages(nodes))
	_, failed := idx.executorFailureForTask(task)
	require.False(t, failed)
	msg, phase, matched := idx.lifecycleMessageForTask(task, nil)
	require.True(t, matched)
	require.Equal(t, "Succeeded", phase)
	require.Empty(t, msg)
}

func reconcileTestWorkflow(runName, runUUID string, nodes map[string]v1alpha1.NodeStatus) *util.Workflow {
	return util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: v1.TypeMeta{APIVersion: "argoproj.io/v1alpha1", Kind: "Workflow"},
		ObjectMeta: v1.ObjectMeta{
			Name:        runName,
			UID:         types.UID(runUUID),
			Namespace:   "ns1",
			Labels:      map[string]string{util.LabelKeyWorkflowRunId: runUUID},
			Annotations: map[string]string{"workflows.argoproj.io/pod-name-format": "v1"},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning, Nodes: nodes},
	})
}

func TestLifecycleMessageDeepScope(t *testing.T) {
	// Sites can configure Argo for more than its default 100 levels.
	root := &model.Task{UUID: "root"}
	tasks := map[string]*model.Task{root.UUID: root}
	nodes := map[string]util.NodeStatus{}
	parent := root
	var boundary string
	for i := range 130 {
		id := "level-" + strconv.Itoa(i)
		parent = &model.Task{UUID: id, Name: id, ParentTaskUUID: &parent.UUID}
		tasks[id] = parent
		nodes[id] = util.NodeStatus{Type: "Retry", DisplayName: id, BoundaryID: boundary}
		boundary = id
	}
	resolved := map[string]string{boundary: "pending"}
	msg, _, ok := newTaskNodeIndex(nodes, resolved).lifecycleMessageForTask(parent, tasks)
	require.True(t, ok)
	require.Equal(t, "pending", msg)
	nodes["level-0"] = util.NodeStatus{Type: "Retry", DisplayName: "level-0", BoundaryID: boundary}
	_, _, ok = newTaskNodeIndex(nodes, resolved).lifecycleMessageForTask(parent, tasks)
	require.False(t, ok)
	nodes["level-0"] = util.NodeStatus{Type: "Retry", DisplayName: "level-0"}
	parent.ParentTaskUUID = &parent.UUID
	_, _, ok = newTaskNodeIndex(nodes, resolved).lifecycleMessageForTask(parent, tasks)
	require.False(t, ok)
}

func TestPersistTaskLifecycleMessagesReusesReportIndexes(t *testing.T) {
	// Compare one task with several using the same report. The incremental
	// cost should cover task data, not another copy of the workflow graph.
	check := func(t *testing.T, nodes map[string]v1alpha1.NodeStatus, task *model.Task, ancestors ...*model.Task) {
		t.Helper()
		workflow := reconcileTestWorkflow("workflow", "run", nodes)
		manager := &ResourceManager{}
		tasks := make([]*model.Task, 9)
		for i := range tasks {
			copy := *task
			copy.UUID = strconv.Itoa(i)
			tasks[i] = &copy
		}
		all := slices.Concat(ancestors, tasks)
		allocs := func(n int) float64 {
			var err error
			count := testing.AllocsPerRun(5, func() {
				err = manager.persistTaskLifecycleMessages(all[:len(ancestors)+n], workflow)
			})
			require.NoError(t, err)
			return count
		}
		perTask := (allocs(len(tasks)) - allocs(1)) / float64(len(tasks)-1)
		t.Logf("%.2f allocations per added task", perTask)
		require.Less(t, perTask, 12.0)
	}
	t.Run("shared boundaries", func(t *testing.T) {
		nodes := map[string]v1alpha1.NodeStatus{}
		var boundary string
		for i := range 24 {
			id := "level-" + strconv.Itoa(i)
			nodes[id] = v1alpha1.NodeStatus{ID: id, Type: v1alpha1.NodeTypeDAG, DisplayName: id + "(0)", BoundaryID: boundary}
			boundary = id
		}
		nodes["task"] = v1alpha1.NodeStatus{ID: "task", Type: v1alpha1.NodeTypeRetry, DisplayName: "train", BoundaryID: boundary}
		check(t, nodes, &model.Task{Name: "train"})
	})
	t.Run("shared task ancestors", func(t *testing.T) {
		nodes := map[string]v1alpha1.NodeStatus{
			"task":   {ID: "task", Type: v1alpha1.NodeTypeRetry, DisplayName: "train"},
			"driver": {ID: "driver", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeRunning},
		}
		dag := reconcileTestTask(t, apiv2.PipelineTask_RUNNING, apiv2.PipelineTask_DAG, driverPod("driver"))
		ancestors := make([]*model.Task, 128)
		for i := range ancestors {
			id := "parent-" + strconv.Itoa(i)
			ancestors[i] = &model.Task{UUID: id, Name: id, Pods: dag.Pods, Type: dag.Type}
			if i > 0 {
				ancestors[i].ParentTaskUUID = &ancestors[i-1].UUID
			}
		}
		check(t, nodes, &model.Task{Name: "train", ParentTaskUUID: &ancestors[len(ancestors)-1].UUID}, ancestors...)
	})
	t.Run("executor parents", func(t *testing.T) {
		var children []string
		for i := range 256 {
			children = append(children, "earlier-"+strconv.Itoa(i))
		}
		nodes := map[string]v1alpha1.NodeStatus{
			"retry":  {ID: "retry", Type: v1alpha1.NodeTypeRetry, Phase: v1alpha1.NodeRunning, Children: append(children, "latest")},
			"latest": {ID: "executor", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
		}
		check(t, nodes, reconcileTestTask(t, apiv2.PipelineTask_RUNNING, apiv2.PipelineTask_RUNTIME, executorPod("executor")))
	})
}

func oomedWorkflowNodes() map[string]v1alpha1.NodeStatus {
	started := v1.NewTime(time.Unix(1000, 0))
	finished := v1.NewTime(time.Unix(1060, 0))
	return map[string]v1alpha1.NodeStatus{
		"oom-retry": {
			ID: "oom-retry", Name: "oom-retry", DisplayName: "executor", Type: v1alpha1.NodeTypeRetry,
			Phase: v1alpha1.NodeFailed, Children: []string{"oom-pod"},
		},
		"oom-pod": {
			ID: "oom-pod", Name: "oom-pod", DisplayName: "executor(0)", Type: v1alpha1.NodeTypePod,
			Phase: v1alpha1.NodeFailed, Message: "main: OOMKilled (exit code 137)",
			StartedAt: started, FinishedAt: finished,
		},
	}
}

func TestReportWorkflowResource_ReconcilesRunningTaskWhenPodDied(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{executorPod("oom-pod")})
	require.NoError(t, err)
	task, err := store.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1", RunUUID: run.UUID, Name: "oom", DisplayName: "oom",
		Type: model.TaskType(apiv2.PipelineTask_RUNTIME), State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Fingerprint: "fp-oom", Pods: pods, TypeAttrs: model.JSONData{},
		StateHistory: model.JSONSlice{}, InputParameters: model.JSONSlice{}, OutputParameters: model.JSONSlice{},
	})
	require.NoError(t, err)

	workflow := reconcileTestWorkflow(run.K8SName, run.UUID, oomedWorkflowNodes())
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)

	got, err := manager.GetTask(task.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), got.State)
	assert.Equal(t, int64(1060), got.FinishedInSec)
	meta, err := model.JSONDataToProtoMessage(got.StatusMetadata, func() *apiv2.PipelineTask_StatusMetadata {
		return &apiv2.PipelineTask_StatusMetadata{}
	})
	require.NoError(t, err)
	assert.Equal(t, "main: OOMKilled (exit code 137)", meta.GetMessage())
	require.NotNil(t, got.LifecycleMessage, "lifecycle diagnostics stay attached to the failed attempt")
}

// failingUpdateIfAttemptTaskStore wraps a real TaskStoreInterface and injects an error from
// UpdateTaskIfAttempt for one task, to reproduce an API-server-side write failure while
// reconciling that task's failure ([P2] on identify-root-wrapper-by-structure: a reconciliation
// error must not be discarded, since ReportWorkflow can delete the workflow right after this
// call once PersistedFinalState() is set, and the persistence agent then stops retrying).
type failingUpdateIfAttemptTaskStore struct {
	storage.TaskStoreInterface
	failForTaskUUID string
	err             error
}

func (f *failingUpdateIfAttemptTaskStore) UpdateTaskIfAttempt(guard storage.TaskAttemptGuard, task *model.Task) (*model.Task, bool, error) {
	if task.UUID == f.failForTaskUUID {
		return nil, false, f.err
	}
	return f.TaskStoreInterface.UpdateTaskIfAttempt(guard, task)
}

// TestReportWorkflowResource_ReconciliationErrorIsNotSwallowed locks in Jeff's [P2] finding: a
// reconciliation write failure (e.g. the API server having an outage) must propagate out of
// ReportWorkflowResource instead of being logged and discarded, so the caller cannot mark the
// workflow persisted or delete it while this task's FAILED transition is still outstanding. Left
// RUNNING and reachable, the task gets another chance on the next reconciliation pass; deleted
// along with the workflow, it never would.
func TestReportWorkflowResource_ReconciliationErrorIsNotSwallowed(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{executorPod("oom-pod")})
	require.NoError(t, err)
	task, err := store.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1", RunUUID: run.UUID, Name: "oom", DisplayName: "oom",
		Type: model.TaskType(apiv2.PipelineTask_RUNTIME), State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Fingerprint: "fp-oom", Pods: pods, TypeAttrs: model.JSONData{},
		StateHistory: model.JSONSlice{}, InputParameters: model.JSONSlice{}, OutputParameters: model.JSONSlice{},
	})
	require.NoError(t, err)

	injectedErr := errors.New("injected API server outage")
	manager.taskStore = &failingUpdateIfAttemptTaskStore{
		TaskStoreInterface: manager.taskStore,
		failForTaskUUID:    task.UUID,
		err:                injectedErr,
	}

	workflow := reconcileTestWorkflow(run.K8SName, run.UUID, oomedWorkflowNodes())
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.Error(t, err, "a reconciliation failure must not be swallowed as success")
	assert.ErrorContains(t, err, injectedErr.Error())

	got, getErr := manager.GetTask(task.UUID)
	require.NoError(t, getErr)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), got.State,
		"task must stay RUNNING so the next reconciliation pass can still retry it")
}

func TestReportWorkflowResource_ReconcileDoesNotOverwriteSucceededTask(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{executorPod("oom-pod")})
	require.NoError(t, err)
	task, err := store.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1", RunUUID: run.UUID, Name: "oom", DisplayName: "oom",
		Type: model.TaskType(apiv2.PipelineTask_RUNTIME), State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		Fingerprint: "fp-oom-ok", Pods: pods, TypeAttrs: model.JSONData{},
		StateHistory: model.JSONSlice{}, InputParameters: model.JSONSlice{}, OutputParameters: model.JSONSlice{},
	})
	require.NoError(t, err)

	workflow := reconcileTestWorkflow(run.K8SName, run.UUID, oomedWorkflowNodes())
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)

	got, err := manager.GetTask(task.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), got.State)
}

func createRunningTaskWithExecutorPod(t *testing.T, store *FakeClientManager, runUUID, podName string) *model.Task {
	t.Helper()
	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{executorPod(podName)})
	require.NoError(t, err)
	task, err := store.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1", RunUUID: runUUID, Name: "oom", DisplayName: "oom",
		Type: model.TaskType(apiv2.PipelineTask_RUNTIME), State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Fingerprint: "fp-" + podName, Pods: pods, TypeAttrs: model.JSONData{},
		StateHistory: model.JSONSlice{}, InputParameters: model.JSONSlice{}, OutputParameters: model.JSONSlice{},
	})
	require.NoError(t, err)
	return task
}

// The report that carries the old failure was read before RetryRun reset the task. Writing it
// afterwards would fail the new attempt with the old attempt's message and finish time.
func TestReconcileTaskFailure_DoesNotFailARetryThatResetTheTask(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	task := createRunningTaskWithExecutorPod(t, store, run.UUID, "oom-pod")
	staleSnapshot, err := manager.GetTask(task.UUID)
	require.NoError(t, err)

	require.NoError(t, store.TaskStore().ResetTasksForRetry(run.UUID, run.RetryGeneration, []string{task.UUID}))

	nodes := reconcileTestWorkflow(run.K8SName, run.UUID, oomedWorkflowNodes()).ExecutionStatus().NodeStatuses()
	applied, err := manager.reconcileTaskFailure(staleSnapshot, newTaskNodeIndex(nodes, util.ResolveNodeLifecycleMessages(nodes)))
	require.NoError(t, err)
	assert.False(t, applied)

	got, err := manager.GetTask(task.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), got.State)
	assert.Zero(t, got.FinishedInSec)
	assert.Nil(t, got.StatusMetadata)
}

func TestReconcileTaskFailure_DoesNotFailANewerAttemptOnAnotherPod(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	task := createRunningTaskWithExecutorPod(t, store, run.UUID, "oom-pod")
	staleSnapshot, err := manager.GetTask(task.UUID)
	require.NoError(t, err)

	// The retried attempt recorded its own executor pod after the report was read.
	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{executorPod("oom-pod"), executorPod("oom-pod-retry")})
	require.NoError(t, err)
	_, err = store.TaskStore().UpdateTask(&model.Task{UUID: task.UUID, Pods: pods})
	require.NoError(t, err)

	nodes := reconcileTestWorkflow(run.K8SName, run.UUID, oomedWorkflowNodes()).ExecutionStatus().NodeStatuses()
	applied, err := manager.reconcileTaskFailure(staleSnapshot, newTaskNodeIndex(nodes, util.ResolveNodeLifecycleMessages(nodes)))
	require.NoError(t, err)
	assert.False(t, applied)

	got, err := manager.GetTask(task.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), got.State)
}

// Before the launcher records its executor pod, the stored task only knows the driver pod. With
// no executor pod there is nothing to tie the dead pod to, so the task is left alone.
func TestReportWorkflowResource_DriverOnlyTaskStaysRunning(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{driverPod("oom-driver")})
	require.NoError(t, err)
	task, err := store.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1", RunUUID: run.UUID, Name: "oom", DisplayName: "oom",
		Type: model.TaskType(apiv2.PipelineTask_RUNTIME), State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Fingerprint: "fp-driver-only", Pods: pods, TypeAttrs: model.JSONData{},
		StateHistory: model.JSONSlice{}, InputParameters: model.JSONSlice{}, OutputParameters: model.JSONSlice{},
	})
	require.NoError(t, err)

	workflow := reconcileTestWorkflow(run.K8SName, run.UUID, oomedWorkflowNodes())
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)

	got, err := manager.GetTask(task.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), got.State)
}

func decodeStatusMetadata(t *testing.T, data model.JSONData) *apiv2.PipelineTask_StatusMetadata {
	t.Helper()
	got, err := model.JSONDataToProtoMessage(data, func() *apiv2.PipelineTask_StatusMetadata {
		return &apiv2.PipelineTask_StatusMetadata{}
	})
	require.NoError(t, err)
	return got
}

func TestFailureStatusMetadata(t *testing.T) {
	withPlugin, err := model.ProtoMessageToJSONData(&apiv2.PipelineTask_StatusMetadata{
		Message:          "earlier message",
		CustomProperties: map[string]*structpb.Value{"owner": structpb.NewStringValue("plugin-a")},
	})
	require.NoError(t, err)

	t.Run("no existing metadata gives a message only", func(t *testing.T) {
		got, err := failureStatusMetadata(nil, "OOMKilled")
		require.NoError(t, err)
		assert.Equal(t, "OOMKilled", decodeStatusMetadata(t, got).GetMessage())
		assert.Empty(t, decodeStatusMetadata(t, got).GetCustomProperties())
	})
	t.Run("custom properties survive and the message is replaced", func(t *testing.T) {
		got, err := failureStatusMetadata(withPlugin, "OOMKilled")
		require.NoError(t, err)
		decoded := decodeStatusMetadata(t, got)
		assert.Equal(t, "OOMKilled", decoded.GetMessage())
		assert.Equal(t, "plugin-a", decoded.GetCustomProperties()["owner"].GetStringValue())
	})
}

func TestReportWorkflowResource_ReconcilePreservesCustomProperties(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{executorPod("oom-pod")})
	require.NoError(t, err)
	withPlugin, err := model.ProtoMessageToJSONData(&apiv2.PipelineTask_StatusMetadata{
		CustomProperties: map[string]*structpb.Value{"owner": structpb.NewStringValue("plugin-a")},
	})
	require.NoError(t, err)
	task, err := store.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1", RunUUID: run.UUID, Name: "oom", DisplayName: "oom",
		Type: model.TaskType(apiv2.PipelineTask_RUNTIME), State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Fingerprint: "fp-props", Pods: pods, StatusMetadata: withPlugin, TypeAttrs: model.JSONData{},
		StateHistory: model.JSONSlice{}, InputParameters: model.JSONSlice{}, OutputParameters: model.JSONSlice{},
	})
	require.NoError(t, err)

	workflow := reconcileTestWorkflow(run.K8SName, run.UUID, oomedWorkflowNodes())
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)

	got, err := manager.GetTask(task.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), got.State)
	metadata := decodeStatusMetadata(t, got.StatusMetadata)
	assert.Equal(t, "main: OOMKilled (exit code 137)", metadata.GetMessage())
	assert.Equal(t, "plugin-a", metadata.GetCustomProperties()["owner"].GetStringValue())
}
