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

package resolver

import (
	"fmt"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestResolveInputParameter_RuntimePipelineJobTimes(t *testing.T) {
	createTime := "2026-08-10T18:10:00Z"
	scheduleTime := "2026-08-10T18:40:00Z"
	parentTask := &apiv2.PipelineTask{
		TaskId: "parent-task",
		Name:   "parent",
	}
	opts := common.Options{
		ParentTask:                 parentTask,
		Run:                        &apiv2.Run{RunId: "run-1"},
		PipelineJobCreateTimeUTC:   createTime,
		PipelineJobScheduleTimeUTC: scheduleTime,
	}

	tests := []struct {
		name        string
		placeholder string
		want        string
	}{
		{
			name:        "create time placeholder",
			placeholder: "{{$.pipeline_job_create_time_utc}}",
			want:        createTime,
		},
		{
			name:        "schedule time placeholder",
			placeholder: "{{$.pipeline_job_schedule_time_utc}}",
			want:        scheduleTime,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolved, ioType, err := ResolveInputParameter(opts, common.InputParamConstant(test.placeholder), nil)
			require.NoError(t, err)
			require.NotNil(t, resolved)
			assert.Equal(t, apiv2.IOType_RUNTIME_VALUE_INPUT, ioType)
			assert.Equal(t, test.want, resolved.GetValue().GetStringValue())
			assert.Equal(t, parentTask.GetName(), resolved.GetProducer().GetTaskName())
		})
	}
}

func TestResolveTaskOutputParameter_FindsIterationScopedNonRuntimeProducer(t *testing.T) {
	tests := []struct {
		name         string
		producerType apiv2.PipelineTask_TaskType
	}{
		{
			name:         "dag producer",
			producerType: apiv2.PipelineTask_DAG,
		},
		{
			name:         "importer producer",
			producerType: apiv2.PipelineTask_IMPORTER,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parentTaskID := "loop-parent"
			parentTask := &apiv2.PipelineTask{
				TaskId: parentTaskID,
				Name:   "loop-body",
				Type:   apiv2.PipelineTask_LOOP,
			}

			outputValue := structpb.NewStringValue("resolved")
			producerTask := &apiv2.PipelineTask{
				TaskId:       "producer-task",
				Name:         "produce",
				ParentTaskId: util.StringPointer(parentTaskID),
				Type:         test.producerType,
				TypeAttributes: &apiv2.PipelineTask_TypeAttributes{
					IterationIndex: util.Int64Pointer(0),
				},
				Outputs: &apiv2.PipelineTask_InputOutputs{
					Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
						{
							ParameterKey: "result",
							Value:        outputValue,
							Producer: &apiv2.IOProducer{
								TaskName: "produce",
							},
						},
					},
				},
			}

			opts := common.Options{
				ParentTask:     parentTask,
				Run:            &apiv2.Run{Tasks: []*apiv2.PipelineTask{producerTask}},
				IterationIndex: 0,
			}

			paramSpec := common.InputParamTaskOutput("produce", "result")

			resolved, err := resolveTaskOutputParameter(opts, paramSpec, newRunIndex(opts.Run))
			require.NoError(t, err)
			require.NotNil(t, resolved)
			assert.Equal(t, "resolved", resolved.GetValue().GetStringValue())
		})
	}
}

func TestResolveTaskOutputParameter_CollectionBoundary(t *testing.T) {
	for _, producerType := range []apiv2.PipelineTask_TaskType{
		apiv2.PipelineTask_RUNTIME, apiv2.PipelineTask_DAG, apiv2.PipelineTask_LOOP,
	} {
		for _, value := range []*structpb.Value{
			structpb.NewNumberValue(605), ToListValue([]*structpb.Value{structpb.NewNumberValue(605)}),
		} {
			t.Run(producerType.String()+"/"+value.String(), func(t *testing.T) {
				parent := &apiv2.PipelineTask{TaskId: "outer", Name: "outer", Type: apiv2.PipelineTask_LOOP}
				output := iteratorParameter("result", 0, "")
				output.Value = value
				producer := &apiv2.PipelineTask{
					TaskId: "producer", Name: "produce", Type: producerType,
					ParentTaskId:   util.StringPointer("outer"),
					TypeAttributes: &apiv2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(0)},
					Outputs:        &apiv2.PipelineTask_InputOutputs{Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{output}},
				}
				resolved, ioType, err := ResolveInputParameter(common.Options{
					ParentTask: parent, IterationIndex: 0,
					Run: &apiv2.Run{Tasks: []*apiv2.PipelineTask{producer}},
				}, common.InputParamTaskOutput("produce", "result"), nil)
				require.NoError(t, err)
				if producerType != apiv2.PipelineTask_RUNTIME {
					assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, ioType)
					require.Len(t, resolved.GetValue().GetListValue().GetValues(), 1)
					assert.Equal(t, value, resolved.GetValue().GetListValue().GetValues()[0])
				} else {
					assert.Equal(t, apiv2.IOType_TASK_OUTPUT_INPUT, ioType)
					assert.Equal(t, value, resolved.GetValue())
				}
			})
		}
	}
}

