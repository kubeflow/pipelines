// Copyright 2023 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package component

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/client_manager"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/structpb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

var addNumbersComponent = &pipelinespec.ComponentSpec{
	Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "add"},
	InputDefinitions: &pipelinespec.ComponentInputsSpec{
		Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
			"a": {ParameterType: pipelinespec.ParameterType_NUMBER_INTEGER, DefaultValue: structpb.NewNumberValue(5)},
			"b": {ParameterType: pipelinespec.ParameterType_NUMBER_INTEGER},
		},
	},
	OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
		Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
			"Output": {ParameterType: pipelinespec.ParameterType_NUMBER_INTEGER},
		},
	},
}

type finalizationFailureAPI struct {
	kfpapi.API
	updateTasksBulkErr error
	updateTaskErr      error
	getRunErr          error
	updateStatusesErr  error
}

// captureBulkUpdateAPI records the most recent UpdateTasksBulk request so a
// test can assert exactly what the batch flush persisted.
type captureBulkUpdateAPI struct {
	kfpapi.API
	lastBulkUpdate *apiv2.UpdateTasksBulkRequest
}

func (api *captureBulkUpdateAPI) UpdateTasksBulk(
	ctx context.Context,
	req *apiv2.UpdateTasksBulkRequest,
) (*apiv2.UpdateTasksBulkResponse, error) {
	api.lastBulkUpdate = req
	return api.API.UpdateTasksBulk(ctx, req)
}

func (api *finalizationFailureAPI) UpdateTasksBulk(
	ctx context.Context,
	req *apiv2.UpdateTasksBulkRequest,
) (*apiv2.UpdateTasksBulkResponse, error) {
	if api.updateTasksBulkErr != nil {
		return nil, api.updateTasksBulkErr
	}
	return api.API.UpdateTasksBulk(ctx, req)
}

func (api *finalizationFailureAPI) UpdateTask(
	ctx context.Context,
	req *apiv2.UpdateTaskRequest,
) (*apiv2.PipelineTask, error) {
	if api.updateTaskErr != nil {
		return nil, api.updateTaskErr
	}
	return api.API.UpdateTask(ctx, req)
}

func (api *finalizationFailureAPI) GetRun(
	ctx context.Context,
	req *apiv2.GetRunRequest,
) (*apiv2.Run, error) {
	if api.getRunErr != nil {
		return nil, api.getRunErr
	}
	return api.API.GetRun(ctx, req)
}

func (api *finalizationFailureAPI) UpdateStatuses(
	ctx context.Context,
	run *apiv2.Run,
	pipelineSpec *structpb.Struct,
	currentTask *apiv2.PipelineTask,
) error {
	if api.updateStatusesErr != nil {
		return api.updateStatusesErr
	}
	return api.API.UpdateStatuses(ctx, run, pipelineSpec, currentTask)
}

func TestFinalizeExecutionReturnsPersistenceFailures(t *testing.T) {
	tests := []struct {
		name               string
		executionErr       error
		updateTasksBulkErr error
		updateTaskErr      error
		getRunErr          error
		updateStatusesErr  error
		expectedErrors     []string
		// expectNotSucceeded asserts the persisted task is no longer SUCCEEDED
		// after a finalization failure that still managed to force a FAILED update.
		expectNotSucceeded bool
	}{
		{
			name:               "executor failure",
			executionErr:       errors.New("executor failed"),
			expectedErrors:     []string{"executor failed"},
			expectNotSucceeded: true,
		},
		{
			name:               "executor and batch flush failure",
			executionErr:       errors.New("executor failed"),
			updateTasksBulkErr: errors.New("flush failed"),
			expectedErrors:     []string{"executor failed", "flush failed"},
			expectNotSucceeded: true,
		},
		{
			name:               "batch flush",
			updateTasksBulkErr: errors.New("flush failed"),
			expectedErrors:     []string{"failed to flush batch updates", "flush failed"},
			expectNotSucceeded: true,
		},
		{
			name:               "batch flush and fallback update",
			updateTasksBulkErr: errors.New("flush failed"),
			updateTaskErr:      errors.New("fallback failed"),
			expectedErrors:     []string{"flush failed", "failed to persist task", "fallback failed"},
		},
		{
			name:               "run refresh",
			getRunErr:          errors.New("refresh failed"),
			expectedErrors:     []string{"failed to refresh run", "refresh failed"},
			expectNotSucceeded: true,
		},
		{
			name:               "status propagation",
			updateStatusesErr:  errors.New("propagation failed"),
			expectedErrors:     []string{"failed to update statuses", "propagation failed"},
			expectNotSucceeded: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			baseAPI := kfpapi.NewMockAPI()
			run := &apiv2.Run{
				RunId: "run",
				PipelineSource: &apiv2.Run_PipelineSpec{
					PipelineSpec: &structpb.Struct{},
				},
			}
			baseAPI.AddRun(run)
			task := &apiv2.PipelineTask{
				TaskId: "task",
				RunId:  run.GetRunId(),
				State:  apiv2.PipelineTask_SUCCEEDED,
				StatusMetadata: &apiv2.PipelineTask_StatusMetadata{
					CustomProperties: map[string]*structpb.Value{
						"driver_logs_uri": structpb.NewStringValue("s3://pipeline-root/driver-logs.txt"),
						"unrelated":       structpb.NewBoolValue(true),
					},
				},
			}
			_, err := baseAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
				Task:  task,
				RunId: run.GetRunId(),
			})
			require.NoError(t, err)

			failingAPI := &finalizationFailureAPI{
				API:                baseAPI,
				updateTasksBulkErr: test.updateTasksBulkErr,
				updateTaskErr:      test.updateTaskErr,
				getRunErr:          test.getRunErr,
				updateStatusesErr:  test.updateStatusesErr,
			}
			launcher := &LauncherV2{
				options: LauncherV2Options{
					Run:  run,
					Task: task,
				},
				clientManager: client_manager.NewFakeClientManager(fake.NewSimpleClientset(), failingAPI),
				pipelineSpec:  &structpb.Struct{},
				batchUpdater:  NewBatchUpdater(),
			}

			err = launcher.finalizeExecution(context.Background(), test.executionErr)

			require.Error(t, err)
			for _, expectedError := range test.expectedErrors {
				assert.Contains(t, err.Error(), expectedError)
			}
			if test.expectNotSucceeded {
				persistedTask, getErr := baseAPI.GetTask(context.Background(), &apiv2.GetTaskRequest{
					TaskId: task.GetTaskId(),
					RunId:  run.GetRunId(),
				})
				require.NoError(t, getErr)
				assert.NotEqual(t, apiv2.PipelineTask_SUCCEEDED, persistedTask.GetState())
				assert.Equal(t, apiv2.PipelineTask_FAILED, persistedTask.GetState())
				assert.NotEmpty(t, persistedTask.GetStatusMetadata().GetMessage())
				// Check the API JSON fields consumed by the System Logs lookup.
				encoded, marshalErr := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(persistedTask)
				require.NoError(t, marshalErr)
				var response map[string]interface{}
				require.NoError(t, json.Unmarshal(encoded, &response))
				metadata := response["status_metadata"].(map[string]interface{})
				assert.Equal(t, map[string]interface{}{
					"driver_logs_uri": "s3://pipeline-root/driver-logs.txt",
					"unrelated":       true,
				}, metadata["custom_properties"])
			}
		})
	}
}

// TestFinalizeExecutionClearsDebugPauseProperties reproduces the stale-barrier
// bug: the launcher's in-memory task can still carry debug-pause custom
// properties (published at a barrier whose best-effort ClearBarrier was lost
// or overwritten), and the final batched update replaces StatusMetadata
// wholesale. finalizeExecution writes the keys in their cleared state on the
// final update, while leaving unrelated custom properties intact.
func TestFinalizeExecutionClearsDebugPauseProperties(t *testing.T) {
	t.Setenv(envKFPDebugPauseBefore, "true")
	baseAPI := kfpapi.NewMockAPI()
	run := &apiv2.Run{
		RunId: "run",
		PipelineSource: &apiv2.Run_PipelineSpec{
			PipelineSpec: &structpb.Struct{},
		},
	}
	baseAPI.AddRun(run)
	task := &apiv2.PipelineTask{
		TaskId: "task",
		RunId:  run.GetRunId(),
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{
			CustomProperties: map[string]*structpb.Value{
				customPropDebugPauseBarrier:         structpb.NewStringValue("before"),
				customPropDebugPauseResumeRequested: structpb.NewStringValue("true"),
				"unrelated_property":                structpb.NewStringValue("keep-me"),
			},
		},
	}
	_, err := baseAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		Task:  task,
		RunId: run.GetRunId(),
	})
	require.NoError(t, err)

	capturingAPI := &captureBulkUpdateAPI{API: baseAPI}
	launcher := &LauncherV2{
		options: LauncherV2Options{
			Run:  run,
			Task: task,
		},
		clientManager: client_manager.NewFakeClientManager(fake.NewSimpleClientset(), capturingAPI),
		pipelineSpec:  &structpb.Struct{},
		batchUpdater:  NewBatchUpdater(),
	}

	// finalizeExecution may return a downstream error (status propagation
	// needs a full pipeline spec) - what matters is the batched task update
	// it flushed first.
	launcher.debugPauseCfg = NewDebugPauseConfigFromEnv()
	_ = launcher.finalizeExecution(context.Background(), nil)

	require.NotNil(t, capturingAPI.lastBulkUpdate, "finalization must flush a task update")
	flushedTask := capturingAPI.lastBulkUpdate.GetTasks()[task.GetTaskId()]
	require.NotNil(t, flushedTask)
	props := flushedTask.GetStatusMetadata().GetCustomProperties()
	assert.Equal(t, string(debugPauseBarrierNone), props[customPropDebugPauseBarrier].GetStringValue(),
		"finished task's barrier must be explicitly cleared")
	assert.Equal(t, "false", props[customPropDebugPauseResumeRequested].GetStringValue(),
		"finished task's resume flag must be explicitly cleared")
	assert.Equal(t, "keep-me", props["unrelated_property"].GetStringValue(), "unrelated custom properties must survive the clear")
}

// TestFinalizeExecutionClearsDebugPauseProperties_NilStatusMetadata covers the
// hole in a purely in-memory strip: when the launcher's task snapshot has nil
// StatusMetadata, deleting keys is a no-op and the final write's nil metadata
// means "leave unchanged" to the task store - so a stale barrier persisted by
// the API (e.g. via a lost ClearBarrier) would survive on a finished task.
// The final update must carry the pause keys explicitly cleared instead.
func TestFinalizeExecutionClearsDebugPauseProperties_NilStatusMetadata(t *testing.T) {
	t.Setenv(envKFPDebugPauseBefore, "true")
	baseAPI := kfpapi.NewMockAPI()
	run := &apiv2.Run{
		RunId: "run",
		PipelineSource: &apiv2.Run_PipelineSpec{
			PipelineSpec: &structpb.Struct{},
		},
	}
	baseAPI.AddRun(run)
	// The persisted record already carries a stale barrier; the launcher's
	// in-memory task has no StatusMetadata at all.
	task := &apiv2.PipelineTask{
		TaskId: "task",
		RunId:  run.GetRunId(),
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{
			CustomProperties: map[string]*structpb.Value{
				customPropDebugPauseBarrier:         structpb.NewStringValue("before"),
				customPropDebugPauseResumeRequested: structpb.NewStringValue("true"),
			},
		},
	}
	_, err := baseAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		Task:  task,
		RunId: run.GetRunId(),
	})
	require.NoError(t, err)

	inMemoryTask := &apiv2.PipelineTask{
		TaskId: task.GetTaskId(),
		RunId:  run.GetRunId(),
		// StatusMetadata deliberately nil: the in-memory snapshot never saw
		// the barrier state the record holds.
	}
	capturingAPI := &captureBulkUpdateAPI{API: baseAPI}
	launcher := &LauncherV2{
		options: LauncherV2Options{
			Run:  run,
			Task: inMemoryTask,
		},
		clientManager: client_manager.NewFakeClientManager(fake.NewSimpleClientset(), capturingAPI),
		pipelineSpec:  &structpb.Struct{},
		batchUpdater:  NewBatchUpdater(),
	}

	launcher.debugPauseCfg = NewDebugPauseConfigFromEnv()
	_ = launcher.finalizeExecution(context.Background(), nil)

	require.NotNil(t, capturingAPI.lastBulkUpdate, "finalization must flush a task update")
	flushedTask := capturingAPI.lastBulkUpdate.GetTasks()[inMemoryTask.GetTaskId()]
	require.NotNil(t, flushedTask)
	props := flushedTask.GetStatusMetadata().GetCustomProperties()
	assert.Equal(t, string(debugPauseBarrierNone), props[customPropDebugPauseBarrier].GetStringValue(),
		"nil in-memory metadata must still write an explicitly cleared barrier")
	assert.Equal(t, "false", props[customPropDebugPauseResumeRequested].GetStringValue(),
		"nil in-memory metadata must still write an explicitly cleared resume flag")
}

