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

package driver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	clientmanager "github.com/kubeflow/pipelines/backend/src/v2/client_manager"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingNonParentGetTaskAPI struct {
	*kfpapi.MockAPI
	parentTaskID string
}

func (f *failingNonParentGetTaskAPI) GetTask(ctx context.Context, req *apiv2.GetTaskRequest) (*apiv2.PipelineTask, error) {
	if req.GetTaskId() != f.parentTaskID {
		return nil, fmt.Errorf("boom")
	}
	return f.MockAPI.GetTask(ctx, req)
}

type runScopedGetTaskAPI struct {
	*kfpapi.MockAPI
	parentTaskID string
}

func (f *runScopedGetTaskAPI) GetTask(ctx context.Context, req *apiv2.GetTaskRequest) (*apiv2.PipelineTask, error) {
	if req.GetTaskId() != f.parentTaskID && req.GetRunId() == "" {
		return nil, fmt.Errorf("run-scoped task lookup requires run id")
	}
	return f.MockAPI.GetTask(ctx, req)
}

func TestContainer_PostCreateErrorUpdatesExistingTask(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/componentInput.yaml")

	err := tc.Push("process-inputs")
	if err != nil {
		t.Fatalf("failed to push scope path: %v", err)
	}
	defer func() {
		_, ok := tc.Pop()
		if !ok {
			t.Fatal("failed to pop scope path")
		}
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	if err != nil {
		t.Fatalf("failed to load kubernetes executor config: %v", err)
	}
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)

	k8sClient := tc.ClientManager.K8sClient().(*k8sfake.Clientset)
	k8sClient.PrependReactor("get", "configmaps", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("boom")
	})

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	if err == nil {
		t.Fatal("expected container execution to fail")
	}
	if execution != nil && execution.TaskID == "" {
		t.Fatal("expected execution task ID to be empty or populated")
	}

	fullView := apiv2.GetRunRequest_FULL
	run, err := tc.ClientManager.KFPAPIClient().GetRun(context.Background(), &apiv2.GetRunRequest{
		RunId: tc.Run.GetRunId(),
		View:  &fullView,
	})
	if err != nil {
		t.Fatalf("failed to refresh run: %v", err)
	}
	var children []*apiv2.PipelineTask
	for _, task := range run.GetTasks() {
		if task.GetParentTaskId() == tc.RootTask.GetTaskId() {
			children = append(children, task)
		}
	}
	if len(children) != 1 {
		t.Fatalf("expected exactly one child task, got %d", len(children))
	}

	task := children[0]
	if execution != nil && execution.TaskID != "" && task.GetTaskId() != execution.TaskID {
		t.Fatalf("expected execution task ID %q, got %q", execution.TaskID, task.GetTaskId())
	}
	if task.GetState() != apiv2.PipelineTask_FAILED {
		t.Fatalf("expected failed task state, got %v", task.GetState())
	}
	if task.GetEndTime() == nil {
		t.Fatal("expected failed task to have an end time")
	}
}