func TestResolveTaskFinalStatus_FindsIterationScopedProducer(t *testing.T) {
	parentTaskID := "loop-parent"
	parentTask := &apiv2.PipelineTask{
		TaskId: parentTaskID,
		Name:   "loop-body",
		Type:   apiv2.PipelineTask_LOOP,
	}

	producerTask := &apiv2.PipelineTask{
		TaskId:       "producer-task",
		Name:         "produce",
		ParentTaskId: util.StringPointer(parentTaskID),
		Type:         apiv2.PipelineTask_RUNTIME,
		State:        apiv2.PipelineTask_FAILED,
		TypeAttributes: &apiv2.PipelineTask_TypeAttributes{
			IterationIndex: util.Int64Pointer(1),
		},
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{
			Message: "boom",
		},
	}

	opts := common.Options{
		ParentTask:     parentTask,
		Run:            &apiv2.Run{Tasks: []*apiv2.PipelineTask{producerTask}},
		RunName:        "run-name",
		IterationIndex: 1,
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "cleanup"},
			DependentTasks: []string{"produce"},
		},
	}

	paramSpec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{
				ProducerTask: "produce",
			},
		},
	}

	resolved, err := resolveTaskFinalStatus(opts, paramSpec)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, "FAILED", resolved.GetStructValue().GetFields()["state"].GetStringValue())
	assert.Equal(t, "produce", resolved.GetStructValue().GetFields()["pipelineTaskName"].GetStringValue())
	assert.Equal(t, float64(codes.Unknown), resolved.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["code"].GetNumberValue())
}

func TestResolveTaskFinalStatus_UsesOKCodeForSuccessfulTasks(t *testing.T) {
	parentTaskID := "parent"
	parentTask := &apiv2.PipelineTask{TaskId: parentTaskID, Name: "parent"}
	producerTask := &apiv2.PipelineTask{
		TaskId:       "producer-task",
		Name:         "produce",
		ParentTaskId: util.StringPointer(parentTaskID),
		Type:         apiv2.PipelineTask_RUNTIME,
		State:        apiv2.PipelineTask_SUCCEEDED,
	}
	opts := common.Options{
		ParentTask:     parentTask,
		Run:            &apiv2.Run{Tasks: []*apiv2.PipelineTask{producerTask}},
		RunName:        "run-name",
		IterationIndex: -1,
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "cleanup"},
			DependentTasks: []string{"produce"},
		},
	}
	paramSpec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{
				ProducerTask: "produce",
			},
		},
	}

	resolved, err := resolveTaskFinalStatus(opts, paramSpec)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, float64(codes.OK), resolved.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["code"].GetNumberValue())
}

func TestResolveParameters_AppliesSelectorAndStringCoercion(t *testing.T) {
	inputValue, err := structpb.NewValue(map[string]interface{}{"name": 42})
	require.NoError(t, err)

	parentTask := &apiv2.PipelineTask{
		TaskId: "parent-task",
		Inputs: &apiv2.PipelineTask_InputOutputs{
			Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
				{
					ParameterKey: "item",
					Value:        inputValue,
					Producer:     &apiv2.IOProducer{TaskName: "upstream"},
				},
			},
		},
	}

	opts := common.Options{
		ParentTask: parentTask,
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"name": {
						Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ComponentInputParameter{
							ComponentInputParameter: "item",
						},
						ParameterExpressionSelector: "struct_value.name",
					},
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"name": {ParameterType: pipelinespec.ParameterType_STRING},
				},
			},
		},
	}

	parameters, err := resolveParameters(opts)
	require.NoError(t, err)
	require.Len(t, parameters, 1)
	assert.Equal(t, "42", parameters[0].ParameterIO.GetValue().GetStringValue())
}

func TestResolveParameters_StaticCollectionPreservesOrderAndSelectors(t *testing.T) {
	first, err := structpb.NewValue(map[string]interface{}{"name": "first"})
	require.NoError(t, err)
	second, err := structpb.NewValue(map[string]interface{}{"name": "second"})
	require.NoError(t, err)

	opts := common.Options{
		ParentTask: &apiv2.PipelineTask{
			Inputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
					{ParameterKey: "first", Value: first},
					{ParameterKey: "second", Value: second},
				},
			},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"names": {
						Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterList{
							ParameterList: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListSpec{
								Items: []*pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec{
									{
										Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_ComponentInputParameter{
											ComponentInputParameter: "first",
										},
										ParameterExpressionSelector: "struct_value.name",
									},
									{
										Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_ComponentInputParameter{
											ComponentInputParameter: "second",
										},
										ParameterExpressionSelector: "struct_value.name",
									},
									{
										Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_ComponentInputParameter{
											ComponentInputParameter: "first",
										},
										ParameterExpressionSelector: "struct_value.name",
									},
								},
							},
						},
					},
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"names": {ParameterType: pipelinespec.ParameterType_LIST},
				},
			},
		},
	}

	parameters, err := resolveParameters(opts)
	require.NoError(t, err)
	require.Len(t, parameters, 1)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, parameters[0].ParameterIO.GetType())
	values := parameters[0].ParameterIO.GetValue().GetListValue().GetValues()
	require.Len(t, values, 3)
	assert.Equal(t, []string{"first", "second", "first"}, []string{
		values[0].GetStringValue(),
		values[1].GetStringValue(),
		values[2].GetStringValue(),
	})
}