// TestFinalizeExecutionClearsDebugPauseProperties_OnExecutorFailure covers the
// interaction between the debug-pause clear and failure-path StatusMetadata
// preservation: when a task fails while parked (e.g. resumed out of an
// on_error barrier and finalized with the executor error), the final write
// must set the failure Message AND clear the pause keys, while preserving
// unrelated custom properties like driver_logs_uri. Now that the failure path
// retains StatusMetadata instead of replacing it wholesale, the pause-key
// clear is the only thing preventing a failed task from staying marked paused.
func TestFinalizeExecutionClearsDebugPauseProperties_OnExecutorFailure(t *testing.T) {
	t.Setenv(envKFPDebugPauseOnError, "true")
	baseAPI := kfpapi.NewMockAPI()
	run := &apiv2.Run{
		RunId: "run",
		PipelineSource: &apiv2.Run_PipelineSpec{
			PipelineSpec: &structpb.Struct{},
		},
	}
	baseAPI.AddRun(run)
	task := &apiv2.PipelineTask{
		TaskId: "task",
		RunId:  run.GetRunId(),
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{
			CustomProperties: map[string]*structpb.Value{
				customPropDebugPauseBarrier:         structpb.NewStringValue("on_error"),
				customPropDebugPauseResumeRequested: structpb.NewStringValue("true"),
				"driver_logs_uri":                   structpb.NewStringValue("s3://pipeline-root/driver-logs.txt"),
			},
		},
	}
	_, err := baseAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		Task:  task,
		RunId: run.GetRunId(),
	})
	require.NoError(t, err)

	capturingAPI := &captureBulkUpdateAPI{API: baseAPI}
	launcher := &LauncherV2{
		options: LauncherV2Options{
			Run:  run,
			Task: task,
		},
		clientManager: client_manager.NewFakeClientManager(fake.NewSimpleClientset(), capturingAPI),
		pipelineSpec:  &structpb.Struct{},
		batchUpdater:  NewBatchUpdater(),
	}

	launcher.debugPauseCfg = NewDebugPauseConfigFromEnv()
	_ = launcher.finalizeExecution(context.Background(), errors.New("executor failed"))

	require.NotNil(t, capturingAPI.lastBulkUpdate, "finalization must flush a task update")
	flushedTask := capturingAPI.lastBulkUpdate.GetTasks()[task.GetTaskId()]
	require.NotNil(t, flushedTask)
	assert.Equal(t, apiv2.PipelineTask_FAILED, flushedTask.GetState())
	assert.Equal(t, "executor failed", flushedTask.GetStatusMetadata().GetMessage())
	props := flushedTask.GetStatusMetadata().GetCustomProperties()
	assert.Equal(t, string(debugPauseBarrierNone), props[customPropDebugPauseBarrier].GetStringValue(),
		"a failed task must not stay marked paused")
	assert.Equal(t, "false", props[customPropDebugPauseResumeRequested].GetStringValue(),
		"the resume flag must be explicitly cleared")
	assert.Equal(t, "s3://pipeline-root/driver-logs.txt", props["driver_logs_uri"].GetStringValue(),
		"unrelated custom properties must survive the failure path")
}

func TestPropagateOutputsUpDAGForTask_UsesExplicitDependencies(t *testing.T) {
	pipelineSpec := &pipelinespec.PipelineSpec{
		Root: &pipelinespec.ComponentSpec{
			Implementation: &pipelinespec.ComponentSpec_Dag{
				Dag: &pipelinespec.DagSpec{
					Tasks: map[string]*pipelinespec.PipelineTaskSpec{
						"worker": {
							TaskInfo:     &pipelinespec.PipelineTaskInfo{Name: "worker"},
							ComponentRef: &pipelinespec.ComponentRef{Name: "worker-comp"},
						},
					},
					Outputs: &pipelinespec.DagOutputsSpec{
						Parameters: map[string]*pipelinespec.DagOutputsSpec_DagOutputParameterSpec{
							"pipeline-output": {
								Kind: &pipelinespec.DagOutputsSpec_DagOutputParameterSpec_ValueFromParameter{
									ValueFromParameter: &pipelinespec.DagOutputsSpec_ParameterSelectorSpec{
										ProducerSubtask:    "worker",
										OutputParameterKey: "result",
									},
								},
							},
						},
					},
				},
			},
			OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
				Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
					"pipeline-output": {ParameterType: pipelinespec.ParameterType_STRING},
				},
			},
		},
		Components: map[string]*pipelinespec.ComponentSpec{
			"worker-comp": {
				Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "worker"},
				OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
					Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
						"result": {ParameterType: pipelinespec.ParameterType_STRING},
					},
				},
			},
		},
	}
	pipelineSpecStruct, err := pipelineSpecToStruct(t, pipelineSpec)
	require.NoError(t, err)
	scopePath, err := util.ScopePathFromStringPathWithNewTask(pipelineSpecStruct, "root", "worker")
	require.NoError(t, err)

	run := &apiv2.Run{RunId: "run-id"}
	rootTask := &apiv2.PipelineTask{
		TaskId:    "root-task",
		RunId:     run.GetRunId(),
		Name:      "root",
		State:     apiv2.PipelineTask_RUNNING,
		Type:      apiv2.PipelineTask_DAG,
		ScopePath: "root",
	}
	childTask := &apiv2.PipelineTask{
		TaskId:    "worker-task",
		RunId:     run.GetRunId(),
		Name:      "worker",
		State:     apiv2.PipelineTask_SUCCEEDED,
		Type:      apiv2.PipelineTask_RUNTIME,
		ScopePath: scopePath.DotNotation(),
		Outputs: &apiv2.PipelineTask_InputOutputs{
			Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
				ParameterKey: "result",
				Value:        structpb.NewStringValue("done"),
				Type:         apiv2.IOType_OUTPUT,
				Producer:     &apiv2.IOProducer{TaskName: "worker"},
			}},
		},
	}

	mockAPI := kfpapi.NewMockAPI()
	mockAPI.AddRun(run)
	_, err = mockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run.GetRunId(),
		Task:  rootTask,
	})
	require.NoError(t, err)
	_, err = mockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run.GetRunId(),
		Task:  childTask,
	})
	require.NoError(t, err)

	clientManager := client_manager.NewFakeClientManager(fake.NewClientset(), mockAPI)
	err = PropagateOutputsUpDAGForTask(context.Background(), OutputPropagationOptions{
		Run:          run,
		Task:         childTask,
		ParentTask:   rootTask,
		ScopePath:    scopePath,
		PipelineSpec: pipelineSpecStruct,
	}, clientManager)
	require.NoError(t, err)

	updatedRootTask, err := mockAPI.GetTask(context.Background(), &apiv2.GetTaskRequest{
		TaskId: rootTask.GetTaskId(),
		RunId:  run.GetRunId(),
	})
	require.NoError(t, err)
	require.Len(t, updatedRootTask.GetOutputs().GetParameters(), 1)

	outputParam := updatedRootTask.GetOutputs().GetParameters()[0]
	assert.Equal(t, "pipeline-output", outputParam.GetParameterKey())
	assert.Equal(t, "done", outputParam.GetValue().GetStringValue())
	assert.Equal(t, apiv2.IOType_OUTPUT, outputParam.GetType())
	require.NotNil(t, outputParam.GetProducer())
	assert.Equal(t, "worker", outputParam.GetProducer().GetTaskName())
}

func TestPropagateOutputsUpDAGForTask_OmitsLinksPersistedByPriorAttempt(t *testing.T) {
	pipelineSpec := &pipelinespec.PipelineSpec{
		Root: &pipelinespec.ComponentSpec{
			Implementation: &pipelinespec.ComponentSpec_Dag{
				Dag: &pipelinespec.DagSpec{
					Tasks: map[string]*pipelinespec.PipelineTaskSpec{
						"worker": {
							TaskInfo:     &pipelinespec.PipelineTaskInfo{Name: "worker"},
							ComponentRef: &pipelinespec.ComponentRef{Name: "worker-comp"},
						},
					},
					Outputs: &pipelinespec.DagOutputsSpec{
						Artifacts: map[string]*pipelinespec.DagOutputsSpec_DagOutputArtifactSpec{
							"pipeline-model": {
								ArtifactSelectors: []*pipelinespec.DagOutputsSpec_ArtifactSelectorSpec{{
									ProducerSubtask:   "worker",
									OutputArtifactKey: "model",
								}},
							},
						},
					},
				},
			},
			OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
				Artifacts: map[string]*pipelinespec.ComponentOutputsSpec_ArtifactSpec{
					"pipeline-model": {IsArtifactList: true},
				},
			},
		},
		Components: map[string]*pipelinespec.ComponentSpec{
			"worker-comp": {
				Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "worker"},
				OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
					Artifacts: map[string]*pipelinespec.ComponentOutputsSpec_ArtifactSpec{
						"model": {IsArtifactList: true},
					},
				},
			},
		},
	}
	pipelineSpecStruct, err := pipelineSpecToStruct(t, pipelineSpec)
	require.NoError(t, err)
	scopePath, err := util.ScopePathFromStringPathWithNewTask(pipelineSpecStruct, "root", "worker")
	require.NoError(t, err)

	run := &apiv2.Run{RunId: "run-retry"}
	parentTask := &apiv2.PipelineTask{
		TaskId:    "root-task",
		RunId:     run.GetRunId(),
		Name:      "root",
		State:     apiv2.PipelineTask_RUNNING,
		Type:      apiv2.PipelineTask_DAG,
		ScopePath: "root",
	}
	childTask := &apiv2.PipelineTask{
		TaskId:       "worker-task",
		RunId:        run.GetRunId(),
		Name:         "worker",
		State:        apiv2.PipelineTask_SUCCEEDED,
		Type:         apiv2.PipelineTask_RUNTIME,
		ScopePath:    scopePath.DotNotation(),
		ParentTaskId: util.StringPointer(parentTask.GetTaskId()),
	}

	baseAPI := kfpapi.NewMockAPI()
	mockAPI := &uniqueLinkEnforcingMockAPI{MockAPI: baseAPI, seen: map[string]struct{}{}}
	mockAPI.AddRun(run)
	_, err = mockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run.GetRunId(),
		Task:  parentTask,
	})
	require.NoError(t, err)
	_, err = mockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run.GetRunId(),
		Task:  childTask,
	})
	require.NoError(t, err)

	const (
		priorArtifactID   = "artifact-prior-attempt"
		currentArtifactID = "artifact-current-attempt"
	)
	for _, artifactID := range []string{priorArtifactID, currentArtifactID} {
		_, err = mockAPI.CreateArtifact(context.Background(), &apiv2.CreateArtifactRequest{
			Artifact:    &apiv2.Artifact{ArtifactId: artifactID, Name: "model", Uri: util.StringPointer("s3://bucket/" + artifactID)},
			TaskId:      childTask.GetTaskId(),
			RunId:       run.GetRunId(),
			ProducerKey: "model",
		})
		require.NoError(t, err)
	}
	_, err = mockAPI.CreateArtifactTasks(context.Background(), &apiv2.CreateArtifactTasksBulkRequest{
		ArtifactTasks: []*apiv2.ArtifactTask{{
			ArtifactId: priorArtifactID,
			TaskId:     parentTask.GetTaskId(),
			RunId:      run.GetRunId(),
			Key:        "pipeline-model",
			Type:       apiv2.IOType_OUTPUT,
			Producer:   &apiv2.IOProducer{TaskName: "worker"},
		}},
	})
	require.NoError(t, err)

	clientManager := client_manager.NewFakeClientManager(fake.NewClientset(), mockAPI)
	err = PropagateOutputsUpDAGForTask(context.Background(), OutputPropagationOptions{
		Run:          run,
		Task:         childTask,
		ParentTask:   parentTask,
		ScopePath:    scopePath,
		PipelineSpec: pipelineSpecStruct,
	}, clientManager)
	require.NoError(t, err)

	updatedParent, err := mockAPI.GetTask(context.Background(), &apiv2.GetTaskRequest{
		TaskId: parentTask.GetTaskId(),
		RunId:  run.GetRunId(),
	})
	require.NoError(t, err)
	require.Len(t, updatedParent.GetOutputs().GetArtifacts(), 1)
	artifacts := updatedParent.GetOutputs().GetArtifacts()[0].GetArtifacts()
	require.Len(t, artifacts, 2)
	assert.ElementsMatch(t, []string{priorArtifactID, currentArtifactID}, []string{
		artifacts[0].GetArtifactId(), artifacts[1].GetArtifactId(),
	})
}

type transientArtifactUploadError struct {
	message string
}

func (e transientArtifactUploadError) Error() string {
	return e.message
}

func (e transientArtifactUploadError) Temporary() bool {
	return true
}

func (e transientArtifactUploadError) Timeout() bool {
	return false
}

// Example_launcherV2WithMocks demonstrates how to test LauncherV2.Execute with all dependencies mocked.
// This example shows the complete pattern for component-level testing.
func TestExample_launcherV2WithMocks(t *testing.T) {
	// Step 1: Create mock KFP API
	mockAPI := kfpapi.NewMockAPI()

	// Step 2: Create test run and task
	runID := "test-run-123"
	taskID := "test-task-456"

	run := &apiv2.Run{
		RunId:       runID,
		DisplayName: "test-run",
		State:       apiv2.RuntimeState_RUNNING,
		PipelineSource: &apiv2.Run_PipelineSpec{
			PipelineSpec: &structpb.Struct{},
		},
		Tasks: []*apiv2.PipelineTask{},
	}
	mockAPI.AddRun(run)

	task := &apiv2.PipelineTask{
		TaskId:  taskID,
		RunId:   runID,
		Name:    "test-task",
		State:   apiv2.PipelineTask_RUNNING,
		Type:    apiv2.PipelineTask_RUNTIME,
		Inputs:  &apiv2.PipelineTask_InputOutputs{},
		Outputs: &apiv2.PipelineTask_InputOutputs{},
	}

	// Step 3: Create executor input with inputs and outputs
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"input_param": structpb.NewStringValue("test_value"),
			},
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"input_data": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Name: "dataset",
							Uri:  "s3://bucket/input/data.csv",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
									SchemaTitle: "system.Dataset",
								},
							},
						},
					},
				},
			},
		},
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			Parameters: map[string]*pipelinespec.ExecutorInput_OutputParameter{
				"output_metric": {
					OutputFile: "/tmp/outputs/output_metric",
				},
			},
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"model": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Name: "trained-model",
							Uri:  "s3://bucket/output/model.pkl",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
									SchemaTitle: "system.Model",
								},
							},
						},
					},
				},
			},
			OutputFile: "/tmp/kfp_outputs/output_metadata.json",
		},
	}

	executorInputJSON, _ := protojson.Marshal(executorInput)

	// Step 4: Create component spec
	componentSpec := &pipelinespec.ComponentSpec{
		InputDefinitions: &pipelinespec.ComponentInputsSpec{
			Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
				"input_param": {
					ParameterType: pipelinespec.ParameterType_STRING,
				},
			},
		},
		OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
			Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
				"output_metric": {
					ParameterType: pipelinespec.ParameterType_NUMBER_DOUBLE,
				},
			},
		},
	}

	// Step 5: Create task spec
	taskSpec := &pipelinespec.PipelineTaskSpec{
		TaskInfo: &pipelinespec.PipelineTaskInfo{
			Name: "train-model",
		},
	}

	// Step 6: Create launcher options
	opts := &LauncherV2Options{
		Namespace:     "default",
		PodName:       "train-model-pod",
		PodUID:        "pod-uid-123",
		PipelineName:  "training-pipeline",
		PublishLogs:   "false",
		ComponentSpec: componentSpec,
		TaskSpec:      taskSpec,
		ScopePath:     util.ScopePath{},
		Run:           run,
		Task:          task,
		PipelineSpec:  &structpb.Struct{},
	}

	// Step 7: Create launcher with client manager
	clientManager := client_manager.NewFakeClientManager(fake.NewClientset(), mockAPI)
	launcher, err := NewLauncherV2(
		string(executorInputJSON),
		[]string{"python", "train.py", "--data", "{{$.inputs.artifacts['input_data'].path}}"},
		opts,
		clientManager,
	)
	require.NoError(t, err)

	// Step 8: Setup mocks for dependencies
	mockFS := NewMockFileSystem()
	mockCmd := NewMockCommandExecutor()
	mockObjStore := NewMockObjectStoreClient()

	// Configure file system with output data
	mockFS.SetFileContent("/tmp/outputs/output_metric", []byte("0.95"))
	mockFS.SetFileContent("/tmp/kfp_outputs/output_metadata.json", []byte("{}"))

	// Configure object store with input data
	mockObjStore.SetArtifact("s3://bucket/input/data.csv", []byte("col1,col2\n1,2\n"))

	// Configure command executor to succeed
	mockCmd.RunError = nil

	// Step 9: Inject mocks into launcher
	launcher.WithFileSystem(mockFS).
		WithCommandExecutor(mockCmd).
		WithObjectStore(mockObjStore)

	// Step 10: Execute the launcher's internal execute method
	ctx := context.Background()
	executorOutput, err := launcher.execute(ctx, "python", []string{"train.py"})
	require.NotNil(t, executorOutput)
	if err != nil {
		panic(err)
	}

	// Output: Test passed - launcher executed successfully with mocked dependencies
	println("Test passed - launcher executed successfully with mocked dependencies")
}