func TestContainer_K8sOpPostCreateErrorUpdatesExistingTask(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/nested_k8s_pvc_outputs.yaml")

	_, nestedTask := tc.RunDagDriver("nested", tc.RootTask)
	err := tc.Push("createpvc")
	if err != nil {
		t.Fatalf("failed to push scope path: %v", err)
	}
	defer func() {
		_, ok := tc.Pop()
		if !ok {
			t.Fatal("failed to pop scope path")
		}
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	if err != nil {
		t.Fatalf("failed to load kubernetes executor config: %v", err)
	}
	opts := tc.setupContainerOptions(nestedTask, taskSpec, kubernetesExecutorConfig)

	tc.ClientManager = clientmanager.NewFakeClientManager(tc.ClientManager.K8sClient(), &failingNonParentGetTaskAPI{
		MockAPI:      tc.MockAPI,
		parentTaskID: nestedTask.GetTaskId(),
	})

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	if err == nil {
		t.Fatal("expected container execution to fail")
	}
	if execution == nil || execution.TaskID == "" {
		t.Fatal("expected failed kubernetes platform op to keep the created task ID")
	}

	fullView := apiv2.GetRunRequest_FULL
	run, err := tc.ClientManager.KFPAPIClient().GetRun(context.Background(), &apiv2.GetRunRequest{
		RunId: tc.Run.GetRunId(),
		View:  &fullView,
	})
	if err != nil {
		t.Fatalf("failed to refresh run: %v", err)
	}

	var failedTask *apiv2.PipelineTask
	for _, task := range run.GetTasks() {
		if task.GetTaskId() == execution.TaskID {
			failedTask = task
			break
		}
	}
	if failedTask == nil {
		t.Fatalf("expected to find failed task %q in run", execution.TaskID)
	}
	if failedTask.GetState() != apiv2.PipelineTask_FAILED {
		t.Fatalf("expected failed task state, got %v", failedTask.GetState())
	}
	if failedTask.GetEndTime() == nil {
		t.Fatal("expected failed task to have an end time")
	}
}

func TestContainer_CreatePVCInvalidSizeFinalizesFailedTask(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/nested_k8s_pvc_outputs.yaml")

	_, nestedTask := tc.RunDagDriver("nested", tc.RootTask)
	err := tc.Push("createpvc")
	if err != nil {
		t.Fatalf("failed to push scope path: %v", err)
	}
	defer func() {
		_, ok := tc.Pop()
		if !ok {
			t.Fatal("failed to pop scope path")
		}
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	sizeInput := taskSpec.GetInputs().GetParameters()["size"].GetRuntimeValue()
	sizeInput.Value = &pipelinespec.ValueOrRuntimeParameter_Constant{
		Constant: structpb.NewStringValue("invalid-size"),
	}
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	if err != nil {
		t.Fatalf("failed to load kubernetes executor config: %v", err)
	}
	opts := tc.setupContainerOptions(nestedTask, taskSpec, kubernetesExecutorConfig)

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	if err == nil {
		t.Fatal("expected invalid PVC size to fail")
	}
	if !strings.Contains(err.Error(), `failed to parse pvc size "invalid-size"`) {
		t.Fatalf("expected PVC size parse error, got: %v", err)
	}
	if execution == nil || execution.TaskID == "" {
		t.Fatal("expected the failed create-PVC execution to retain its task ID")
	}

	failedTask, err := tc.ClientManager.KFPAPIClient().GetTask(context.Background(), &apiv2.GetTaskRequest{
		TaskId: execution.TaskID,
		RunId:  tc.Run.GetRunId(),
	})
	if err != nil {
		t.Fatalf("failed to reload create-PVC task: %v", err)
	}
	if failedTask.GetState() != apiv2.PipelineTask_FAILED {
		t.Fatalf("expected failed task state, got %v", failedTask.GetState())
	}
	if failedTask.GetEndTime() == nil {
		t.Fatal("expected failed task to have an end time")
	}
	if !strings.Contains(failedTask.GetStatusMetadata().GetMessage(), `failed to parse pvc size "invalid-size"`) {
		t.Fatalf("expected persisted PVC size parse error, got: %q", failedTask.GetStatusMetadata().GetMessage())
	}
}

func TestContainer_K8sOpUsesRunScopedGetTaskRefresh(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/nested_k8s_pvc_outputs.yaml")

	_, nestedTask := tc.RunDagDriver("nested", tc.RootTask)
	err := tc.Push("createpvc")
	if err != nil {
		t.Fatalf("failed to push scope path: %v", err)
	}
	defer func() {
		_, ok := tc.Pop()
		if !ok {
			t.Fatal("failed to pop scope path")
		}
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	if err != nil {
		t.Fatalf("failed to load kubernetes executor config: %v", err)
	}
	opts := tc.setupContainerOptions(nestedTask, taskSpec, kubernetesExecutorConfig)

	tc.ClientManager = clientmanager.NewFakeClientManager(tc.ClientManager.K8sClient(), &runScopedGetTaskAPI{
		MockAPI:      tc.MockAPI,
		parentTaskID: nestedTask.GetTaskId(),
	})

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	if err != nil {
		t.Fatalf("expected createpvc execution to succeed, got error: %v", err)
	}
	if execution == nil || execution.TaskID == "" {
		t.Fatal("expected successful kubernetes platform op to return a task id")
	}

	task, err := tc.MockAPI.GetTask(context.Background(), &apiv2.GetTaskRequest{TaskId: execution.TaskID})
	if err != nil {
		t.Fatalf("failed to load task %q: %v", execution.TaskID, err)
	}
	if task.GetState() != apiv2.PipelineTask_SUCCEEDED {
		t.Fatalf("expected succeeded task state, got %v", task.GetState())
	}
}

// failingRegistrationAPI fails RUNNING registrations of a driver attempt a number of times and
// records the states of every task update.
type failingRegistrationAPI struct {
	kfpapi.API
	failRegistrations int
	updatedStates     []apiv2.PipelineTask_TaskState
}

func (f *failingRegistrationAPI) UpdateTask(ctx context.Context, req *apiv2.UpdateTaskRequest) (*apiv2.PipelineTask, error) {
	f.updatedStates = append(f.updatedStates, req.GetTask().GetState())
	if req.GetTask().GetState() == apiv2.PipelineTask_RUNNING && len(req.GetTask().GetPods()) > 0 && f.failRegistrations > 0 {
		f.failRegistrations--
		return nil, errors.New("apiserver unavailable")
	}
	return f.API.UpdateTask(ctx, req)
}

// CreateTask and GetTask return copies, as a real API client does, so the driver's in-memory edits
// never reach the stored row without an update.
func (f *failingRegistrationAPI) CreateTask(ctx context.Context, req *apiv2.CreateTaskRequest) (*apiv2.PipelineTask, error) {
	task, err := f.API.CreateTask(ctx, proto.Clone(req).(*apiv2.CreateTaskRequest))
	if err != nil {
		return nil, err
	}
	return proto.Clone(task).(*apiv2.PipelineTask), nil
}

func (f *failingRegistrationAPI) GetTask(ctx context.Context, req *apiv2.GetTaskRequest) (*apiv2.PipelineTask, error) {
	task, err := f.API.GetTask(ctx, req)
	if err != nil {
		return nil, err
	}
	return proto.Clone(task).(*apiv2.PipelineTask), nil
}

// A create-PVC driver that fails on a row reset for retry must register its attempt before it
// writes FAILED, since fencing rejects the terminal update otherwise. A transient registration
// failure is retried; one that keeps failing is returned, and no terminal update is sent.
func TestContainer_CreatePVCFailureOnRetryRowRegistersAttempt(t *testing.T) {
	previousBackoff := driverRegistrationBackoff
	driverRegistrationBackoff = time.Millisecond
	defer func() { driverRegistrationBackoff = previousBackoff }()

	for _, tc := range []struct {
		name              string
		failRegistrations int
		wantState         apiv2.PipelineTask_TaskState
		wantErr           string
	}{
		{"transient registration failure is retried", 1, apiv2.PipelineTask_FAILED, "at most one of pvc_name and pvc_name_suffix"},
		{"registration keeps failing", 10, apiv2.PipelineTask_RUNNING, "failed to register driver attempt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCtx := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/nested_k8s_pvc_outputs.yaml")
			_, nestedTask := testCtx.RunDagDriver("nested", testCtx.RootTask)
			require.NoError(t, testCtx.Push("createpvc"))
			defer func() {
				_, ok := testCtx.Pop()
				require.True(t, ok)
			}()

			// Setting both pvc_name and pvc_name_suffix makes createPVCTask fail before it creates
			// the task itself.
			componentSpec := testCtx.GetLast().GetComponentSpec()
			componentSpec.GetInputDefinitions().GetParameters()["pvc_name_suffix"] = &pipelinespec.ComponentInputsSpec_ParameterSpec{
				ParameterType: pipelinespec.ParameterType_STRING,
			}
			taskSpec := proto.Clone(testCtx.GetLast().GetTaskSpec()).(*pipelinespec.PipelineTaskSpec)
			for name, value := range map[string]string{"pvc_name": "data", "pvc_name_suffix": "-data"} {
				taskSpec.GetInputs().GetParameters()[name] = &pipelinespec.TaskInputsSpec_InputParameterSpec{
					Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_RuntimeValue{
						RuntimeValue: &pipelinespec.ValueOrRuntimeParameter{
							Value: &pipelinespec.ValueOrRuntimeParameter_Constant{Constant: structpb.NewStringValue(value)},
						},
					},
				}
			}
			kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(testCtx.GetLast().GetComponentSpec(), testCtx.PlatformSpec)
			require.NoError(t, err)
			opts := testCtx.setupContainerOptions(nestedTask, taskSpec, kubernetesExecutorConfig)

			resetRow, err := testCtx.MockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
				Task: &apiv2.PipelineTask{
					RunId:        opts.Run.GetRunId(),
					ParentTaskId: util.StringPointer(opts.ParentTask.GetTaskId()),
					ScopePath:    opts.ScopePath.DotNotation(),
					Name:         opts.TaskName,
					Type:         apiv2.PipelineTask_RUNTIME,
					State:        apiv2.PipelineTask_RUNNING,
				},
				RunId: opts.Run.GetRunId(),
			})
			require.NoError(t, err)

			api := &failingRegistrationAPI{API: testCtx.MockAPI, failRegistrations: tc.failRegistrations}
			testCtx.ClientManager = clientmanager.NewFakeClientManager(testCtx.ClientManager.K8sClient(), api)

			_, err = Container(context.Background(), opts, testCtx.ClientManager)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)

			got, err := testCtx.MockAPI.GetTask(context.Background(), &apiv2.GetTaskRequest{TaskId: resetRow.GetTaskId(), RunId: opts.Run.GetRunId()})
			require.NoError(t, err)
			assert.Equal(t, tc.wantState, got.GetState())
			if tc.wantState == apiv2.PipelineTask_RUNNING {
				assert.NotContains(t, api.updatedStates, apiv2.PipelineTask_FAILED, "no terminal update may follow a failed registration")
			}
		})
	}
}