func staticParameterListOptions(
	t *testing.T,
	parentInputs map[string]interface{},
	items ...*pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec,
) common.Options {
	t.Helper()
	parameters := make([]*apiv2.PipelineTask_InputOutputs_IOParameter, 0, len(parentInputs))
	for key, raw := range parentInputs {
		value, err := structpb.NewValue(raw)
		require.NoError(t, err)
		parameters = append(parameters, &apiv2.PipelineTask_InputOutputs_IOParameter{ParameterKey: key, Value: value})
	}
	return common.Options{
		ParentTask: &apiv2.PipelineTask{
			Inputs: &apiv2.PipelineTask_InputOutputs{Parameters: parameters},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"values": {
						Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterList{
							ParameterList: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListSpec{Items: items},
						},
					},
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"values": {ParameterType: pipelinespec.ParameterType_LIST},
				},
			},
		},
	}
}

func referenceItem(name, selector string) *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec {
	return &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_ComponentInputParameter{
			ComponentInputParameter: name,
		},
		ParameterExpressionSelector: selector,
	}
}

func constantItem(t *testing.T, raw interface{}) *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec {
	t.Helper()
	value, err := structpb.NewValue(raw)
	require.NoError(t, err)
	return &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_Constant{Constant: value},
	}
}

func TestResolveParameters_StaticListPreservesTypedReferencesAndConstants(t *testing.T) {
	opts := staticParameterListOptions(t,
		map[string]interface{}{"count": 3.0, "enabled": true, "text": `say "hi" \ bye`},
		referenceItem("count", ""),
		constantItem(t, `a "quoted" \ constant`),
		referenceItem("enabled", ""),
		constantItem(t, []interface{}{1.0, "nested"}),
		referenceItem("text", ""),
		constantItem(t, false),
	)

	parameters, err := resolveParameters(opts)
	require.NoError(t, err)
	require.Len(t, parameters, 1)
	got := parameters[0].ParameterIO.GetValue().AsInterface()
	assert.Equal(t, []interface{}{
		3.0,
		`a "quoted" \ constant`,
		true,
		[]interface{}{1.0, "nested"},
		`say "hi" \ bye`,
		false,
	}, got)
}

func TestResolveParameters_StaticListRejectsNonScalarSelectorResult(t *testing.T) {
	opts := staticParameterListOptions(t,
		map[string]interface{}{"config": `{"items": [1, 2]}`},
		referenceItem("config", `parseJson(string_value)["items"]`),
	)

	_, err := resolveParameters(opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must resolve to scalar values")
}

func TestResolveParameters_StaticListRejectsSelectorOnConstant(t *testing.T) {
	constant := constantItem(t, "value")
	constant.ParameterExpressionSelector = "string_value"
	opts := staticParameterListOptions(t,
		map[string]interface{}{"name": "first"},
		referenceItem("name", ""),
		constant,
	)

	_, err := resolveParameters(opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "selector is invalid on a constant item")
}

func TestResolveParameters_ValidatesLiterals(t *testing.T) {
	parentTask := &apiv2.PipelineTask{
		TaskId: "parent-task",
		Inputs: &apiv2.PipelineTask_InputOutputs{
			Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
				{
					ParameterKey: "mode",
					Value:        structpb.NewStringValue("invalid"),
					Producer:     &apiv2.IOProducer{TaskName: "upstream"},
				},
			},
		},
	}

	opts := common.Options{
		ParentTask: parentTask,
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"mode": common.InputParamComponent("mode"),
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"mode": {
						ParameterType: pipelinespec.ParameterType_STRING,
						Literals: []*structpb.Value{
							structpb.NewStringValue("train"),
							structpb.NewStringValue("eval"),
						},
					},
				},
			},
		},
	}

	_, err := resolveParameters(opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "validating parameter")
}

func TestResolveParameters_RejectsMissingRequiredInput(t *testing.T) {
	opts := common.Options{
		ParentTask: &apiv2.PipelineTask{
			TaskId: "parent-task",
			Inputs: &apiv2.PipelineTask_InputOutputs{},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"required": {ParameterType: pipelinespec.ParameterType_STRING},
				},
			},
		},
	}

	_, err := resolveParameters(opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-optional parameter")
}

func TestResolveParameters_DoesNotTreatOrdinaryLoopNamedInputAsIterator(t *testing.T) {
	opts := common.Options{
		ParentTask: &apiv2.PipelineTask{
			TaskId: "parent-task",
			Inputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
					{
						ParameterKey: "loop-item-user",
						Value:        structpb.NewStringValue("value"),
						Producer:     &apiv2.IOProducer{TaskName: "upstream"},
					},
				},
			},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"loop-item-user": common.InputParamComponent("loop-item-user"),
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"loop-item-user": {ParameterType: pipelinespec.ParameterType_STRING},
				},
			},
		},
		IterationIndex: 1,
	}

	parameters, err := resolveParameters(opts)
	require.NoError(t, err)
	require.Len(t, parameters, 1)
	assert.Equal(t, "value", parameters[0].ParameterIO.GetValue().GetStringValue())
}