// TestLauncherV2_ArtifactHandling demonstrates testing artifact download and upload
func TestLauncherV2_ArtifactHandling(t *testing.T) {
	// Setup
	ctx := context.Background()
	mockObjStore := NewMockObjectStoreClient()

	// Simulate pre-existing input artifact
	mockObjStore.SetArtifact("s3://bucket/input/dataset.csv", []byte("training,data"))

	// Test download
	err := mockObjStore.DownloadArtifact(ctx, "s3://bucket/input/dataset.csv", "/local/dataset.csv", "input_data")
	require.NoError(t, err)

	// Verify download was called with correct parameters
	assert.Len(t, mockObjStore.DownloadCalls, 1)
	assert.Equal(t, "input_data", mockObjStore.DownloadCalls[0].ArtifactKey)
	assert.Equal(t, "s3://bucket/input/dataset.csv", mockObjStore.DownloadCalls[0].RemoteURI)
	assert.Equal(t, "/local/dataset.csv", mockObjStore.DownloadCalls[0].LocalPath)

	// Test upload
	err = mockObjStore.UploadArtifact(ctx, "/local/model.pkl", "s3://bucket/output/model.pkl", "model_output")
	require.NoError(t, err)

	// Verify upload was called
	assert.Len(t, mockObjStore.UploadCalls, 1)
	assert.Equal(t, "model_output", mockObjStore.UploadCalls[0].ArtifactKey)

	// Verify artifact can be queried
	modelUploads := mockObjStore.GetUploadCallsForKey("model_output")
	assert.Len(t, modelUploads, 1)
	assert.Equal(t, "s3://bucket/output/model.pkl", modelUploads[0].RemoteURI)
}

func TestExecute_ConfiguresCustomCABeforeDownloadingArtifacts(t *testing.T) {
	t.Setenv("AWS_CA_BUNDLE", "")
	t.Setenv("REQUESTS_CA_BUNDLE", "")
	t.Setenv("SSL_CERT_FILE", "")

	customCA := []byte("custom CA certificate")
	customCAPath := filepath.Join(t.TempDir(), "custom-ca.crt")
	require.NoError(t, os.WriteFile(customCAPath, customCA, 0600))

	var caBundleAtDownload string
	mockObjectStore := NewMockObjectStoreClient()
	mockObjectStore.DownloadFunc = func(context.Context, string, string, string) error {
		caBundleAtDownload = os.Getenv("AWS_CA_BUNDLE")
		return nil
	}

	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Inputs: &pipelinespec.ExecutorInput_Inputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"input": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: "s3://bucket/input"}},
					},
				},
			},
		},
		options:     LauncherV2Options{CaCertPath: customCAPath},
		fileSystem:  NewMockFileSystem(),
		cmdExecutor: NewMockCommandExecutor(),
		objectStore: mockObjectStore,
	}

	_, err := launcher.execute(context.Background(), "true", nil)
	require.NoError(t, err)
	require.NotEmpty(t, caBundleAtDownload)
	t.Cleanup(func() { _ = os.Remove(caBundleAtDownload) })

	caBundle, err := os.ReadFile(caBundleAtDownload)
	require.NoError(t, err)
	assert.Contains(t, string(caBundle), string(customCA))
}

// TestLauncherV2_CommandExecution demonstrates testing command execution
func TestLauncherV2_CommandExecution(t *testing.T) {
	mockCmd := NewMockCommandExecutor()

	// Setup custom behavior to write to stdout
	mockCmd.RunFunc = func(ctx context.Context, cmd string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		// Simulate successful execution
		stdout.Write([]byte("Training completed successfully\n"))
		stdout.Write([]byte("Accuracy: 0.95\n"))
		return nil
	}

	// Execute command
	ctx := context.Background()
	var stdout, stderr bytes.Buffer
	err := mockCmd.Run(ctx, "python", []string{"train.py"}, nil, &stdout, &stderr)

	// Verify
	require.NoError(t, err)
	assert.Contains(t, stdout.String(), "Training completed successfully")
	assert.Contains(t, stdout.String(), "Accuracy: 0.95")

	// Verify command was called correctly
	assert.Equal(t, 1, mockCmd.CallCount())
	assert.Equal(t, "python", mockCmd.RunCalls[0].Cmd)
	assert.Equal(t, []string{"train.py"}, mockCmd.RunCalls[0].Args)
}

// TestLauncherV2_FileSystemOperations demonstrates testing file system operations
func TestLauncherV2_FileSystemOperations(t *testing.T) {
	mockFS := NewMockFileSystem()

	// Test directory creation
	err := mockFS.MkdirAll("/tmp/outputs", 0755)
	require.NoError(t, err)

	// Test file writing
	err = mockFS.WriteFile("/tmp/outputs/metrics.json", []byte(`{"accuracy": 0.95}`), 0644)
	require.NoError(t, err)

	// Test file reading
	content, err := mockFS.ReadFile("/tmp/outputs/metrics.json")
	require.NoError(t, err)
	assert.Equal(t, `{"accuracy": 0.95}`, string(content))

	// Verify all operations were tracked
	assert.Len(t, mockFS.MkdirAllCalls, 1)
	assert.Equal(t, "/tmp/outputs", mockFS.MkdirAllCalls[0].Path)

	assert.Len(t, mockFS.WriteFileCalls, 1)
	assert.Equal(t, "/tmp/outputs/metrics.json", mockFS.WriteFileCalls[0].Name)

	assert.Len(t, mockFS.ReadFileCalls, 1)
	assert.Equal(t, "/tmp/outputs/metrics.json", mockFS.ReadFileCalls[0])
}

// TestLauncherV2_TaskStatusUpdates demonstrates testing KFP API task updates
func TestLauncherV2_TaskStatusUpdates(t *testing.T) {
	// Create mock API
	mockAPI := kfpapi.NewMockAPI()

	// Create test run
	run := &apiv2.Run{
		RunId:       "run-123",
		DisplayName: "test-run",
		State:       apiv2.RuntimeState_RUNNING,
		PipelineSource: &apiv2.Run_PipelineSpec{
			PipelineSpec: &structpb.Struct{},
		},
	}
	mockAPI.AddRun(run)

	// Create test task
	task := &apiv2.PipelineTask{
		TaskId: "task-456",
		RunId:  "run-123",
		Name:   "test-task",
		State:  apiv2.PipelineTask_RUNNING,
	}
	_, err := mockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{Task: task, RunId: task.GetRunId()})
	require.NoError(t, err)

	// Update task status
	task.State = apiv2.PipelineTask_SUCCEEDED
	_, err = mockAPI.UpdateTask(context.Background(), &apiv2.UpdateTaskRequest{
		TaskId: "task-456",
		Task:   task,
	})
	require.NoError(t, err)

	// Verify task was updated
	updatedTask, err := mockAPI.GetTask(context.Background(), &apiv2.GetTaskRequest{TaskId: "task-456"})
	require.NoError(t, err)
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, updatedTask.State)
}

// Tests that launcher correctly executes the user component and successfully writes output parameters to file.
func Test_execute_Parameters(t *testing.T) {
	tests := []struct {
		name          string
		executorInput *pipelinespec.ExecutorInput
		executorArgs  []string
		wantErr       bool
	}{
		{
			"happy pass",
			&pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{
					ParameterValues: map[string]*structpb.Value{"a": structpb.NewNumberValue(1), "b": structpb.NewNumberValue(2)},
				},
			},
			[]string{"-c", "test {{$.inputs.parameters['a']}} -eq 1 || exit 1\ntest {{$.inputs.parameters['b']}} -eq 2 || exit 1"},
			false,
		},
		{
			"use default value",
			&pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{
					ParameterValues: map[string]*structpb.Value{"b": structpb.NewNumberValue(2)},
				},
			},
			[]string{"-c", "test {{$.inputs.parameters['a']}} -eq 5 || exit 1\ntest {{$.inputs.parameters['b']}} -eq 2 || exit 1"},
			false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Setup executor input with outputs section
			test.executorInput.Outputs = &pipelinespec.ExecutorInput_Outputs{
				OutputFile: "/tmp/kfp_outputs/output_metadata.json",
			}

			// Marshal executor input
			executorInputJSON, err := protojson.Marshal(test.executorInput)
			assert.Nil(t, err)

			// Create mock dependencies
			mockAPI := kfpapi.NewMockAPI()
			clientManager := client_manager.NewFakeClientManager(fake.NewClientset(), mockAPI)

			// Create test run and task
			run := &apiv2.Run{
				RunId:       "test-run",
				DisplayName: "test-run",
				State:       apiv2.RuntimeState_RUNNING,
				PipelineSource: &apiv2.Run_PipelineSpec{
					PipelineSpec: &structpb.Struct{},
				},
			}
			mockAPI.AddRun(run)

			task := &apiv2.PipelineTask{
				TaskId:  "test-task",
				RunId:   "test-run",
				Name:    "test-task",
				State:   apiv2.PipelineTask_RUNNING,
				Inputs:  &apiv2.PipelineTask_InputOutputs{},
				Outputs: &apiv2.PipelineTask_InputOutputs{},
			}

			// Create launcher options
			opts := &LauncherV2Options{
				Namespace:     "namespace",
				PodName:       "test-pod",
				PodUID:        "test-uid",
				PipelineName:  "test-pipeline",
				ComponentSpec: addNumbersComponent,
				Run:           run,
				Task:          task,
				PipelineSpec:  &structpb.Struct{},
			}

			// Create launcher
			launcher, err := NewLauncherV2(
				string(executorInputJSON),
				append([]string{"sh"}, test.executorArgs...),
				opts,
				clientManager,
			)
			assert.Nil(t, err)

			// Setup mocks
			mockFS := NewMockFileSystem()
			mockCmd := NewMockCommandExecutor()
			mockObjStore := NewMockObjectStoreClient()

			mockFS.SetFileContent("/tmp/kfp_outputs/output_metadata.json", []byte("{}"))
			mockCmd.RunError = nil

			launcher.WithFileSystem(mockFS).
				WithCommandExecutor(mockCmd).
				WithObjectStore(mockObjStore)

			// Execute
			_, err = launcher.execute(context.Background(), "sh", test.executorArgs)

			if test.wantErr {
				assert.NotNil(t, err)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func Test_getPlaceholders_WorkspaceArtifactPath(t *testing.T) {
	execIn := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"data": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{Uri: "minio://mlpipeline/sample/sample.txt", Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{"_kfp_workspace": structpb.NewBoolValue(true)}}},
					},
				},
			},
		},
	}
	ph, err := getPlaceholders(execIn)
	if err != nil {
		t.Fatalf("getPlaceholders error: %v", err)
	}
	actual := ph["{{$.inputs.artifacts['data'].path}}"]
	expected := filepath.Join(WorkspaceMountPath, ".artifacts", "minio", "mlpipeline", "sample", "sample.txt")
	if actual != expected {
		t.Fatalf("placeholder path mismatch: actual=%q expected=%q", actual, expected)
	}
}

func Test_getPlaceholders_CustomPath(t *testing.T) {
	customPath := "/mnt/custom/output/file"
	execIn := &pipelinespec.ExecutorInput{
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"model": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Uri:        "s3://bucket/path/to/model",
							CustomPath: &customPath,
						},
					},
				},
			},
		},
	}
	ph, err := getPlaceholders(execIn)
	require.NoError(t, err)
	assert.Equal(t, "s3://bucket/path/to/model", ph["{{$.outputs.artifacts['model'].uri}}"])
	assert.Equal(t, customPath, ph["{{$.outputs.artifacts['model'].path}}"])
}

func Test_prepareOutputFolders_CustomPath(t *testing.T) {
	customPath := "/mnt/custom/output/file"
	execIn := &pipelinespec.ExecutorInput{
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"model": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Uri:        "s3://bucket/path/to/model",
							CustomPath: &customPath,
						},
					},
				},
			},
		},
	}
	mockFS := NewMockFileSystem()
	launcher := &LauncherV2{fileSystem: mockFS}
	require.NoError(t, launcher.prepareOutputFolders(execIn))
	require.Len(t, mockFS.MkdirAllCalls, 1)
	assert.Equal(t, filepath.Dir(customPath), mockFS.MkdirAllCalls[0].Path)
}

func Test_executorInput_compileCmdAndArgs(t *testing.T) {
	executorInputJSON := `{
		"inputs": {
			"parameterValues": {
				"config": {
					"category_ids": "{{$.inputs.parameters['pipelinechannel--category_ids']}}",
					"dump_filename": "{{$.inputs.parameters['pipelinechannel--dump_filename']}}",
					"sphinx_host": "{{$.inputs.parameters['pipelinechannel--sphinx_host']}}",
					"sphinx_port": "{{$.inputs.parameters['pipelinechannel--sphinx_port']}}"
				},
				"pipelinechannel--category_ids": "116",
				"pipelinechannel--dump_filename": "dump_filename_test.txt",
				"pipelinechannel--sphinx_host": "sphinx-default-host.ru",
				"pipelinechannel--sphinx_port": 9312
			}
		},
		"outputs": {
			"artifacts": {
				"dataset": {
					"artifacts": [{
						"type": {
							"schemaTitle": "system.Dataset",
							"schemaVersion": "0.0.1"
						},
						"uri": "s3://aviflow-stage-kfp-artifacts/debug-component-pipeline/ae02034e-bd96-4b8a-a06b-55c99fe9eccb/sayhello/c98ac032-2448-4637-bf37-3ad1e13a112c/dataset"
					}]
				}
			},
			"outputFile": "/tmp/kfp_outputs/output_metadata.json"
		}
	}`

	executorInput := &pipelinespec.ExecutorInput{}
	err := protojson.Unmarshal([]byte(executorInputJSON), executorInput)

	assert.NoError(t, err)

	cmd := "sh"
	args := []string{
		"--executor_input", "{{$}}",
		"--function_to_execute", "sayHello",
	}
	_, args, err = compileCmdAndArgs(executorInput, cmd, args)
	assert.NoError(t, err)

	var actualExecutorInput string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--executor_input" {
			actualExecutorInput = args[i+1]
			break
		}
	}
	assert.NotEmpty(t, actualExecutorInput, "--executor_input not found")

	var parsed map[string]any
	err = json.Unmarshal([]byte(actualExecutorInput), &parsed)
	assert.NoError(t, err)

	inputs := parsed["inputs"].(map[string]any)
	paramValues := inputs["parameterValues"].(map[string]any)
	config := paramValues["config"].(map[string]any)

	assert.Equal(t, "116", config["category_ids"])
	assert.Equal(t, "dump_filename_test.txt", config["dump_filename"])
	assert.Equal(t, "sphinx-default-host.ru", config["sphinx_host"])
	assert.Equal(t, "9312", config["sphinx_port"])
}

func Test_compileCmdAndArgs_ReplacesCommandAndComplexArgsPlaceholders(t *testing.T) {
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"entrypoint": structpb.NewStringValue("python"),
				"list_arg": structpb.NewListValue(&structpb.ListValue{
					Values: []*structpb.Value{
						structpb.NewStringValue("a"),
						structpb.NewStringValue("b"),
					},
				}),
				"struct_arg": structpb.NewStructValue(&structpb.Struct{
					Fields: map[string]*structpb.Value{
						"alpha": structpb.NewStringValue("beta"),
					},
				}),
			},
		},
	}

	cmd, args, err := compileCmdAndArgs(
		executorInput,
		"{{$.inputs.parameters['entrypoint']}}",
		[]string{
			"--items={{$.inputs.parameters['list_arg']}}",
			"--config={{$.inputs.parameters['struct_arg']}}",
		},
	)
	require.NoError(t, err)
	assert.Equal(t, "python", cmd)
	assert.Equal(t, []string{
		`--items=["a","b"]`,
		`--config={"alpha":"beta"}`,
	}, args)
}

func Test_compileCmdAndArgs_CollectedArtifacts(t *testing.T) {
	artifact := &pipelinespec.RuntimeArtifact{
		Name: "dataset",
		Uri:  "gs://bucket/iteration-0/data",
		Type: &pipelinespec.ArtifactTypeSchema{
			Kind:          &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Dataset"},
			SchemaVersion: "0.0.1",
		},
		Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{
			"description": structpb.NewStringValue("quoted \"value\"\nnext line"),
		}},
	}
	for _, tc := range []struct {
		name      string
		artifacts []*pipelinespec.RuntimeArtifact
	}{
		{name: "empty"},
		{name: "singleton", artifacts: []*pipelinespec.RuntimeArtifact{artifact}},
		{name: "multiple", artifacts: []*pipelinespec.RuntimeArtifact{artifact, {Name: "other", Uri: "gs://bucket/iteration-1/data"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &pipelinespec.ExecutorInput{Inputs: &pipelinespec.ExecutorInput_Inputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{"in_datasets": {Artifacts: tc.artifacts}},
			}}
			_, args, err := compileCmdAndArgs(input, "python", []string{
				`{{$.inputs.artifacts['in_datasets']}}`,
				`{{$.inputs.artifacts['in_datasets'].uri}}`,
				`{{$.inputs.artifacts['in_datasets'].path}}`,
			})
			require.NoError(t, err)
			var decoded []map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(args[0]), &decoded))
			require.NotNil(t, decoded, "empty collections must serialize as [] rather than null")
			require.Len(t, decoded, len(tc.artifacts))
			for i, expected := range tc.artifacts {
				assert.Equal(t, expected.Uri, decoded[i]["uri"])
			}
			if len(tc.artifacts) > 0 {
				assert.Equal(t, map[string]interface{}{"schemaTitle": "system.Dataset", "schemaVersion": "0.0.1"}, decoded[0]["type"])
				assert.Equal(t, map[string]interface{}{"description": "quoted \"value\"\nnext line"}, decoded[0]["metadata"])
				assert.Equal(t, artifact.Uri, args[1])
				assert.Equal(t, "/gcs/bucket/iteration-0/data", args[2])
			}
		})
	}
}

// Tests executeV2 flow including parameter collection, artifact uploads, and task updates
func Test_executeV2(t *testing.T) {
	// Create component spec with input/output parameters and artifacts
	componentSpec := &pipelinespec.ComponentSpec{
		InputDefinitions: &pipelinespec.ComponentInputsSpec{
			Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
				"input_param": {
					ParameterType: pipelinespec.ParameterType_STRING,
				},
				"optional_param": {
					ParameterType: pipelinespec.ParameterType_NUMBER_INTEGER,
					DefaultValue:  structpb.NewNumberValue(42),
				},
			},
		},
		OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
			Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
				"output_metric": {
					ParameterType: pipelinespec.ParameterType_NUMBER_DOUBLE,
				},
				"output_message": {
					ParameterType: pipelinespec.ParameterType_STRING,
				},
			},
			Artifacts: map[string]*pipelinespec.ComponentOutputsSpec_ArtifactSpec{
				"model": {
					ArtifactType: &pipelinespec.ArtifactTypeSchema{
						Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
							SchemaTitle: "system.Model",
						},
					},
				},
			},
		},
	}

	// Create executor input with parameters (intentionally omitting optional_param to test defaults)
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"input_param": structpb.NewStringValue("test_value"),
			},
		},
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			Parameters: map[string]*pipelinespec.ExecutorInput_OutputParameter{
				"output_metric": {
					OutputFile: "/tmp/outputs/output_metric",
				},
				"output_message": {
					OutputFile: "/tmp/outputs/output_message",
				},
			},
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"model": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Name: "trained-model",
							Uri:  "s3://bucket/output/model.pkl",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
									SchemaTitle: "system.Model",
								},
							},
						},
					},
				},
			},
			OutputFile: "/tmp/kfp_outputs/output_metadata.json",
		},
	}

	executorInputJSON, err := protojson.Marshal(executorInput)
	assert.NoError(t, err)

	// Create mock dependencies
	mockAPI := kfpapi.NewMockAPI()
	clientManager := client_manager.NewFakeClientManager(fake.NewClientset(), mockAPI)

	// Create test run
	run := &apiv2.Run{
		RunId:       "test-run-123",
		DisplayName: "test-run",
		State:       apiv2.RuntimeState_RUNNING,
		PipelineSource: &apiv2.Run_PipelineSpec{
			PipelineSpec: &structpb.Struct{},
		},
		Tasks: []*apiv2.PipelineTask{},
	}
	mockAPI.AddRun(run)

	// Create test task with canonical Name distinct from TaskInfo DisplayName.
	const (
		canonicalTaskName = "train-model"
		displayTaskName   = "Train Model Display"
	)
	task := &apiv2.PipelineTask{
		TaskId:  "test-task-456",
		RunId:   "test-run-123",
		Name:    canonicalTaskName,
		State:   apiv2.PipelineTask_RUNNING,
		Type:    apiv2.PipelineTask_RUNTIME,
		Inputs:  &apiv2.PipelineTask_InputOutputs{},
		Outputs: &apiv2.PipelineTask_InputOutputs{},
	}

	// Add task to mock API so it can be updated during execution
	_, err = mockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{Task: task, RunId: task.GetRunId()})
	assert.NoError(t, err)

	// Create task spec with a display name that differs from the canonical DAG key.
	taskSpec := &pipelinespec.PipelineTaskSpec{
		TaskInfo: &pipelinespec.PipelineTaskInfo{
			Name: displayTaskName,
		},
	}

	// Create launcher options
	opts := &LauncherV2Options{
		Namespace:     "default",
		PodName:       "train-model-pod",
		PodUID:        "pod-uid-123",
		PipelineName:  "training-pipeline",
		ComponentSpec: componentSpec,
		TaskSpec:      taskSpec,
		Run:           run,
		Task:          task,
		PipelineSpec:  &structpb.Struct{},
	}

	// Create launcher
	launcher, err := NewLauncherV2(
		string(executorInputJSON),
		[]string{"python", "train.py"},
		opts,
		clientManager,
	)
	assert.NoError(t, err)

	// Setup mocks
	mockFS := NewMockFileSystem()
	mockCmd := NewMockCommandExecutor()
	mockObjStore := NewMockObjectStoreClient()

	// Configure file system with output parameter values
	mockFS.SetFileContent("/tmp/outputs/output_metric", []byte("0.95"))
	mockFS.SetFileContent("/tmp/outputs/output_message", []byte("Training completed successfully"))
	mockFS.SetFileContent("/tmp/kfp_outputs/output_metadata.json", []byte("{}"))

	// Configure command executor to succeed
	mockCmd.RunError = nil

	// Inject mocks
	launcher.WithFileSystem(mockFS).
		WithCommandExecutor(mockCmd).
		WithObjectStore(mockObjStore)

	// Execute executeV2 via ExecuteForTesting
	ctx := context.Background()
	executorOutput, err := launcher.ExecuteForTesting(ctx)

	// Verify execution succeeded
	assert.NoError(t, err)
	assert.NotNil(t, executorOutput)

	// Verify output parameters were collected
	assert.Contains(t, executorOutput.ParameterValues, "output_metric")
	assert.Contains(t, executorOutput.ParameterValues, "output_message")
	assert.Equal(t, 0.95, executorOutput.ParameterValues["output_metric"].GetNumberValue())
	assert.Equal(t, "Training completed successfully", executorOutput.ParameterValues["output_message"].GetStringValue())

	// Verify IOProducer.TaskName uses canonical task Name, not TaskInfo DisplayName.
	updatedTask, err := mockAPI.GetTask(ctx, &apiv2.GetTaskRequest{TaskId: task.GetTaskId(), RunId: task.GetRunId()})
	require.NoError(t, err)
	require.NotEmpty(t, updatedTask.GetOutputs().GetParameters())
	for _, param := range updatedTask.GetOutputs().GetParameters() {
		require.NotNil(t, param.GetProducer())
		assert.Equal(t, canonicalTaskName, param.GetProducer().GetTaskName(),
			"IOProducer.TaskName must be canonical Name, not DisplayName %q", displayTaskName)
		assert.NotEqual(t, displayTaskName, param.GetProducer().GetTaskName())
	}

	// Verify artifact was uploaded to object store
	assert.True(t, mockObjStore.WasUploaded("s3://bucket/output/model.pkl"), "Expected model artifact to be uploaded")

	// Verify batch updater queued artifact creation and task updates
	metrics := launcher.batchUpdater.GetMetrics()
	assert.Greater(t, metrics["queued_artifacts"], 0, "Expected artifacts to be queued for creation")
	assert.Greater(t, metrics["queued_task_updates"], 0, "Expected task updates to be queued")
}

func Test_executeV2_FailsWhenDeclaredOutputArtifactFileIsMissing(t *testing.T) {
	componentSpec := &pipelinespec.ComponentSpec{
		OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
			Artifacts: map[string]*pipelinespec.ComponentOutputsSpec_ArtifactSpec{
				"model": {
					ArtifactType: &pipelinespec.ArtifactTypeSchema{
						Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
							SchemaTitle: "system.Model",
						},
					},
				},
			},
		},
	}
	executorInput := &pipelinespec.ExecutorInput{
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"model": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Name: "trained-model",
							Uri:  "s3://bucket/output/model.pkl",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
									SchemaTitle: "system.Model",
								},
							},
						},
					},
				},
			},
			OutputFile: "/tmp/kfp_outputs/output_metadata.json",
		},
	}
	executorInputJSON, err := protojson.Marshal(executorInput)
	require.NoError(t, err)

	mockAPI := kfpapi.NewMockAPI()
	clientManager := client_manager.NewFakeClientManager(fake.NewClientset(), mockAPI)
	run := &apiv2.Run{
		RunId: "test-run-123",
		PipelineSource: &apiv2.Run_PipelineSpec{
			PipelineSpec: &structpb.Struct{},
		},
	}
	mockAPI.AddRun(run)
	task := &apiv2.PipelineTask{
		TaskId:  "test-task-456",
		RunId:   "test-run-123",
		Name:    "train-model",
		State:   apiv2.PipelineTask_RUNNING,
		Type:    apiv2.PipelineTask_RUNTIME,
		Inputs:  &apiv2.PipelineTask_InputOutputs{},
		Outputs: &apiv2.PipelineTask_InputOutputs{},
	}
	_, err = mockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{Task: task, RunId: task.GetRunId()})
	require.NoError(t, err)

	launcher, err := NewLauncherV2(
		string(executorInputJSON),
		[]string{"python", "train.py"},
		&LauncherV2Options{
			Namespace:     "default",
			PodName:       "train-model-pod",
			PodUID:        "pod-uid-123",
			PipelineName:  "training-pipeline",
			ComponentSpec: componentSpec,
			TaskSpec:      &pipelinespec.PipelineTaskSpec{TaskInfo: &pipelinespec.PipelineTaskInfo{Name: "train-model"}},
			Run:           run,
			Task:          task,
			PipelineSpec:  &structpb.Struct{},
		},
		clientManager,
	)
	require.NoError(t, err)

	mockFS := NewMockFileSystem()
	mockFS.SetFileContent("/tmp/kfp_outputs/output_metadata.json", []byte("{}"))
	mockCmd := NewMockCommandExecutor()
	mockObjStore := NewMockObjectStoreClient()
	mockObjStore.UploadError = os.ErrNotExist
	launcher.WithFileSystem(mockFS).WithCommandExecutor(mockCmd).WithObjectStore(mockObjStore)

	_, err = launcher.ExecuteForTesting(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "declared output artifact \"model\" is missing")
}