func TestResolveParameters_NestedLoopInputsUseCurrentIteratorOnly(t *testing.T) {
	opts := common.Options{
		ParentTask: &apiv2.PipelineTask{
			TaskId: "parent-task",
			Inputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
					{
						ParameterKey: "pipelinechannel--loop-item-param-3",
						Value:        structpb.NewStringValue("outer-0"),
						Producer: &apiv2.IOProducer{
							TaskName:  "outer-loop",
							Iteration: util.Int64Pointer(0),
						},
					},
					{
						ParameterKey: "pipelinechannel--loop-item-param-5",
						Value:        structpb.NewStringValue("inner-0"),
						Producer: &apiv2.IOProducer{
							TaskName:  "inner-loop",
							Iteration: util.Int64Pointer(0),
						},
					},
					{
						ParameterKey: "pipelinechannel--loop-item-param-5",
						Value:        structpb.NewStringValue("inner-1"),
						Producer: &apiv2.IOProducer{
							TaskName:  "inner-loop",
							Iteration: util.Int64Pointer(1),
						},
					},
				},
			},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"outer": common.InputParamComponent("pipelinechannel--loop-item-param-3"),
					"inner": common.InputParamComponent("pipelinechannel--loop-item-param-5"),
				},
			},
			Iterator: &pipelinespec.PipelineTaskSpec_ParameterIterator{
				ParameterIterator: &pipelinespec.ParameterIteratorSpec{
					ItemInput: "pipelinechannel--loop-item-param-5",
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"outer": {ParameterType: pipelinespec.ParameterType_STRING},
					"inner": {ParameterType: pipelinespec.ParameterType_STRING},
				},
			},
		},
		IterationIndex: 1,
	}

	parameters, err := resolveParameters(opts)
	require.NoError(t, err)
	require.Len(t, parameters, 2)
	valuesByKey := map[string]string{}
	for _, parameter := range parameters {
		valuesByKey[parameter.Key] = parameter.ParameterIO.GetValue().GetStringValue()
	}
	assert.Equal(t, "outer-0", valuesByKey["outer"])
	assert.Equal(t, "inner-1", valuesByKey["inner"])
}

func TestResolveTaskOutputParameter_EmptyLoopProducesEmptyCollection(t *testing.T) {
	parentTaskID := "dag-parent"
	parentTask := &apiv2.PipelineTask{TaskId: parentTaskID, Name: "dag"}
	producerTask := &apiv2.PipelineTask{
		TaskId:       "loop-task",
		Name:         "loop",
		ParentTaskId: util.StringPointer(parentTaskID),
		Type:         apiv2.PipelineTask_LOOP,
		TypeAttributes: &apiv2.PipelineTask_TypeAttributes{
			IterationCount: util.Int64Pointer(0),
		},
	}
	opts := common.Options{
		ParentTask:     parentTask,
		Run:            &apiv2.Run{Tasks: []*apiv2.PipelineTask{producerTask}},
		IterationIndex: -1,
	}

	resolved, err := resolveTaskOutputParameter(opts, common.InputParamTaskOutput("loop", "result"), newRunIndex(opts.Run))
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, resolved.GetType())
	assert.Empty(t, resolved.GetValue().GetListValue().GetValues())
}

func TestFindParameterByProducerKeyInList_OrdersIteratorOutputs(t *testing.T) {
	parameters := []*apiv2.PipelineTask_InputOutputs_IOParameter{
		iteratorParameter("result", 2, "two"),
		iteratorParameter("result", 0, "zero"),
		iteratorParameter("result", 1, "one"),
	}

	resolved, err := findParameterByProducerKeyInList("result", "producer", parameters, true)

	require.NoError(t, err)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, resolved.GetType())
	require.Len(t, resolved.GetValue().GetListValue().GetValues(), 3)
	assert.Equal(t, "zero", resolved.GetValue().GetListValue().GetValues()[0].GetStringValue())
	assert.Equal(t, "one", resolved.GetValue().GetListValue().GetValues()[1].GetStringValue())
	assert.Equal(t, "two", resolved.GetValue().GetListValue().GetValues()[2].GetStringValue())
}

func TestFindParameterByProducerKeyInList_WrapsSingletonIteratorOutput(t *testing.T) {
	resolved, err := findParameterByProducerKeyInList(
		"result",
		"producer",
		[]*apiv2.PipelineTask_InputOutputs_IOParameter{
			iteratorParameter("result", 0, "only"),
		},
		true,
	)

	require.NoError(t, err)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, resolved.GetType())
	require.Len(t, resolved.GetValue().GetListValue().GetValues(), 1)
	assert.Equal(t, "only", resolved.GetValue().GetListValue().GetValues()[0].GetStringValue())
}

func TestFindParameterByProducerKeyInList_RejectsInvalidIteratorMetadata(t *testing.T) {
	tests := []struct {
		name       string
		parameters []*apiv2.PipelineTask_InputOutputs_IOParameter
		errorText  string
	}{
		{
			name: "duplicate iteration",
			parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
				iteratorParameter("result", 1, "first"),
				iteratorParameter("result", 1, "second"),
			},
			errorText: "duplicate iteration index 1",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := findParameterByProducerKeyInList("result", "producer", test.parameters, true)
			require.Error(t, err)
			assert.Contains(t, err.Error(), test.errorText)
		})
	}
}

func TestFindParameterByProducerKeyInList_PreservesOrderWithoutIterationMetadata(t *testing.T) {
	parameters := []*apiv2.PipelineTask_InputOutputs_IOParameter{
		{
			ParameterKey: "result",
			Type:         apiv2.IOType_ITERATOR_OUTPUT,
			Value:        structpb.NewStringValue("first"),
			Producer:     &apiv2.IOProducer{TaskName: "producer"},
		},
		{
			ParameterKey: "result",
			Type:         apiv2.IOType_ITERATOR_OUTPUT,
			Value:        structpb.NewStringValue("second"),
			Producer:     &apiv2.IOProducer{TaskName: "producer"},
		},
	}

	resolved, err := findParameterByProducerKeyInList("result", "producer", parameters, true)

	require.NoError(t, err)
	require.Len(t, resolved.GetValue().GetListValue().GetValues(), 2)
	assert.Equal(t, "first", resolved.GetValue().GetListValue().GetValues()[0].GetStringValue())
	assert.Equal(t, "second", resolved.GetValue().GetListValue().GetValues()[1].GetStringValue())
}

func iteratorParameter(
	key string,
	iteration int64,
	value string,
) *apiv2.PipelineTask_InputOutputs_IOParameter {
	return &apiv2.PipelineTask_InputOutputs_IOParameter{
		ParameterKey: key,
		Type:         apiv2.IOType_ITERATOR_OUTPUT,
		Value:        structpb.NewStringValue(value),
		Producer: &apiv2.IOProducer{
			TaskName:  "producer",
			Iteration: util.Int64Pointer(iteration),
		},
	}
}

// A task inside a ParallelFor body, including one compiled into an exit
// lifecycle hook, resolves the loop item from the loop task's inputs. Those
// inputs hold one entry per iteration under the same parameter key, so the
// iteration index is what disambiguates them. Resolving without it would return
// the first iteration's value for every iteration.
func TestResolveParameterComponentInputParameter_SelectsMatchingIteration(t *testing.T) {
	const itemKey = "pipelinechannel--loop-item-param-1"
	loopTask := &apiv2.PipelineTask{
		TaskId: "loop-dag-1",
		Name:   "for-loop-1",
		Type:   apiv2.PipelineTask_LOOP,
		Inputs: &apiv2.PipelineTask_InputOutputs{
			Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
				{
					ParameterKey: itemKey,
					Type:         apiv2.IOType_ITERATOR_INPUT,
					Value:        structpb.NewStringValue("A"),
					Producer: &apiv2.IOProducer{
						TaskName:  "for-loop-1",
						Iteration: util.Int64Pointer(0),
					},
				},
				{
					ParameterKey: itemKey,
					Type:         apiv2.IOType_ITERATOR_INPUT,
					Value:        structpb.NewStringValue("B"),
					Producer: &apiv2.IOProducer{
						TaskName:  "for-loop-1",
						Iteration: util.Int64Pointer(1),
					},
				},
			},
		},
	}

	for _, test := range []struct {
		iterationIndex int
		want           string
	}{
		{iterationIndex: 0, want: "A"},
		{iterationIndex: 1, want: "B"},
	} {
		opts := common.Options{
			ParentTask:     loopTask,
			Run:            &apiv2.Run{RunId: "run-1"},
			IterationIndex: test.iterationIndex,
		}
		resolved, err := resolveParameterComponentInputParameter(
			opts,
			common.InputParamComponent(itemKey),
			loopTask.GetInputs().GetParameters(),
		)
		require.NoError(t, err)
		require.NotNil(t, resolved)
		assert.Equal(t, test.want, resolved.GetValue().GetStringValue(),
			"iteration %d resolved the wrong loop item", test.iterationIndex)
		require.NotNil(t, resolved.GetProducer().Iteration)
		assert.Equal(t, int64(test.iterationIndex), *resolved.GetProducer().Iteration)
	}
}

// Loop children are keyed by task name, parent DAG task id and iteration
// index, so a consumer in the same loop body must carry the iteration index to
// find its sibling producer.
func TestResolveTaskOutputParameter_RequiresIterationIndexForLoopSibling(t *testing.T) {
	parentTaskID := "loop-dag-1"
	loopTask := &apiv2.PipelineTask{
		TaskId: parentTaskID,
		Name:   "for-loop-1",
		Type:   apiv2.PipelineTask_LOOP,
	}
	var producers []*apiv2.PipelineTask
	for index, value := range []string{"A-out", "B-out"} {
		producers = append(producers, &apiv2.PipelineTask{
			TaskId:       fmt.Sprintf("produce-%d", index),
			Name:         "produce",
			ParentTaskId: util.StringPointer(parentTaskID),
			Type:         apiv2.PipelineTask_RUNTIME,
			TypeAttributes: &apiv2.PipelineTask_TypeAttributes{
				IterationIndex: util.Int64Pointer(int64(index)),
			},
			Outputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
					ParameterKey: "Output",
					Value:        structpb.NewStringValue(value),
					Producer:     &apiv2.IOProducer{TaskName: "produce"},
				}},
			},
		})
	}
	paramSpec := common.InputParamTaskOutput("produce", "Output")

	for _, test := range []struct {
		iterationIndex int
		want           string
	}{
		{iterationIndex: 0, want: "A-out"},
		{iterationIndex: 1, want: "B-out"},
	} {
		opts := common.Options{
			ParentTask:     loopTask,
			Run:            &apiv2.Run{RunId: "run-1", Tasks: producers},
			IterationIndex: test.iterationIndex,
		}
		resolved, err := resolveTaskOutputParameter(opts, paramSpec, newRunIndex(opts.Run))
		require.NoError(t, err)
		require.NotNil(t, resolved)
		assert.Equal(t, test.want, resolved.GetValue().GetStringValue())
	}

	// Without an iteration index the lookup key loses its iteration suffix and
	// no sibling producer matches, even though both producers succeeded.
	opts := common.Options{
		ParentTask:     loopTask,
		Run:            &apiv2.Run{RunId: "run-1", Tasks: producers},
		IterationIndex: -1,
	}
	_, err := resolveTaskOutputParameter(opts, paramSpec, newRunIndex(opts.Run))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "produce_"+parentTaskID+" not found")
}