func TestUploadOutputArtifacts_SkipsUnsupportedURIsWithoutUploading(t *testing.T) {
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"model": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{
							Name: "trained-model",
							Uri:  "unsupported://bucket/output/model.pkl",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Model"},
							},
						}},
					},
				},
			},
		},
		options: LauncherV2Options{
			Namespace: "default",
			Run:       &apiv2.Run{RunId: "run-1"},
			Task:      &apiv2.PipelineTask{TaskId: "task-1"},
		},
		batchUpdater: NewBatchUpdater(),
		objectStore:  NewMockObjectStoreClient(),
	}

	err := launcher.uploadOutputArtifacts(context.Background(), &pipelinespec.ExecutorOutput{
		Artifacts: map[string]*pipelinespec.ArtifactList{},
	})
	require.NoError(t, err)
	assert.Empty(t, launcher.objectStore.(*MockObjectStoreClient).UploadCalls)
	assert.Zero(t, launcher.batchUpdater.GetMetrics()["queued_artifacts"])
}

func TestUploadOutputArtifactsWithRetry_RetriesTransientUploadFailures(t *testing.T) {
	mockObjectStore := NewMockObjectStoreClient()
	mockObjectStore.UploadErrors = []error{
		transientArtifactUploadError{message: "temporary upload failure"},
		nil,
	}
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"model": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{
							Name: "trained-model",
							Uri:  "s3://bucket/output/model.pkl",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Model"},
							},
						}},
					},
				},
			},
		},
		options: LauncherV2Options{
			Namespace: "default",
			Run:       &apiv2.Run{RunId: "run-1"},
			Task:      &apiv2.PipelineTask{TaskId: "task-1"},
		},
		batchUpdater: NewBatchUpdater(),
		objectStore:  mockObjectStore,
	}

	err := launcher.uploadOutputArtifactsWithRetry(context.Background(), &pipelinespec.ExecutorOutput{
		Artifacts: map[string]*pipelinespec.ArtifactList{},
	})
	require.NoError(t, err)
	require.Len(t, mockObjectStore.UploadCalls, 2)
	assert.Equal(t, 1, mockObjectStore.RefreshCalls)
	require.Len(t, launcher.batchUpdater.artifacts, 1)
	assert.Equal(t, "s3://bucket/output/model.pkl", *launcher.batchUpdater.artifacts[0].request.Artifact.Uri)
}

func TestUploadOutputArtifactsWithRetry_DoesNotRetryNonTransientFailures(t *testing.T) {
	mockObjectStore := NewMockObjectStoreClient()
	mockObjectStore.UploadError = errors.New("permanent upload failure")
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"model": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{
							Name: "trained-model",
							Uri:  "s3://bucket/output/model.pkl",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Model"},
							},
						}},
					},
				},
			},
		},
		options: LauncherV2Options{
			Namespace: "default",
			Run:       &apiv2.Run{RunId: "run-1"},
			Task:      &apiv2.PipelineTask{TaskId: "task-1"},
		},
		batchUpdater: NewBatchUpdater(),
		objectStore:  mockObjectStore,
	}

	err := launcher.uploadOutputArtifactsWithRetry(context.Background(), &pipelinespec.ExecutorOutput{
		Artifacts: map[string]*pipelinespec.ArtifactList{},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "permanent upload failure")
	require.Len(t, mockObjectStore.UploadCalls, 1)
	assert.Equal(t, 0, mockObjectStore.RefreshCalls)
	assert.Empty(t, launcher.batchUpdater.artifacts)
}

func TestUploadOutputArtifacts_PreservesArtifactListOutputs(t *testing.T) {
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"models": {
						Artifacts: []*pipelinespec.RuntimeArtifact{
							{
								Name: "model-0",
								Uri:  "s3://bucket/output/model-0",
								Type: &pipelinespec.ArtifactTypeSchema{
									Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Model"},
								},
							},
							{
								Name: "model-1",
								Uri:  "s3://bucket/output/model-1",
								Type: &pipelinespec.ArtifactTypeSchema{
									Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Model"},
								},
							},
						},
					},
				},
			},
		},
		options: LauncherV2Options{
			Namespace: "default",
			Run:       &apiv2.Run{RunId: "run-1"},
			Task:      &apiv2.PipelineTask{TaskId: "task-1"},
		},
		batchUpdater: NewBatchUpdater(),
		objectStore:  NewMockObjectStoreClient(),
	}

	metadataZero, err := structpb.NewStruct(map[string]interface{}{"id": "zero"})
	require.NoError(t, err)
	metadataOne, err := structpb.NewStruct(map[string]interface{}{"id": "one"})
	require.NoError(t, err)

	err = launcher.uploadOutputArtifacts(context.Background(), &pipelinespec.ExecutorOutput{
		Artifacts: map[string]*pipelinespec.ArtifactList{
			"models": {
				Artifacts: []*pipelinespec.RuntimeArtifact{
					{Uri: "s3://bucket/output/model-0", Metadata: metadataZero},
					{Uri: "s3://bucket/output/model-1", Metadata: metadataOne},
				},
			},
		},
	})
	require.NoError(t, err)

	mockObjectStore := launcher.objectStore.(*MockObjectStoreClient)
	require.Len(t, mockObjectStore.UploadCalls, 2)
	assert.Equal(t, "s3://bucket/output/model-0", mockObjectStore.UploadCalls[0].RemoteURI)
	assert.Equal(t, "s3://bucket/output/model-1", mockObjectStore.UploadCalls[1].RemoteURI)
	require.Len(t, launcher.batchUpdater.artifacts, 2)
	assert.Equal(t, "zero", launcher.batchUpdater.artifacts[0].request.Artifact.Metadata["id"].GetStringValue())
	assert.Equal(t, "one", launcher.batchUpdater.artifacts[1].request.Artifact.Metadata["id"].GetStringValue())
}

func TestUploadOutputArtifacts_UploadsSiblingPreview(t *testing.T) {
	const uri = "s3://bucket/output/dataset"
	sibling := map[string]interface{}{"version": 2, "storage": "sibling"}
	tests := []struct {
		name              string
		artifactURI       string
		descriptor        map[string]interface{}
		writePreview      bool
		uploadErrors      []error
		wantUploads       []string
		wantDescriptorSet bool
	}{
		{
			name:              "uploads the preview beside the artifact",
			descriptor:        sibling,
			writePreview:      true,
			wantUploads:       []string{uri, uri + ".kfp-preview.json"},
			wantDescriptorSet: true,
		},
		{
			name:              "normalizes a trailing slash before adding the sibling suffix",
			artifactURI:       uri + "/",
			descriptor:        sibling,
			writePreview:      true,
			wantUploads:       []string{uri + "/", uri + ".kfp-preview.json"},
			wantDescriptorSet: true,
		},
		{
			name:        "drops the descriptor when the preview file is missing",
			descriptor:  sibling,
			wantUploads: []string{uri},
		},
		{
			name:         "drops the descriptor when the preview upload fails",
			descriptor:   sibling,
			writePreview: true,
			uploadErrors: []error{nil, errors.New("upload failed")},
			wantUploads:  []string{uri, uri + ".kfp-preview.json"},
		},
		{
			name:              "leaves in-directory v1 previews to the artifact upload",
			descriptor:        map[string]interface{}{"version": 1, "path": "_kfp_preview.json"},
			writePreview:      true,
			wantUploads:       []string{uri},
			wantDescriptorSet: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			artifactURI := test.artifactURI
			if artifactURI == "" {
				artifactURI = uri
			}
			localPath, err := LocalPathForURI(uri)
			require.NoError(t, err)
			fileSystem := NewMockFileSystem()
			if test.writePreview {
				fileSystem.SetFileContent(localPath+".kfp-preview.json", []byte(`{"version":1}`))
			}
			objectStore := NewMockObjectStoreClient()
			objectStore.UploadErrors = test.uploadErrors
			launcher := &LauncherV2{
				executorInput: &pipelinespec.ExecutorInput{
					Outputs: &pipelinespec.ExecutorInput_Outputs{
						Artifacts: map[string]*pipelinespec.ArtifactList{
							"dataset": {Artifacts: []*pipelinespec.RuntimeArtifact{{
								Name: "dataset",
								Uri:  artifactURI,
								Type: &pipelinespec.ArtifactTypeSchema{
									Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Dataset"},
								},
							}}},
						},
					},
				},
				options: LauncherV2Options{
					Namespace: "default",
					Run:       &apiv2.Run{RunId: "run-1"},
					Task:      &apiv2.PipelineTask{TaskId: "task-1"},
				},
				batchUpdater: NewBatchUpdater(),
				objectStore:  objectStore,
				fileSystem:   fileSystem,
			}
			metadata, err := structpb.NewStruct(map[string]interface{}{
				"_kfp_preview": test.descriptor,
				"rows":         3,
			})
			require.NoError(t, err)

			err = launcher.uploadOutputArtifacts(context.Background(), &pipelinespec.ExecutorOutput{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"dataset": {Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: artifactURI, Metadata: metadata}}},
				},
			})
			require.NoError(t, err)

			var uploads []string
			for _, call := range objectStore.UploadCalls {
				uploads = append(uploads, call.RemoteURI)
			}
			assert.Equal(t, test.wantUploads, uploads)
			if len(objectStore.UploadCalls) == 2 {
				assert.Equal(t, localPath+".kfp-preview.json", objectStore.UploadCalls[1].LocalPath)
			}
			require.Len(t, launcher.batchUpdater.artifacts, 1)
			registered := launcher.batchUpdater.artifacts[0].request.Artifact.Metadata
			_, hasDescriptor := registered["_kfp_preview"]
			assert.Equal(t, test.wantDescriptorSet, hasDescriptor)
			assert.Equal(t, float64(3), registered["rows"].GetNumberValue())
		})
	}
}

func TestUploadOutputArtifacts_RegistersOCIOutputs(t *testing.T) {
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"model": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{
							Name: "trained-model",
							Uri:  "oci://registry.domain.local/org/repo:v1.0",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Model"},
							},
						}},
					},
				},
			},
		},
		options: LauncherV2Options{
			Namespace: "default",
			Run:       &apiv2.Run{RunId: "run-1"},
			Task:      &apiv2.PipelineTask{TaskId: "task-1"},
		},
		batchUpdater: NewBatchUpdater(),
		objectStore:  NewMockObjectStoreClient(),
	}

	err := launcher.uploadOutputArtifacts(context.Background(), &pipelinespec.ExecutorOutput{
		Artifacts: map[string]*pipelinespec.ArtifactList{},
	})
	require.NoError(t, err)
	assert.Empty(t, launcher.objectStore.(*MockObjectStoreClient).UploadCalls)
	require.Len(t, launcher.batchUpdater.artifacts, 1)
	assert.Equal(t, "oci://registry.domain.local/org/repo:v1.0", *launcher.batchUpdater.artifacts[0].request.Artifact.Uri)
}

func TestUploadOutputArtifacts_PreservesCustomSchemaTitle(t *testing.T) {
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"vertex-model": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{
							Name: "vertex-model",
							Uri:  "s3://bucket/output/model",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "google.VertexModel"},
							},
						}},
					},
				},
			},
		},
		options: LauncherV2Options{
			Namespace: "default",
			Run:       &apiv2.Run{RunId: "run-1"},
			Task:      &apiv2.PipelineTask{TaskId: "task-1"},
		},
		batchUpdater: NewBatchUpdater(),
		objectStore:  NewMockObjectStoreClient(),
	}

	err := launcher.uploadOutputArtifacts(context.Background(), &pipelinespec.ExecutorOutput{
		Artifacts: map[string]*pipelinespec.ArtifactList{},
	})
	require.NoError(t, err)
	require.Len(t, launcher.batchUpdater.artifacts, 1)
	artifact := launcher.batchUpdater.artifacts[0].request.Artifact
	assert.Equal(t, apiv2.Artifact_Artifact, artifact.GetType())
	require.NotNil(t, artifact.GetMetadata())
	assert.Equal(t, "google.VertexModel", artifact.GetMetadata()[artifactSchemaTitleMetadataKey].GetStringValue())
}

func TestUploadOutputArtifacts_QueuesValidOutputsBeforeRejectingNonNumericMetrics(t *testing.T) {
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"metrics": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{
							Name: "metrics",
							Uri:  "s3://bucket/output/metrics",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Metrics"},
							},
						}},
					},
					"dataset": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{
							Name: "dataset",
							Uri:  "oci://registry.domain.local/org/dataset:v1",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Dataset"},
							},
						}},
					},
				},
			},
		},
		options: LauncherV2Options{
			Namespace: "default",
			Run:       &apiv2.Run{RunId: "run-1"},
			Task:      &apiv2.PipelineTask{TaskId: "task-1"},
		},
		batchUpdater: NewBatchUpdater(),
		objectStore:  NewMockObjectStoreClient(),
	}

	// Metrics.log_metric does not validate its value, so a component can
	// emit bools, strings or nulls next to numeric metrics.
	err := launcher.uploadOutputArtifacts(context.Background(), &pipelinespec.ExecutorOutput{
		Artifacts: map[string]*pipelinespec.ArtifactList{
			"metrics": {
				Artifacts: []*pipelinespec.RuntimeArtifact{{
					Name: "metrics",
					Uri:  "s3://bucket/output/metrics",
					Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{
						"accuracy":  structpb.NewNumberValue(0.9),
						"converged": structpb.NewBoolValue(true),
						"model":     structpb.NewStringValue("xgboost"),
						"auc":       structpb.NewNullValue(),
					}},
				}},
			},
		},
	})
	require.Error(t, err)

	// Valid outputs are queued before the error so finalization persists them.
	queued := map[string]float64{}
	for _, a := range launcher.batchUpdater.artifacts {
		queued[a.request.GetProducerKey()+"/"+a.request.GetArtifact().GetName()] = a.request.GetArtifact().GetNumberValue()
	}
	assert.Equal(t, map[string]float64{"metrics/accuracy": 0.9, "dataset/dataset": 0}, queued)

	// One error names every rejected value, in a stable order.
	assert.ErrorIs(t, err, errNonNumericMetric)
	assert.Contains(t, err.Error(),
		"metrics.auc (null), metrics.converged (bool), metrics.model (string)")
}

const (
	// Shapes written by the SDK executor for log_metric calls.
	mixedMetricsOutput = `{
		"artifacts": {"metrics": {"artifacts": [{"name": "metrics", "metadata": {"accuracy": 0.5, "converged": true}}]}},
		"parameterValues": {"score": 0.5}
	}`
	numericMetricsOutput = `{
		"artifacts": {"metrics": {"artifacts": [{"name": "metrics", "metadata": {"accuracy": 0.9}}]}},
		"parameterValues": {"score": 0.9}
	}`
)

// newMetricsLauncherInDAG returns a launcher for task "train", whose metrics,
// dataset and score outputs are all declared as outputs of its parent DAG.
func newMetricsLauncherInDAG(t *testing.T, outputMetadata string) *LauncherV2 {
	t.Helper()
	artifact := func(name, uri, schemaTitle string) *pipelinespec.ArtifactList {
		return &pipelinespec.ArtifactList{Artifacts: []*pipelinespec.RuntimeArtifact{{
			Name: name,
			Uri:  uri,
			Type: &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: schemaTitle}},
		}}}
	}
	launcher := newLauncherForPluginLifecycleTestWithIO(t, &recordingPluginDispatcher{}, nil, &pipelinespec.ExecutorInput{
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			OutputFile: "/tmp/kfp_outputs/output_metadata.json",
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"metrics": artifact("metrics", "s3://bucket/output/metrics", "system.Metrics"),
				"dataset": artifact("dataset", "oci://registry.domain.local/org/dataset:v1", "system.Dataset"),
			},
		},
	}, []byte(outputMetadata))

	spec := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal([]byte(`{
		"root": {
			"dag": {
				"tasks": {"train": {"taskInfo": {"name": "train"}, "componentRef": {"name": "comp-train"}}},
				"outputs": {
					"artifacts": {
						"metrics": {"artifactSelectors": [{"producerSubtask": "train", "outputArtifactKey": "metrics"}]},
						"dataset": {"artifactSelectors": [{"producerSubtask": "train", "outputArtifactKey": "dataset"}]}
					},
					"parameters": {"score": {"valueFromParameter": {"producerSubtask": "train", "outputParameterKey": "score"}}}
				}
			},
			"outputDefinitions": {
				"artifacts": {
					"metrics": {"artifactType": {"schemaTitle": "system.Metrics"}},
					"dataset": {"artifactType": {"schemaTitle": "system.Dataset"}}
				},
				"parameters": {"score": {"parameterType": "NUMBER_DOUBLE"}}
			}
		},
		"components": {"comp-train": {"executorLabel": "exec-train"}}
	}`), spec))
	scopePath, err := util.ScopePathFromStringPathWithNewTask(spec, "root", "train")
	require.NoError(t, err)
	parent := &apiv2.PipelineTask{
		TaskId:    "parent-dag",
		RunId:     launcher.options.Run.GetRunId(),
		Name:      "root",
		State:     apiv2.PipelineTask_RUNNING,
		Type:      apiv2.PipelineTask_DAG,
		ScopePath: "root",
	}
	_, err = launcher.clientManager.KFPAPIClient().CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		Task: parent, RunId: parent.GetRunId(),
	})
	require.NoError(t, err)
	launcher.options.ParentTask = parent
	launcher.options.ScopePath = scopePath
	launcher.options.PipelineSpec = spec
	launcher.pipelineSpec = spec
	return launcher
}

func stageArgoTemplate(t *testing.T, launcher *LauncherV2, template string) {
	t.Helper()
	mockFS, ok := launcher.fileSystem.(*MockFileSystem)
	require.True(t, ok)
	mockFS.SetFileContent(argoTemplatePath, []byte(template))
}

func getTaskForTest(t *testing.T, launcher *LauncherV2, taskID string) *apiv2.PipelineTask {
	t.Helper()
	task, err := launcher.clientManager.KFPAPIClient().GetTask(context.Background(), &apiv2.GetTaskRequest{
		TaskId: taskID,
		RunId:  launcher.options.Run.GetRunId(),
	})
	require.NoError(t, err)
	return task
}

// outputArtifactValues lists "key/name=value" for every output artifact, so
// duplicates registered under one key stay visible.
func outputArtifactValues(task *apiv2.PipelineTask) []string {
	values := []string{}
	for _, output := range task.GetOutputs().GetArtifacts() {
		for _, artifact := range output.GetArtifacts() {
			values = append(values, fmt.Sprintf("%s/%s=%v", output.GetArtifactKey(), artifact.GetName(), artifact.GetNumberValue()))
		}
	}
	return values
}

func TestLauncherV2_Execute_NonNumericMetricFailsTaskButKeepsValidOutputs(t *testing.T) {
	launcher := newMetricsLauncherInDAG(t, mixedMetricsOutput)
	stageArgoTemplate(t, launcher, `{"retryStrategy": {"limit": "2", "retryPolicy": "OnError"}}`)
	execErr := launcher.Execute(context.Background())
	require.Error(t, execErr)
	assert.ErrorIs(t, execErr, errNonNumericMetric)
	assert.Contains(t, execErr.Error(), "metrics.converged (bool)")

	task := getTaskForTest(t, launcher, launcher.options.Task.GetTaskId())
	assert.Equal(t, apiv2.PipelineTask_FAILED, task.GetState())
	assert.Contains(t, task.GetStatusMetadata().GetMessage(), "metrics.converged (bool)")
	assert.ElementsMatch(t, []string{"metrics/accuracy=0.5", "dataset/dataset=0"}, outputArtifactValues(task))
	require.Len(t, task.GetOutputs().GetParameters(), 1)
	assert.Equal(t, "score", task.GetOutputs().GetParameters()[0].GetParameterKey())
	assert.InDelta(t, 0.5, task.GetOutputs().GetParameters()[0].GetValue().GetNumberValue(), 1e-9)

	parent := getTaskForTest(t, launcher, launcher.options.ParentTask.GetTaskId())
	assert.Empty(t, parent.GetOutputs().GetArtifacts(), "a failed task must not propagate artifacts to its parent DAG")
	assert.Empty(t, parent.GetOutputs().GetParameters(), "a failed task must not propagate parameters to its parent DAG")
}

func TestLauncherV2_Execute_RetriedNonNumericMetricLeavesNoStaleOutputs(t *testing.T) {
	tests := []struct {
		name          string
		attempts      []string
		wantState     apiv2.PipelineTask_TaskState
		wantArtifacts []string
		wantScore     float64
		wantInParent  bool
	}{
		{
			name:          "success after two failed attempts",
			attempts:      []string{mixedMetricsOutput, mixedMetricsOutput, numericMetricsOutput},
			wantState:     apiv2.PipelineTask_SUCCEEDED,
			wantArtifacts: []string{"metrics/accuracy=0.9", "dataset/dataset=0"},
			wantScore:     0.9,
			wantInParent:  true,
		},
		{
			name:          "every attempt fails",
			attempts:      []string{mixedMetricsOutput, mixedMetricsOutput, mixedMetricsOutput},
			wantState:     apiv2.PipelineTask_FAILED,
			wantArtifacts: []string{"metrics/accuracy=0.5", "dataset/dataset=0"},
			wantScore:     0.5,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first := newMetricsLauncherInDAG(t, test.attempts[0])
			taskID := first.options.Task.GetTaskId()
			parentID := first.options.ParentTask.GetTaskId()
			for index, output := range test.attempts {
				// Argo starts a new launcher pod for the same KFP task.
				launcher := newMetricsLauncherInDAG(t, output)
				launcher.clientManager = first.clientManager
				launcher.options.Task = getTaskForTest(t, first, taskID)
				launcher.options.ParentTask = getTaskForTest(t, first, parentID)
				stageArgoTemplate(t, launcher, `{"retryStrategy": {"limit": "2", "retryPolicy": "OnFailure"}}`)
				t.Setenv(EnvRetryIndex, strconv.Itoa(index))

				err := launcher.Execute(context.Background())
				if output == numericMetricsOutput {
					require.NoError(t, err)
				} else {
					assert.ErrorIs(t, err, errNonNumericMetric)
				}
				if index < len(test.attempts)-1 {
					task := getTaskForTest(t, first, taskID)
					assert.Equal(t, apiv2.PipelineTask_FAILED, task.GetState())
					assert.Empty(t, outputArtifactValues(task), "attempt %d may be retried", index)
					assert.Empty(t, task.GetOutputs().GetParameters(), "attempt %d may be retried", index)
				}
			}

			task := getTaskForTest(t, first, taskID)
			assert.Equal(t, test.wantState, task.GetState())
			assert.ElementsMatch(t, test.wantArtifacts, outputArtifactValues(task))
			require.NotEmpty(t, task.GetOutputs().GetParameters())
			for _, param := range task.GetOutputs().GetParameters() {
				assert.InDelta(t, test.wantScore, param.GetValue().GetNumberValue(), 1e-9)
			}
			parent := getTaskForTest(t, first, parentID)
			if test.wantInParent {
				assert.ElementsMatch(t, test.wantArtifacts, outputArtifactValues(parent))
				assert.NotEmpty(t, parent.GetOutputs().GetParameters())
			} else {
				assert.Empty(t, outputArtifactValues(parent))
				assert.Empty(t, parent.GetOutputs().GetParameters())
			}
		})
	}
}

func TestFailedAttemptMayBeRetried(t *testing.T) {
	tests := []struct {
		name          string
		template      string
		envIndex      string
		nodeName      string
		attemptLength time.Duration
		want          bool
	}{
		{name: "bundled OnError default", template: `{"retryStrategy": {"limit": "2", "retryPolicy": "OnError"}}`, nodeName: "run.impl(0)"},
		{name: "set_retry without policy inherits OnError", template: `{"retryStrategy": {"limit": "2", "retryPolicy": "OnError", "backoff": {"duration": "0", "factor": "2", "maxDuration": "3600"}}}`, envIndex: "0"},
		{name: "set_retry without any policy", template: `{"retryStrategy": {"limit": "2"}}`, envIndex: "0", want: true},
		{name: "OnFailure with a retry left", template: `{"retryStrategy": {"limit": 2, "retryPolicy": "OnFailure"}}`, envIndex: "1", want: true},
		{name: "OnFailure on the last attempt", template: `{"retryStrategy": {"limit": "2", "retryPolicy": "OnFailure"}}`, envIndex: "2"},
		{name: "zero retries", template: `{"retryStrategy": {"limit": "0", "retryPolicy": "Always"}}`, envIndex: "0"},
		{name: "no limit", template: `{"retryStrategy": {"retryPolicy": "Always"}}`, envIndex: "9", want: true},
		{name: "deployment default retries failures", template: `{"retryStrategy": {"limit": "2", "retryPolicy": "OnFailure"}}`, nodeName: "run.impl(0)", want: true},
		{name: "deployment default on the last attempt", template: `{"retryStrategy": {"limit": "2", "retryPolicy": "OnFailure"}}`, nodeName: "run.impl(2)"},
		{name: "within maxDuration", template: `{"retryStrategy": {"limit": "2", "retryPolicy": "OnFailure", "backoff": {"maxDuration": "3600"}}}`, envIndex: "0", attemptLength: 59 * time.Minute, want: true},
		{name: "past maxDuration", template: `{"retryStrategy": {"limit": "2", "retryPolicy": "OnFailure", "backoff": {"maxDuration": "3600"}}}`, envIndex: "0", attemptLength: 61 * time.Minute},
		{name: "no strategy", template: `{}`, nodeName: "run.impl"},
		{name: "no strategy below a numbered DAG", template: `{}`, nodeName: "run(0).impl"},
		{name: "workflow-level strategy", template: `{}`, nodeName: "run.impl(0)", want: true},
		{name: "no strategy and failed pod lookup", template: `{}`, want: true},
		{name: "unknown index", template: `{"retryStrategy": {"limit": "2", "retryPolicy": "OnFailure"}}`, nodeName: "run.impl", want: true},
		{name: "invalid template", template: `{`, want: true},
		{name: "missing template", want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(EnvRetryIndex, test.envIndex)
			launcher := newMetricsLauncherInDAG(t, mixedMetricsOutput)
			if test.template != "" {
				stageArgoTemplate(t, launcher, test.template)
			}
			if test.nodeName != "" {
				_, err := launcher.clientManager.K8sClient().CoreV1().Pods("default").Create(context.Background(), &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:        launcher.options.PodName,
						Annotations: map[string]string{"workflows.argoproj.io/node-name": test.nodeName},
					},
				}, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			assert.Equal(t, test.want, launcher.failedAttemptMayBeRetried(context.Background(), time.Now().Add(-test.attemptLength)))
		})
	}
}