// ignoringUpstreamFailures makes task run once its upstream tasks complete.
func ignoringUpstreamFailures(task *pipelinespec.PipelineTaskSpec) *pipelinespec.PipelineTaskSpec {
	task.TriggerPolicy = &pipelinespec.PipelineTaskSpec_TriggerPolicy{
		Strategy: pipelinespec.PipelineTaskSpec_TriggerPolicy_ALL_UPSTREAM_TASKS_COMPLETED,
	}
	return task
}

// upstreamProducer returns a task named name under "root-id" in the given
// state, with outputs when they are set.
func upstreamProducer(name string, state apiv2.PipelineTask_TaskState, outputs *apiv2.PipelineTask_InputOutputs) *apiv2.PipelineTask {
	if outputs == nil {
		outputs = &apiv2.PipelineTask_InputOutputs{}
	}
	return &apiv2.PipelineTask{
		TaskId:       name + "-id",
		Name:         name,
		ParentTaskId: util.StringPointer("root-id"),
		Type:         apiv2.PipelineTask_RUNTIME,
		State:        state,
		Outputs:      outputs,
	}
}

// upstreamRun returns a root task and a run holding producers under it.
func upstreamRun(producers ...*apiv2.PipelineTask) (*apiv2.PipelineTask, *apiv2.Run) {
	root := &apiv2.PipelineTask{TaskId: "root-id", Name: "root", Type: apiv2.PipelineTask_ROOT}
	return root, &apiv2.Run{RunId: "run", Tasks: append([]*apiv2.PipelineTask{root}, producers...)}
}

// failedDAGWithRunningChild returns a DAG task that is FAILED because one child
// failed, while another child still runs and may propagate outputs later.
func failedDAGWithRunningChild(name string) []*apiv2.PipelineTask {
	dag := upstreamProducer(name, apiv2.PipelineTask_FAILED, nil)
	dag.Type = apiv2.PipelineTask_DAG
	child := func(childName string, state apiv2.PipelineTask_TaskState) *apiv2.PipelineTask {
		return &apiv2.PipelineTask{
			TaskId: childName + "-id", Name: childName, ParentTaskId: util.StringPointer(dag.GetTaskId()),
			Type: apiv2.PipelineTask_RUNTIME, State: state,
		}
	}
	return []*apiv2.PipelineTask{dag, child("failing", apiv2.PipelineTask_FAILED), child("slow", apiv2.PipelineTask_RUNNING)}
}

// runningDAGWithFailedChild returns a DAG task still recorded as RUNNING after
// its only child failed outside the launcher, as when its pod is OOM-killed.
func runningDAGWithFailedChild(name string) []*apiv2.PipelineTask {
	dag := upstreamProducer(name, apiv2.PipelineTask_RUNNING, nil)
	dag.Type = apiv2.PipelineTask_DAG
	return []*apiv2.PipelineTask{dag, {
		TaskId: name + "-train-id", Name: "train", ParentTaskId: util.StringPointer(dag.GetTaskId()),
		Type: apiv2.PipelineTask_RUNTIME, State: apiv2.PipelineTask_FAILED,
	}}
}

// failedLoopWithRunningIteration returns a loop task that is FAILED because one
// iteration failed, while another iteration still runs.
func failedLoopWithRunningIteration(name string) []*apiv2.PipelineTask {
	loop := upstreamProducer(name, apiv2.PipelineTask_FAILED, nil)
	loop.Type = apiv2.PipelineTask_LOOP
	loop.TypeAttributes = &apiv2.PipelineTask_TypeAttributes{IterationCount: util.Int64Pointer(2)}
	tasks := []*apiv2.PipelineTask{loop}
	for iteration, state := range []apiv2.PipelineTask_TaskState{apiv2.PipelineTask_FAILED, apiv2.PipelineTask_RUNNING} {
		tasks = append(tasks, &apiv2.PipelineTask{
			TaskId: fmt.Sprintf("score-%d-id", iteration), Name: "score", ParentTaskId: util.StringPointer(loop.GetTaskId()),
			Type: apiv2.PipelineTask_RUNTIME, State: state,
			TypeAttributes: &apiv2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(int64(iteration))},
		})
	}
	return tasks
}