func TestUploadOutputArtifacts_DoesNotLetExecutorLogsOverwriteRetryQualifiedURI(t *testing.T) {
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"executor-logs": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{
							Name: "executor-logs",
							Uri:  "minio://bucket/logs/executor-logs-2",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Artifact"},
							},
						}},
					},
				},
			},
		},
		options: LauncherV2Options{
			Namespace: "default",
			Run:       &apiv2.Run{RunId: "run-1"},
			Task:      &apiv2.PipelineTask{TaskId: "task-1"},
		},
		batchUpdater: NewBatchUpdater(),
		objectStore:  NewMockObjectStoreClient(),
	}

	err := launcher.uploadOutputArtifacts(context.Background(), &pipelinespec.ExecutorOutput{
		Artifacts: map[string]*pipelinespec.ArtifactList{
			"executor-logs": {
				Artifacts: []*pipelinespec.RuntimeArtifact{{
					Uri: "minio://bucket/logs/executor-logs",
				}},
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, launcher.batchUpdater.artifacts, 1)
	assert.Equal(t, "minio://bucket/logs/executor-logs-2", *launcher.batchUpdater.artifacts[0].request.Artifact.Uri)
}

func TestUploadExecutorLogsArtifact_RetriesWithSessionRefresh(t *testing.T) {
	mockObjectStore := NewMockObjectStoreClient()
	mockObjectStore.UploadErrors = []error{
		transientArtifactUploadError{message: "temporary log upload failure"},
		nil,
	}
	mockAPI := kfpapi.NewMockAPI()
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"executor-logs": {
						Artifacts: []*pipelinespec.RuntimeArtifact{{
							Name: "executor-logs",
							Uri:  "minio://bucket/logs/executor-logs-0",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Artifact"},
							},
						}},
					},
				},
			},
		},
		options: LauncherV2Options{
			Namespace:   "default",
			PublishLogs: "true",
			Run:         &apiv2.Run{RunId: "run-1"},
			Task:        &apiv2.PipelineTask{TaskId: "task-1"},
		},
		clientManager: client_manager.NewFakeClientManager(fake.NewClientset(), mockAPI),
		batchUpdater:  NewBatchUpdater(),
		objectStore:   mockObjectStore,
	}

	err := launcher.uploadExecutorLogsArtifact(context.Background())
	require.NoError(t, err)
	require.Len(t, mockObjectStore.UploadCalls, 2)
	assert.Equal(t, 1, mockObjectStore.RefreshCalls)
}

func Test_get_log_Writer(t *testing.T) {
	old := osCreateFunc
	defer func() { osCreateFunc = old }()

	osCreateFunc = func(name string) (*os.File, error) {
		tmpdir := t.TempDir()
		file, _ := os.CreateTemp(tmpdir, "*")
		return file, nil
	}

	tests := []struct {
		name        string
		artifacts   map[string]*pipelinespec.ArtifactList
		multiWriter bool
	}{
		{
			"single writer - no key logs",
			map[string]*pipelinespec.ArtifactList{
				"notLog": {},
			},
			false,
		},
		{
			"single writer - key log has empty list",
			map[string]*pipelinespec.ArtifactList{
				"logs": {
					Artifacts: []*pipelinespec.RuntimeArtifact{},
				},
			},
			false,
		},
		{
			"single writer - malformed uri",
			map[string]*pipelinespec.ArtifactList{
				"logs": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Uri: "",
						},
					},
				},
			},
			false,
		},
		{
			"multiwriter",
			map[string]*pipelinespec.ArtifactList{
				"executor-logs": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Uri: "minio://testinguri",
						},
					},
				},
			},
			true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writer := getLogWriter(test.artifacts)
			if test.multiWriter == false {
				assert.Equal(t, os.Stdout, writer)
			} else {
				assert.IsType(t, io.MultiWriter(), writer)
			}
		})
	}
}

func TestQualifyExecutorLogsForRetry_UsesRetryEnv(t *testing.T) {
	t.Setenv(EnvRetryIndex, "2")
	executorInput := &pipelinespec.ExecutorInput{
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"executor-logs": {
					Artifacts: []*pipelinespec.RuntimeArtifact{{
						Uri: "minio://bucket/logs/executor-logs",
					}},
				},
			},
		},
	}

	qualifyExecutorLogsForRetry(context.Background(), executorInput, "true", "", nil, "", "pod-uid")
	require.Equal(t, "minio://bucket/logs/attempts/pod-uid/executor-logs-2", executorInput.GetOutputs().GetArtifacts()["executor-logs"].Artifacts[0].GetUri())
}

// A successful driver survives manual retry, so every executor receives the
// same original log URI even when its automatic retry index restarts at zero.
func TestQualifyExecutorLogsURI_PreservesManualRetryHistory(t *testing.T) {
	base := &pipelinespec.ExecutorInput{
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"executor-logs": {Artifacts: []*pipelinespec.RuntimeArtifact{{
					Uri:        "minio://bucket/task/driver-prefix/executor-logs",
					CustomPath: proto.String("/logs/executor-logs"),
				}}},
				"model": {Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: "minio://bucket/task/model"}}},
			},
		},
	}
	storedLogs := make(map[string]string)
	for _, attempt := range []struct{ podUID, index, output string }{
		{"initial-pod", "0", "initial failure"},
		{"automatic-pod", "1", "automatic retry failure"},
		{"manual-pod", "0", "manual retry failure"},
		{"second-manual-pod", "0", "successful retry"},
	} {
		input := proto.Clone(base).(*pipelinespec.ExecutorInput)
		artifacts := input.GetOutputs().GetArtifacts()
		qualifyExecutorLogsURI(artifacts, attempt.index, attempt.podUID)
		log := artifacts["executor-logs"].Artifacts[0]
		require.Equal(t, "minio://bucket/task/driver-prefix/attempts/"+attempt.podUID+"/executor-logs-"+attempt.index, log.Uri)
		require.Equal(t, "/logs/attempts/"+attempt.podUID+"/executor-logs-"+attempt.index, log.GetCustomPath())
		require.Equal(t, "minio://bucket/task/model", artifacts["model"].Artifacts[0].Uri)
		require.NotContains(t, storedLogs, log.Uri, "new execution must not overwrite earlier output")
		storedLogs[log.Uri] = attempt.output
		qualified := proto.Clone(input)
		qualifyExecutorLogsURI(artifacts, attempt.index, attempt.podUID)
		require.True(t, proto.Equal(qualified, input), "qualification must be idempotent")
	}
	require.Len(t, storedLogs, 4)
	require.Contains(t, storedLogs, "minio://bucket/task/driver-prefix/attempts/initial-pod/executor-logs-0")
}

func TestQualifyExecutorLogsForRetry_PublicationDisabled(t *testing.T) {
	input := &pipelinespec.ExecutorInput{Outputs: &pipelinespec.ExecutorInput_Outputs{
		Artifacts: map[string]*pipelinespec.ArtifactList{
			"executor-logs": {Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: "minio://bucket/executor-logs"}}},
		},
	}}
	original := proto.Clone(input)
	qualifyExecutorLogsForRetry(context.Background(), input, "false", "", nil, "", "pod-uid")
	require.True(t, proto.Equal(original, input))
}

func TestExecutorLogAttemptPath(t *testing.T) {
	for _, tc := range []struct{ name, input, expected string }{
		{"empty", "", ""},
		{"relative", "executor-logs", "attempts/pod-uid/executor-logs-0"},
		{"already retry qualified", "s3://bucket/logs/executor-logs-0", "s3://bucket/logs/attempts/pod-uid/executor-logs-0"},
		{"already invocation qualified", "s3://bucket/logs/attempts/pod-uid/executor-logs-0", "s3://bucket/logs/attempts/pod-uid/executor-logs-0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, executorLogAttemptPath(tc.input, "0", "pod-uid"))
		})
	}
}

// Tests happy and unhappy paths for constructing a new LauncherV2
func Test_NewLauncherV2(t *testing.T) {
	var testCmdArgs = []string{"sh", "-c", "echo \"hello world\""}

	mockAPI := kfpapi.NewMockAPI()
	var testLauncherV2Deps = client_manager.NewFakeClientManager(
		fake.NewSimpleClientset(),
		mockAPI,
	)

	var testValidLauncherV2Opts = LauncherV2Options{
		Namespace:    "my-namespace",
		PodName:      "my-pod",
		PodUID:       "abcd",
		PipelineName: "test-pipeline",
		PipelineSpec: &structpb.Struct{},
	}

	type args struct {
		executorInputJSON string
		cmdArgs           []string
		opts              LauncherV2Options
		cm                client_manager.ClientManagerInterface
	}
	tests := []struct {
		name        string
		args        *args
		expectedErr error
	}{
		{
			name: "happy path",
			args: &args{
				executorInputJSON: "{}",
				cmdArgs:           testCmdArgs,
				opts:              testValidLauncherV2Opts,
				cm:                testLauncherV2Deps,
			},
			expectedErr: nil,
		},
		{
			name: "invalid executorInput",
			args: &args{
				executorInputJSON: "{",
				cmdArgs:           testCmdArgs,
				opts:              testValidLauncherV2Opts,
				cm:                testLauncherV2Deps,
			},
			expectedErr: errors.New("unexpected EOF"),
		},
		{
			name: "missing cmdArgs",
			args: &args{
				executorInputJSON: "{}",
				cmdArgs:           []string{},
				opts:              testValidLauncherV2Opts,
				cm:                testLauncherV2Deps,
			},
			expectedErr: errors.New("command and arguments are empty"),
		},
		{
			name: "invalid opts",
			args: &args{
				executorInputJSON: "{}",
				cmdArgs:           testCmdArgs,
				opts:              LauncherV2Options{},
				cm:                testLauncherV2Deps,
			},
			expectedErr: errors.New("invalid launcher options: must specify Namespace"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			args := test.args
			_, err := NewLauncherV2(args.executorInputJSON, args.cmdArgs, &args.opts, args.cm)
			if test.expectedErr != nil {
				assert.ErrorContains(t, err, test.expectedErr.Error())
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func Test_retrieve_artifact_path(t *testing.T) {
	customPath := "/var/lib/kubelet/pods/pod-uid/volumes/kubernetes.io~csi/pvc-uuid/mount"
	tests := []struct {
		name         string
		artifact     *pipelinespec.RuntimeArtifact
		expectedPath string
	}{
		{
			"Artifact with no custom path",
			&pipelinespec.RuntimeArtifact{
				Uri: "gs://bucket/path/to/artifact",
			},
			"/gcs/bucket/path/to/artifact",
		},
		{
			"Artifact with custom path",
			&pipelinespec.RuntimeArtifact{
				Uri:        "gs://bucket/path/to/artifact",
				CustomPath: &customPath,
			},
			customPath,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path, err := retrieveArtifactPath(test.artifact)
			assert.Nil(t, err)
			assert.Equal(t, path, test.expectedPath)
		})
	}
}

// recordingPluginDispatcher records OnTaskEnd calls for launcher lifecycle tests.
type recordingPluginDispatcher struct {
	plugins.NoOpDispatcher
	endCount      int
	endStates     []apiv2.PipelineTask_TaskState
	endMetrics    []map[string]float64
	endParameters []map[string]interface{}
	endErr        error
}

func (r *recordingPluginDispatcher) OnTaskEnd(_ context.Context, taskInfo *plugins.TaskInfo) error {
	r.endCount++
	if taskInfo != nil {
		r.endStates = append(r.endStates, taskInfo.RunStatus)
		r.endMetrics = append(r.endMetrics, taskInfo.ScalarMetrics)
		r.endParameters = append(r.endParameters, taskInfo.Parameters)
	}
	return r.endErr
}

func pipelineSpecStructForLauncherPluginTest(t *testing.T) *structpb.Struct {
	t.Helper()
	pipelineSpec := &pipelinespec.PipelineSpec{
		PipelineInfo: &pipelinespec.PipelineInfo{Name: "plugin-lifecycle"},
		Root: &pipelinespec.ComponentSpec{
			Implementation: &pipelinespec.ComponentSpec_Dag{
				Dag: &pipelinespec.DagSpec{
					Tasks: map[string]*pipelinespec.PipelineTaskSpec{},
				},
			},
		},
		SchemaVersion: "2.1.0",
	}
	pipelineSpecJSON, err := protojson.Marshal(pipelineSpec)
	require.NoError(t, err)
	pipelineSpecStruct := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(pipelineSpecJSON, pipelineSpecStruct))
	return pipelineSpecStruct
}

func newLauncherForPluginLifecycleTest(
	t *testing.T,
	recorder *recordingPluginDispatcher,
	cmdErr error,
) *LauncherV2 {
	t.Helper()
	return newLauncherForPluginLifecycleTestWithIO(t, recorder, cmdErr, nil, []byte("{}"))
}

func newLauncherForPluginLifecycleTestWithIO(
	t *testing.T,
	recorder *recordingPluginDispatcher,
	cmdErr error,
	executorInput *pipelinespec.ExecutorInput,
	outputMetadata []byte,
) *LauncherV2 {
	t.Helper()

	if executorInput == nil {
		executorInput = &pipelinespec.ExecutorInput{
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				OutputFile: "/tmp/kfp_outputs/output_metadata.json",
			},
		}
	}
	executorInputJSON, err := protojson.Marshal(executorInput)
	require.NoError(t, err)

	mockAPI := kfpapi.NewMockAPI()
	clientManager := client_manager.NewFakeClientManager(fake.NewClientset(), mockAPI)

	run := &apiv2.Run{
		RunId: "plugin-run",
		PipelineSource: &apiv2.Run_PipelineSpec{
			PipelineSpec: pipelineSpecStructForLauncherPluginTest(t),
		},
	}
	mockAPI.AddRun(run)

	task := &apiv2.PipelineTask{
		TaskId: "plugin-task",
		RunId:  run.GetRunId(),
		Name:   "plugin-task",
		State:  apiv2.PipelineTask_RUNNING,
		Type:   apiv2.PipelineTask_RUNTIME,
	}
	_, err = mockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		Task: task, RunId: task.GetRunId(),
	})
	require.NoError(t, err)

	// A separate copy for the launcher to mutate in memory, so a test asserting
	// what the mock API store holds only sees it through an actual RPC call,
	// not through this pointer being shared with m.tasks.
	launcherTask, ok := proto.Clone(task).(*apiv2.PipelineTask)
	require.True(t, ok)

	opts := &LauncherV2Options{
		Namespace:        "default",
		PodName:          "plugin-pod",
		PodUID:           "plugin-pod-uid",
		PipelineName:     "plugin-lifecycle",
		ComponentSpec:    &pipelinespec.ComponentSpec{},
		TaskSpec:         &pipelinespec.PipelineTaskSpec{TaskInfo: &pipelinespec.PipelineTaskInfo{Name: "plugin-task"}},
		Run:              run,
		Task:             launcherTask,
		PipelineSpec:     pipelineSpecStructForLauncherPluginTest(t),
		PluginDispatcher: recorder,
	}

	launcher, err := NewLauncherV2(string(executorInputJSON), []string{"sh", "-c", "true"}, opts, clientManager)
	require.NoError(t, err)

	mockFS := NewMockFileSystem()
	mockFS.SetFileContent("/tmp/kfp_outputs/output_metadata.json", outputMetadata)
	mockCmd := NewMockCommandExecutor()
	mockCmd.RunError = cmdErr
	launcher.WithFileSystem(mockFS).
		WithCommandExecutor(mockCmd).
		WithObjectStore(NewMockObjectStoreClient())
	return launcher
}

func TestLauncherV2_PluginLifecycle_SuccessfulExecuteEndsOnceSucceeded(t *testing.T) {
	recorder := &recordingPluginDispatcher{}
	launcher := newLauncherForPluginLifecycleTest(t, recorder, nil)

	err := launcher.Execute(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, recorder.endCount, "launcher must close the plugin task exactly once after driver handoff")
	require.Len(t, recorder.endStates, 1)
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, recorder.endStates[0])
}

func TestLauncherV2_PluginLifecycle_OnTaskEndReceivesMetricsAndInputParams(t *testing.T) {
	recorder := &recordingPluginDispatcher{}
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"learning_rate": structpb.NewNumberValue(0.01),
				"model_name":    structpb.NewStringValue("resnet"),
			},
		},
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			OutputFile: "/tmp/kfp_outputs/output_metadata.json",
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"metrics": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Name: "metrics",
							Uri:  "s3://bucket/output/metrics",
							Type: &pipelinespec.ArtifactTypeSchema{
								Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Metrics"},
							},
						},
					},
				},
			},
		},
	}
	// SDK-shaped runtime payload omits type; declared system.Metrics must still drive extraction.
	// Output parameter names deliberately differ from input names.
	outputMetadata := []byte(`{
		"artifacts": {
			"metrics": {
				"artifacts": [{
					"name": "metrics",
					"metadata": {"accuracy": 0.97, "loss": 0.03}
				}]
			}
		},
		"parameterValues": {
			"accuracy": 0.99
		}
	}`)

	launcher := newLauncherForPluginLifecycleTestWithIO(t, recorder, nil, executorInput, outputMetadata)
	err := launcher.Execute(context.Background())
	require.NoError(t, err)

	assert.Equal(t, 1, recorder.endCount)
	require.Len(t, recorder.endMetrics, 1)
	require.Len(t, recorder.endParameters, 1)
	assert.Equal(t, map[string]float64{"accuracy": 0.97, "loss": 0.03}, recorder.endMetrics[0])
	assert.Equal(t, map[string]interface{}{
		"learning_rate": 0.01,
		"model_name":    "resnet",
	}, recorder.endParameters[0], "OnTaskEnd must receive task input parameters, not executor outputs")
	assert.NotContains(t, recorder.endParameters[0], "accuracy")
}

func TestLauncherV2_PluginLifecycle_OnTaskEndErrorPreservesExecutionError(t *testing.T) {
	recorder := &recordingPluginDispatcher{endErr: errors.New("plugin end failed")}
	launcher := newLauncherForPluginLifecycleTest(t, recorder, errors.New("component crashed"))

	err := launcher.Execute(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "component crashed", "original execution error must be preserved when end hook also fails")
	assert.NotContains(t, err.Error(), "plugin end failed")
	assert.Equal(t, 1, recorder.endCount)
	require.Len(t, recorder.endStates, 1)
	assert.Equal(t, apiv2.PipelineTask_FAILED, recorder.endStates[0])
}

func TestLauncherV2_PluginLifecycle_FinalizationFailureEndsPluginAsFailed(t *testing.T) {
	recorder := &recordingPluginDispatcher{}
	launcher := newLauncherForPluginLifecycleTest(t, recorder, nil)

	failingAPI := &finalizationFailureAPI{
		API:               launcher.clientManager.KFPAPIClient(),
		updateStatusesErr: errors.New("propagation failed"),
	}
	launcher.clientManager = client_manager.NewFakeClientManager(
		launcher.clientManager.K8sClient(),
		failingAPI,
	)

	err := launcher.Execute(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to update statuses")
	assert.Equal(t, 1, recorder.endCount)
	require.Len(t, recorder.endStates, 1)
	assert.Equal(t, apiv2.PipelineTask_FAILED, recorder.endStates[0],
		"OnTaskEnd must run after finalization and observe FAILED, not SUCCEEDED")

	persisted, getErr := failingAPI.GetTask(context.Background(), &apiv2.GetTaskRequest{
		TaskId: launcher.options.Task.GetTaskId(),
		RunId:  launcher.options.Task.GetRunId(),
	})
	require.NoError(t, getErr)
	assert.Equal(t, apiv2.PipelineTask_FAILED, persisted.GetState())
}

func TestScalarMetricsFromExecutorOutput_UsesDeclaredTypeForSDKShapedRuntime(t *testing.T) {
	declared := &pipelinespec.ExecutorInput_Outputs{
		Artifacts: map[string]*pipelinespec.ArtifactList{
			"metrics": {
				Artifacts: []*pipelinespec.RuntimeArtifact{
					{
						Name: "metrics",
						Type: &pipelinespec.ArtifactTypeSchema{
							Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Metrics"},
						},
					},
				},
			},
		},
	}
	// SDK runtime payloads intentionally omit type.
	runtime := &pipelinespec.ExecutorOutput{
		Artifacts: map[string]*pipelinespec.ArtifactList{
			"metrics": {
				Artifacts: []*pipelinespec.RuntimeArtifact{
					{
						Name: "metrics",
						Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{
							"accuracy": structpb.NewNumberValue(0.97),
							"loss":     structpb.NewNumberValue(0.03),
						}},
					},
				},
			},
		},
	}

	got := scalarMetricsFromExecutorOutput(declared, runtime)
	require.Equal(t, map[string]float64{"accuracy": 0.97, "loss": 0.03}, got)

	// Without declared type, metrics must not be extracted from untyped runtime.
	assert.Nil(t, scalarMetricsFromExecutorOutput(nil, runtime))
}

func TestParameterValuesToInterfaces_UsesInputMap(t *testing.T) {
	inputs := map[string]*structpb.Value{
		"learning_rate": structpb.NewNumberValue(0.01),
		"model_name":    structpb.NewStringValue("resnet"),
	}
	outputs := map[string]*structpb.Value{
		"accuracy": structpb.NewNumberValue(0.99),
	}

	gotInputs := parameterValuesToInterfaces(inputs)
	require.Equal(t, map[string]interface{}{
		"learning_rate": 0.01,
		"model_name":    "resnet",
	}, gotInputs)

	gotOutputs := parameterValuesToInterfaces(outputs)
	require.Equal(t, map[string]interface{}{"accuracy": 0.99}, gotOutputs)
	assert.NotEqual(t, gotInputs, gotOutputs)
}

// A launcher that is killed before it reports (OOMKilled, evicted) never reaches the task update at
// the end of Execute. The executor pod has to be on the stored task before user code starts, or the
// API server cannot tie the dead pod to the task.
func TestLauncherV2_Execute_RecordsExecutorPodBeforeRunningUserCode(t *testing.T) {
	launcher := newLauncherForPluginLifecycleTest(t, &recordingPluginDispatcher{}, nil)
	apiClient := launcher.clientManager.KFPAPIClient()

	var podsWhenUserCodeRan []*apiv2.PipelineTask_TaskPod
	mockCmd, ok := launcher.cmdExecutor.(*MockCommandExecutor)
	require.True(t, ok)
	mockCmd.RunFunc = func(ctx context.Context, _ string, _ []string, _ io.Reader, _, _ io.Writer) error {
		stored, err := apiClient.GetTask(ctx, &apiv2.GetTaskRequest{TaskId: "plugin-task", RunId: "plugin-run"})
		require.NoError(t, err)
		podsWhenUserCodeRan = stored.GetPods()
		return errors.New("signal: killed")
	}

	require.Error(t, launcher.Execute(context.Background()))

	require.Len(t, podsWhenUserCodeRan, 1)
	assert.Equal(t, "plugin-pod", podsWhenUserCodeRan[0].GetName())
	assert.Equal(t, "plugin-pod-uid", podsWhenUserCodeRan[0].GetUid())
	assert.Equal(t, apiv2.PipelineTask_EXECUTOR, podsWhenUserCodeRan[0].GetType())
}

// If the write that records the executor pod identity fails, the attempt must fail outright
// instead of continuing: a best-effort write here would let the one gap this PR exists to close
// reopen silently, just with a different trigger (a failed write instead of a killed launcher).
func TestLauncherV2_Execute_FailsAttemptWhenExecutorPodWriteFails(t *testing.T) {
	recorder := &recordingPluginDispatcher{}
	launcher := newLauncherForPluginLifecycleTest(t, recorder, nil)

	failingAPI := &finalizationFailureAPI{
		API:           launcher.clientManager.KFPAPIClient(),
		updateTaskErr: errors.New("apiserver unavailable"),
	}
	launcher.clientManager = client_manager.NewFakeClientManager(
		launcher.clientManager.K8sClient(),
		failingAPI,
	)

	var userCodeRan bool
	mockCmd, ok := launcher.cmdExecutor.(*MockCommandExecutor)
	require.True(t, ok)
	mockCmd.RunFunc = func(ctx context.Context, _ string, _ []string, _ io.Reader, _, _ io.Writer) error {
		userCodeRan = true
		return nil
	}

	err := launcher.Execute(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "record executor pod")
	assert.False(t, userCodeRan, "user code must not run once the executor pod write has failed")

	assert.Equal(t, apiv2.PipelineTask_FAILED, launcher.options.Task.GetState())
	assert.Equal(t, 1, recorder.endCount)
	require.Len(t, recorder.endStates, 1)
	assert.Equal(t, apiv2.PipelineTask_FAILED, recorder.endStates[0],
		"OnTaskEnd must observe FAILED even though finalization itself succeeded")
}

func TestLocalPathForURI_OCI(t *testing.T) {
	tests := []struct {
		uri        string
		want       string
		wantLegacy string
	}{
		{
			uri:        "oci://registry.example/team/a_b:v1",
			want:       "/oci-v2/registry.example/team/a_b:v1/.kfp-modelcar/models",
			wantLegacy: "/oci/registry.example_team_a_b:v1/models",
		},
		{
			uri:        "oci://registry.example/team/a/b:v1",
			want:       "/oci-v2/registry.example/team/a/b:v1/.kfp-modelcar/models",
			wantLegacy: "/oci/registry.example_team_a_b:v1/models",
		},
	}
	for _, test := range tests {
		t.Run(test.uri, func(t *testing.T) {
			got, err := LocalPathForURI(test.uri)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			gotLegacy, err := LegacyOCILocalPath(test.uri)
			require.NoError(t, err)
			assert.Equal(t, test.wantLegacy, gotLegacy)
		})
	}

	for _, uri := range []string{"oci://", "oci://registry.example//b:v1", "oci://registry.example/../b:v1", "oci://registry.example/.kfp-modelcar/b:v1"} {
		t.Run(uri, func(t *testing.T) {
			_, err := LocalPathForURI(uri)
			assert.ErrorContains(t, err, "invalid OCI artifact URI")
			_, err = LegacyOCILocalPath(uri)
			assert.ErrorContains(t, err, "invalid OCI artifact URI")
		})
	}
}

func TestModelcarPathsFollowTheMountedDirectory(t *testing.T) {
	const uri = "oci://registry.example/team/model:v1"
	tests := []struct {
		name string
		// mountDirs are the directories the driver mounted, relative to ARTIFACT_LOCAL_PATH.
		mountDirs []string
		wantDir   string
	}{
		{
			name:      "an older driver mounts only the legacy directory",
			mountDirs: []string{"oci/registry.example_team_model:v1"},
			wantDir:   "oci/registry.example_team_model:v1",
		},
		{
			name:      "the current driver mounts both directories",
			mountDirs: []string{"oci-v2/registry.example/team/model:v1/.kfp-modelcar", "oci/registry.example_team_model:v1"},
			wantDir:   "oci-v2/registry.example/team/model:v1/.kfp-modelcar",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ARTIFACT_LOCAL_PATH", root)
			// The modelcar sidecar links its model into each mounted directory.
			for _, dir := range test.mountDirs {
				require.NoError(t, os.MkdirAll(filepath.Join(root, dir, "models"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(root, dir, "models", "model.txt"), []byte(dir), 0o644))
			}
			artifacts := map[string]*pipelinespec.ArtifactList{
				"model": {Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: uri}}},
			}

			localPath, err := retrieveArtifactPath(artifacts["model"].Artifacts[0])
			require.NoError(t, err)
			ready := make(chan error, 1)
			go func() { ready <- waitForModelcar(uri, localPath) }()
			select {
			case err := <-ready:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatalf("waiting for the modelcar at %s did not return", localPath)
			}

			placeholders, err := getPlaceholders(&pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{Artifacts: artifacts},
			})
			require.NoError(t, err)
			content, err := os.ReadFile(filepath.Join(placeholders["{{$.inputs.artifacts['model'].path}}"], "model.txt"))
			require.NoError(t, err)
			assert.Equal(t, test.wantDir, string(content))

			stopWaitingArtifacts(artifacts)
			assert.FileExists(t, filepath.Join(root, test.wantDir, "launcher-complete"))
		})
	}
}