func TestResolveParameters_UpstreamFailureUsesDestinationDefaults(t *testing.T) {
	scalar := common.InputParamTaskOutput("produce", "Output")
	listOf := func(items ...*pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec) *pipelinespec.TaskInputsSpec_InputParameterSpec {
		return &pipelinespec.TaskInputsSpec_InputParameterSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterList{
				ParameterList: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListSpec{Items: items},
			},
		}
	}
	outputItem := func(producer string) *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec {
		return &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_TaskOutputParameter{
				TaskOutputParameter: common.InputParamTaskOutput(producer, "Output").GetTaskOutputParameter(),
			},
		}
	}
	list := listOf(outputItem("produce"), &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_Constant{Constant: structpb.NewNumberValue(1)},
	})
	stringInput := func(defaultValue *structpb.Value, optional bool) *pipelinespec.ComponentInputsSpec_ParameterSpec {
		return &pipelinespec.ComponentInputsSpec_ParameterSpec{
			ParameterType: pipelinespec.ParameterType_STRING, DefaultValue: defaultValue, IsOptional: optional,
		}
	}
	listInput := func(defaultValue *structpb.Value, optional bool) *pipelinespec.ComponentInputsSpec_ParameterSpec {
		return &pipelinespec.ComponentInputsSpec_ParameterSpec{
			ParameterType: pipelinespec.ParameterType_LIST, DefaultValue: defaultValue, IsOptional: optional,
		}
	}
	fallback := structpb.NewStringValue("fallback")
	emptyList := structpb.NewListValue(&structpb.ListValue{})
	declaredList := structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("x")}})
	produced := func(name string) *apiv2.PipelineTask_InputOutputs {
		return &apiv2.PipelineTask_InputOutputs{Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
			ParameterKey: "Output",
			Type:         apiv2.IOType_OUTPUT,
			Value:        structpb.NewStringValue("produced"),
			Producer:     &apiv2.IOProducer{TaskName: name},
		}}}
	}
	producer := func(state apiv2.PipelineTask_TaskState) []*apiv2.PipelineTask {
		return []*apiv2.PipelineTask{upstreamProducer("produce", state, nil)}
	}
	const notFound = "parameter with producer key Output not found"

	tests := []struct {
		name                  string
		input                 *pipelinespec.TaskInputsSpec_InputParameterSpec
		destination           *pipelinespec.ComponentInputsSpec_ParameterSpec
		producers             []*apiv2.PipelineTask
		allUpstreamsCompleted bool
		want                  *structpb.Value
		wantDefault           bool
		wantOmitted           bool
		wantErr               string
	}{
		{name: "scalar default for failed producer", input: scalar, destination: stringInput(fallback, true), producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, want: fallback, wantDefault: true},
		{name: "scalar default for skipped producer", input: scalar, destination: stringInput(fallback, true), producers: producer(apiv2.PipelineTask_SKIPPED), allUpstreamsCompleted: true, want: fallback, wantDefault: true},
		{name: "optional scalar without default", input: scalar, destination: stringInput(nil, true), producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, wantOmitted: true},
		{name: "required scalar", input: scalar, destination: stringInput(nil, false), producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, wantErr: `upstream task "produce" did not produce output "Output"`},
		{name: "failed producer with output", input: scalar, destination: stringInput(fallback, true), producers: []*apiv2.PipelineTask{upstreamProducer("produce", apiv2.PipelineTask_FAILED, produced("produce"))}, allUpstreamsCompleted: true, want: structpb.NewStringValue("produced")},
		{name: "scalar default for absent producer", input: scalar, destination: stringInput(fallback, true), allUpstreamsCompleted: true, want: fallback, wantDefault: true},
		{name: "scalar default for running producer", input: scalar, destination: stringInput(fallback, true), producers: producer(apiv2.PipelineTask_RUNNING), allUpstreamsCompleted: true, want: fallback, wantDefault: true},
		{name: "scalar default for producer in unspecified state", input: scalar, destination: stringInput(fallback, true), producers: producer(apiv2.PipelineTask_RUNTIME_STATE_UNSPECIFIED), allUpstreamsCompleted: true, want: fallback, wantDefault: true},
		{name: "scalar default for running DAG with a failed child", input: scalar, destination: stringInput(fallback, true), producers: runningDAGWithFailedChild("produce"), allUpstreamsCompleted: true, want: fallback, wantDefault: true},
		{name: "required scalar from running producer", input: scalar, destination: stringInput(nil, false), producers: producer(apiv2.PipelineTask_RUNNING), allUpstreamsCompleted: true, wantErr: `upstream task "produce" did not produce output "Output"`},
		{name: "succeeded producer without output", input: scalar, destination: stringInput(fallback, true), producers: producer(apiv2.PipelineTask_SUCCEEDED), allUpstreamsCompleted: true, wantErr: notFound},
		{name: "cached producer without output", input: scalar, destination: stringInput(fallback, true), producers: producer(apiv2.PipelineTask_CACHED), allUpstreamsCompleted: true, wantErr: notFound},
		{name: "scalar for a task that requires upstream success", input: scalar, destination: stringInput(fallback, true), producers: producer(apiv2.PipelineTask_FAILED), wantErr: notFound},
		{name: "list empty default", input: list, destination: listInput(emptyList, true), producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, want: emptyList, wantDefault: true},
		{name: "list default", input: list, destination: listInput(declaredList, true), producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, want: declaredList, wantDefault: true},
		{name: "optional list without default", input: list, destination: listInput(nil, true), producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, wantOmitted: true},
		{name: "required list", input: list, destination: listInput(nil, false), producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, wantErr: `upstream task "produce" did not produce output "Output"`},
		{name: "list default for running producer", input: list, destination: listInput(emptyList, true), producers: producer(apiv2.PipelineTask_RUNNING), allUpstreamsCompleted: true, want: emptyList, wantDefault: true},
		{name: "list default for absent producer", input: list, destination: listInput(emptyList, true), allUpstreamsCompleted: true, want: emptyList, wantDefault: true},
		{name: "list for a task that requires upstream success", input: list, destination: listInput(emptyList, true), producers: producer(apiv2.PipelineTask_FAILED), wantErr: notFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, run := upstreamRun(test.producers...)
			task := &pipelinespec.PipelineTaskSpec{
				Inputs: &pipelinespec.TaskInputsSpec{
					Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": test.input},
				},
			}
			if test.allUpstreamsCompleted {
				ignoringUpstreamFailures(task)
			}
			parameters, err := resolveParameters(common.Options{
				Run:            run,
				ParentTask:     root,
				IterationIndex: -1,
				Task:           task,
				Component: &pipelinespec.ComponentSpec{
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": test.destination},
					},
				},
			})
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			if test.wantOmitted {
				assert.Empty(t, parameters)
				return
			}
			require.Len(t, parameters, 1)
			assert.Equal(t, test.want.AsInterface(), parameters[0].ParameterIO.GetValue().AsInterface())
			if test.wantDefault {
				assert.Equal(t, apiv2.IOType_COMPONENT_DEFAULT_INPUT, parameters[0].ParameterIO.GetType())
			}
		})
	}
}

func TestResolveParameters_UpstreamFailureDefaultsNeedOneUpstreamTask(t *testing.T) {
	output := common.InputParamTaskOutput
	listOf := func(producers ...string) *pipelinespec.TaskInputsSpec_InputParameterSpec {
		items := make([]*pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec, 0, len(producers))
		for _, producer := range producers {
			items = append(items, &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec{
				Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_TaskOutputParameter{
					TaskOutputParameter: output(producer, "Output").GetTaskOutputParameter(),
				},
			})
		}
		return &pipelinespec.TaskInputsSpec_InputParameterSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterList{
				ParameterList: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListSpec{Items: items},
			},
		}
	}
	fallback := structpb.NewStringValue("fallback")
	optionalString := &pipelinespec.ComponentInputsSpec_ParameterSpec{
		ParameterType: pipelinespec.ParameterType_STRING, DefaultValue: fallback, IsOptional: true,
	}
	optionalList := &pipelinespec.ComponentInputsSpec_ParameterSpec{
		ParameterType: pipelinespec.ParameterType_LIST, DefaultValue: structpb.NewListValue(&structpb.ListValue{}), IsOptional: true,
	}
	succeeded := func(name string) *apiv2.PipelineTask {
		return upstreamProducer(name, apiv2.PipelineTask_SUCCEEDED, &apiv2.PipelineTask_InputOutputs{
			Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
				ParameterKey: "Output", Type: apiv2.IOType_OUTPUT, Value: structpb.NewStringValue("produced"),
				Producer: &apiv2.IOProducer{TaskName: name},
			}},
		})
	}
	failed := upstreamProducer("produce", apiv2.PipelineTask_FAILED, nil)

	tests := []struct {
		name           string
		inputs         map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec
		destinations   map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec
		dependentTasks []string
		producers      []*apiv2.PipelineTask
		// wantErr is empty when x takes its default.
		wantErr string
	}{
		{
			name:           "producer is also the only dependent task",
			inputs:         map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": output("produce", "Output")},
			destinations:   map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": optionalString},
			dependentTasks: []string{"produce"},
			producers:      []*apiv2.PipelineTask{failed},
		},
		{
			name:         "second input from another upstream task",
			inputs:       map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": output("produce", "Output"), "y": output("other", "Output")},
			destinations: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": optionalString, "y": optionalString},
			producers:    []*apiv2.PipelineTask{failed, succeeded("other")},
			wantErr:      "parameter with producer key Output not found",
		},
		{
			name:           "second dependent task",
			inputs:         map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": output("produce", "Output")},
			destinations:   map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": optionalString},
			dependentTasks: []string{"produce", "other"},
			producers:      []*apiv2.PipelineTask{failed, succeeded("other")},
			wantErr:        "parameter with producer key Output not found",
		},
		{
			name:         "list item from another upstream task",
			inputs:       map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": listOf("other", "produce")},
			destinations: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": optionalList},
			producers:    []*apiv2.PipelineTask{succeeded("other"), failed},
			wantErr:      "parameter with producer key Output not found",
		},
		{
			name:         "running list item producer and another upstream task",
			inputs:       map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": listOf("other", "produce")},
			destinations: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": optionalList},
			producers:    []*apiv2.PipelineTask{succeeded("other"), upstreamProducer("produce", apiv2.PipelineTask_RUNNING, nil)},
			wantErr:      "parameter with producer key Output not found",
		},
		{
			name:         "failed DAG with a running child",
			inputs:       map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": output("other", "Output"), "y": output("sub", "Output")},
			destinations: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": optionalString, "y": optionalString},
			producers:    append(failedDAGWithRunningChild("sub"), succeeded("other")),
			wantErr:      "parameter with producer key Output not found",
		},
		{
			name: "failed loop with a running iteration",
			inputs: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
				"x": output("other", "Output"), "y": output("loop", "pipelinechannel--score-Output"),
			},
			destinations: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": optionalString, "y": optionalList},
			producers:    append(failedLoopWithRunningIteration("loop"), succeeded("other")),
			wantErr:      "parameter with producer key pipelinechannel--score-Output not found",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, run := upstreamRun(test.producers...)
			parameters, err := resolveParameters(common.Options{
				Run:            run,
				ParentTask:     root,
				IterationIndex: -1,
				Task: ignoringUpstreamFailures(&pipelinespec.PipelineTaskSpec{
					DependentTasks: test.dependentTasks,
					Inputs:         &pipelinespec.TaskInputsSpec{Parameters: test.inputs},
				}),
				Component: &pipelinespec.ComponentSpec{
					InputDefinitions: &pipelinespec.ComponentInputsSpec{Parameters: test.destinations},
				},
			})
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, parameters, 1)
			assert.Equal(t, apiv2.IOType_COMPONENT_DEFAULT_INPUT, parameters[0].ParameterIO.GetType())
			assert.Equal(t, fallback.AsInterface(), parameters[0].ParameterIO.GetValue().AsInterface())
		})
	}
}
