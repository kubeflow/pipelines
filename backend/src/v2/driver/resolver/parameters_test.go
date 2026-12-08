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
	"github.com/kubeflow/pipelines/backend/src/v2/component"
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

// The SDK compiles f-strings and str.format() arguments that reference pipeline channels into a
// constant with embedded placeholders plus a pipelinechannel--* task input for each channel.
func TestResolveInputParameter_ConstantWithEmbeddedPipelineChannels(t *testing.T) {
	listValue, err := structpb.NewValue([]interface{}{"a", "b"})
	require.NoError(t, err)
	structValue, err := structpb.NewValue(map[string]interface{}{"a": "heads"})
	require.NoError(t, err)
	selected := common.InputParamComponent("item")
	selected.ParameterExpressionSelector = `parseJson(string_value)["a"]`
	badSelector := common.InputParamComponent("item")
	badSelector.ParameterExpressionSelector = `parseJson(string_value)["missing"]`
	parentTask := &apiv2.PipelineTask{TaskId: "parent-task", Name: "parent"}
	parentInputs := []*apiv2.PipelineTask_InputOutputs_IOParameter{
		{ParameterKey: "name", Value: structpb.NewStringValue("world")},
		{ParameterKey: "other", Value: structpb.NewStringValue("KFP")},
		{ParameterKey: "num", Value: structpb.NewNumberValue(3)},
		{ParameterKey: "list", Value: listValue},
		{ParameterKey: "item", Value: structValue},
		{ParameterKey: "null", Value: structpb.NewNullValue()},
	}
	opts := common.Options{
		ParentTask: parentTask,
		Run:        &apiv2.Run{RunId: "run-1"},
		Task: &pipelinespec.PipelineTaskSpec{Inputs: &pipelinespec.TaskInputsSpec{
			Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
				"pipelinechannel--name":  common.InputParamComponent("name"),
				"pipelinechannel--other": common.InputParamComponent("other"),
				"pipelinechannel--num":   common.InputParamComponent("num"),
				"pipelinechannel--list":  common.InputParamComponent("list"),
				"pipelinechannel--item":  common.InputParamComponent("item"),
				"pipelinechannel--null":  common.InputParamComponent("null"),
				"pipelinechannel--sub":   selected,
				"pipelinechannel--bad":   badSelector,
			},
		}},
	}
	channel := func(name string) string { return "{{$.inputs.parameters['pipelinechannel--" + name + "']}}" }

	tests := []struct {
		name     string
		constant string
		want     *structpb.Value
	}{
		{"prefix text", "Hello " + channel("name"), structpb.NewStringValue("Hello world")},
		{"suffix text", channel("name") + ", again.", structpb.NewStringValue("world, again.")},
		{"two channels", channel("name") + "-" + channel("other"), structpb.NewStringValue("world-KFP")},
		{"number inside text", "n=" + channel("num"), structpb.NewStringValue("n=3")},
		{"list inside text", "items=" + channel("list"), structpb.NewStringValue(`items=["a","b"]`)},
		{"struct inside text", "item=" + channel("item"), structpb.NewStringValue(`item={"a":"heads"}`)},
		{"selector inside text", "got " + channel("sub"), structpb.NewStringValue("got heads")},
		{"single channel with selector", channel("sub"), structpb.NewStringValue("heads")},
		{"non-channel placeholder kept", "{{$.inputs.parameters['x']}} " + channel("name"), structpb.NewStringValue("{{$.inputs.parameters['x']}} world")},
		{"single channel", channel("name"), structpb.NewStringValue("world")},
		{"single channel keeps type", channel("num"), structpb.NewNumberValue(3)},
		{"workspace path and channel", "{{$.workspace_path}}/" + channel("name"), structpb.NewStringValue(component.WorkspaceMountPath + "/world")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolved, _, err := ResolveInputParameter(opts, common.InputParamConstant(test.constant), parentInputs)
			require.NoError(t, err)
			assert.Equal(t, test.want.AsInterface(), resolved.GetValue().AsInterface())
		})
	}

	assert.Equal(t, map[string]interface{}{"a": "heads"}, parentInputs[4].GetValue().AsInterface(), "a selector must not modify the stored input")

	_, _, err = ResolveInputParameter(opts, common.InputParamConstant("Hello "+channel("missing")), parentInputs)
	require.ErrorContains(t, err, "pipelinechannel--missing")
	_, _, err = ResolveInputParameter(opts, common.InputParamConstant("Hello "+channel("null")), parentInputs)
	require.ErrorContains(t, err, "pipelinechannel--null")
	require.ErrorIs(t, err, ErrResolvedParameterNull)
	_, _, err = ResolveInputParameter(opts, common.InputParamConstant("Hello "+channel("bad")), parentInputs)
	require.ErrorContains(t, err, "pipelinechannel--bad")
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

func TestResolveParameters_IterationOptionalNullUsesDefault(t *testing.T) {
	opts := iterationInputResolveOptions(structpb.NewNullValue(), true, structpb.NewStringValue("default-val"))

	parameters, err := resolveParameters(opts)
	require.NoError(t, err)
	require.Len(t, parameters, 1)
	assert.Equal(t, "default-val", parameters[0].ParameterIO.GetValue().GetStringValue())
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
	return failedDAG(name, apiv2.PipelineTask_RUNNING)
}

// failedDAG returns a DAG task with the body of "sub" in upstreamScopePath
// that is FAILED because its child "failing" failed. Its child "slow" is in
// state slow, or has not started when slow is omitted.
func failedDAG(name string, slow ...apiv2.PipelineTask_TaskState) []*apiv2.PipelineTask {
	dag := upstreamProducer(name, apiv2.PipelineTask_FAILED, nil)
	dag.Type = apiv2.PipelineTask_DAG
	dag.ScopePath = "root." + name
	child := func(childName string, state apiv2.PipelineTask_TaskState) *apiv2.PipelineTask {
		return &apiv2.PipelineTask{
			TaskId: childName + "-id", Name: childName, ParentTaskId: util.StringPointer(dag.GetTaskId()),
			Type: apiv2.PipelineTask_RUNTIME, State: state,
		}
	}
	tasks := []*apiv2.PipelineTask{dag, child("failing", apiv2.PipelineTask_FAILED)}
	for _, state := range slow {
		tasks = append(tasks, child("slow", state))
	}
	return tasks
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
	return failedLoop(name, apiv2.PipelineTask_FAILED, apiv2.PipelineTask_RUNNING)
}

// failedLoop returns a FAILED loop task of two iterations with the body of
// "loop" in upstreamScopePath, whose task "score" ran in the given states, one
// per iteration that started.
func failedLoop(name string, iterations ...apiv2.PipelineTask_TaskState) []*apiv2.PipelineTask {
	loop := upstreamProducer(name, apiv2.PipelineTask_FAILED, nil)
	loop.Type = apiv2.PipelineTask_LOOP
	loop.ScopePath = "root." + name
	loop.TypeAttributes = &apiv2.PipelineTask_TypeAttributes{IterationCount: util.Int64Pointer(2)}
	tasks := []*apiv2.PipelineTask{loop}
	for iteration, state := range iterations {
		tasks = append(tasks, &apiv2.PipelineTask{
			TaskId: fmt.Sprintf("score-%d-id", iteration), Name: "score", ParentTaskId: util.StringPointer(loop.GetTaskId()),
			Type: apiv2.PipelineTask_RUNTIME, State: state,
			TypeAttributes: &apiv2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(int64(iteration))},
		})
	}
	return tasks
}

// withExecutorAttempts records that attempts executor pods ran task.
func withExecutorAttempts(task *apiv2.PipelineTask, attempts int) *apiv2.PipelineTask {
	for attempt := range attempts {
		task.Pods = append(task.Pods, &apiv2.PipelineTask_TaskPod{
			Name: fmt.Sprintf("%s-executor-%d", task.GetName(), attempt), Type: apiv2.PipelineTask_EXECUTOR,
		})
	}
	return task
}

// upstreamSiblings configures the tasks beside the consumer in
// upstreamScopePath.
type upstreamSiblings struct {
	// produceRetry is the retry policy of the container task "produce".
	produceRetry *pipelinespec.PipelineTaskSpec_RetryPolicy
	// subBody and loopBody replace the bodies of the DAG "sub" and the loop
	// "loop" when they are set.
	subBody, loopBody map[string]*pipelinespec.PipelineTaskSpec
	// components adds DAG components, by name, that body tasks can run.
	components map[string]map[string]*pipelinespec.PipelineTaskSpec
}

// groupTask returns a task running the DAG component that depends on the
// named tasks.
func groupTask(component string, dependencies ...string) *pipelinespec.PipelineTaskSpec {
	return &pipelinespec.PipelineTaskSpec{
		ComponentRef:   &pipelinespec.ComponentRef{Name: component},
		DependentTasks: dependencies,
	}
}

// leafTask returns a container task that depends on the named tasks.
func leafTask(dependencies ...string) *pipelinespec.PipelineTaskSpec {
	return &pipelinespec.PipelineTaskSpec{
		ComponentRef:   &pipelinespec.ComponentRef{Name: "comp-leaf"},
		DependentTasks: dependencies,
	}
}

// upstreamScopePath returns the scope path of the task consume, named
// "consume" and given a leaf component in a root DAG beside the container
// tasks "produce" and "other", the DAG "sub" running "failing" and "slow", and
// the loop "loop" running "score", as changed by siblings. The DAG
// "comp-cond" runs "inside" for condition groups in custom bodies.
func upstreamScopePath(t *testing.T, consume *pipelinespec.PipelineTaskSpec, siblings upstreamSiblings) util.ScopePath {
	t.Helper()
	dag := func(tasks map[string]*pipelinespec.PipelineTaskSpec) *pipelinespec.ComponentSpec {
		return &pipelinespec.ComponentSpec{Implementation: &pipelinespec.ComponentSpec_Dag{Dag: &pipelinespec.DagSpec{Tasks: tasks}}}
	}
	subBody := siblings.subBody
	if subBody == nil {
		subBody = map[string]*pipelinespec.PipelineTaskSpec{"failing": leafTask(), "slow": leafTask()}
	}
	loopBody := siblings.loopBody
	if loopBody == nil {
		loopBody = map[string]*pipelinespec.PipelineTaskSpec{"score": leafTask()}
	}
	produce := leafTask()
	produce.RetryPolicy = siblings.produceRetry
	consume.ComponentRef = &pipelinespec.ComponentRef{Name: "comp-leaf"}
	spec := &pipelinespec.PipelineSpec{
		Root: dag(map[string]*pipelinespec.PipelineTaskSpec{
			"consume": consume,
			"produce": produce,
			"other":   leafTask(),
			"sub":     {ComponentRef: &pipelinespec.ComponentRef{Name: "comp-sub"}},
			"loop":    {ComponentRef: &pipelinespec.ComponentRef{Name: "comp-loop"}},
		}),
		Components: map[string]*pipelinespec.ComponentSpec{
			"comp-leaf": {},
			"comp-sub":  dag(subBody),
			"comp-loop": dag(loopBody),
			"comp-cond": dag(map[string]*pipelinespec.PipelineTaskSpec{"inside": leafTask()}),
		},
	}
	for name, body := range siblings.components {
		spec.Components[name] = dag(body)
	}
	scopePath, err := util.NewScopePath(spec, nil).WithDotNotation("root.consume")
	require.NoError(t, err)
	return scopePath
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

func TestResolveParameters_UpstreamFailureDefaultsNeedFinalUpstreamTasks(t *testing.T) {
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
	listDefault := structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{structpb.NewNumberValue(42)}})
	optionalString := &pipelinespec.ComponentInputsSpec_ParameterSpec{
		ParameterType: pipelinespec.ParameterType_STRING, DefaultValue: fallback, IsOptional: true,
	}
	optionalList := &pipelinespec.ComponentInputsSpec_ParameterSpec{
		ParameterType: pipelinespec.ParameterType_LIST, DefaultValue: listDefault, IsOptional: true,
	}
	succeeded := func(name string) *apiv2.PipelineTask {
		return upstreamProducer(name, apiv2.PipelineTask_SUCCEEDED, &apiv2.PipelineTask_InputOutputs{
			Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
				ParameterKey: "Output", Type: apiv2.IOType_OUTPUT, Value: structpb.NewStringValue("produced"),
				Producer: &apiv2.IOProducer{TaskName: name},
			}},
		})
	}
	produce := func(state apiv2.PipelineTask_TaskState) *apiv2.PipelineTask {
		return upstreamProducer("produce", state, nil)
	}
	failed := produce(apiv2.PipelineTask_FAILED)
	// x is the input under test; y reads from a second upstream task.
	withOther := func(x *pipelinespec.TaskInputsSpec_InputParameterSpec) map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec {
		return map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": x, "y": output("other", "Output")}
	}
	retry := func(retries int32, policy pipelinespec.PipelineTaskSpec_RetryPolicy_Policy) *pipelinespec.PipelineTaskSpec_RetryPolicy {
		return &pipelinespec.PipelineTaskSpec_RetryPolicy{MaxRetryCount: retries, Policy: policy}
	}
	const notFound = "parameter with producer key Output not found"

	tests := []struct {
		name           string
		inputs         map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec
		listInput      bool
		dependentTasks []string
		producers      []*apiv2.PipelineTask
		retry          *pipelinespec.PipelineTaskSpec_RetryPolicy
		// wantErr is empty when x takes its default.
		wantErr string
	}{
		{name: "producer is also the only dependent task", inputs: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": output("produce", "Output")}, dependentTasks: []string{"produce"}, producers: []*apiv2.PipelineTask{failed}},
		{name: "second input from a succeeded upstream task", inputs: withOther(output("produce", "Output")), producers: []*apiv2.PipelineTask{failed, succeeded("other")}},
		{name: "second dependent task succeeded", inputs: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": output("produce", "Output")}, dependentTasks: []string{"produce", "other"}, producers: []*apiv2.PipelineTask{failed, succeeded("other")}},
		{name: "list item from a succeeded upstream task", inputs: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": listOf("other", "produce")}, listInput: true, producers: []*apiv2.PipelineTask{succeeded("other"), failed}},
		{name: "second upstream task skipped", inputs: withOther(output("produce", "Output")), producers: []*apiv2.PipelineTask{failed, upstreamProducer("other", apiv2.PipelineTask_SKIPPED, nil)}},
		{name: "second upstream task running", inputs: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": output("produce", "Output")}, dependentTasks: []string{"produce", "other"}, producers: []*apiv2.PipelineTask{failed, upstreamProducer("other", apiv2.PipelineTask_RUNNING, nil)}, wantErr: notFound},
		{name: "second upstream task not started", inputs: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": output("produce", "Output")}, dependentTasks: []string{"produce", "other"}, producers: []*apiv2.PipelineTask{failed}, wantErr: notFound},
		{name: "running list item producer", inputs: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": listOf("other", "produce")}, listInput: true, producers: []*apiv2.PipelineTask{succeeded("other"), produce(apiv2.PipelineTask_RUNNING)}, wantErr: notFound},
		{name: "failed producer with retries left", inputs: withOther(output("produce", "Output")), producers: []*apiv2.PipelineTask{withExecutorAttempts(produce(apiv2.PipelineTask_FAILED), 2), succeeded("other")}, retry: retry(2, pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_UNSPECIFIED), wantErr: notFound},
		{name: "failed producer running its last retry", inputs: withOther(output("produce", "Output")), producers: []*apiv2.PipelineTask{withExecutorAttempts(produce(apiv2.PipelineTask_FAILED), 3), succeeded("other")}, retry: retry(2, pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_UNSPECIFIED), wantErr: notFound},
		{name: "failed producer retrying transient errors", inputs: withOther(output("produce", "Output")), producers: []*apiv2.PipelineTask{produce(apiv2.PipelineTask_FAILED), succeeded("other")}, retry: retry(2, pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_TRANSIENT_ERROR), wantErr: notFound},
		{name: "failed producer retrying only errors", inputs: withOther(output("produce", "Output")), producers: []*apiv2.PipelineTask{produce(apiv2.PipelineTask_FAILED), succeeded("other")}, retry: retry(2, pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_ERROR)},
		{name: "failed producer with a retry policy of no retries", inputs: withOther(output("produce", "Output")), producers: []*apiv2.PipelineTask{produce(apiv2.PipelineTask_FAILED), succeeded("other")}, retry: retry(0, pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE)},
		{name: "failed DAG with a running child", inputs: withOther(output("sub", "Output")), producers: append(failedDAGWithRunningChild("sub"), succeeded("other")), wantErr: notFound},
		{name: "failed DAG with a child that has not started", inputs: withOther(output("sub", "Output")), producers: append(failedDAG("sub"), succeeded("other")), wantErr: notFound},
		{name: "failed DAG whose children finished", inputs: withOther(output("sub", "Output")), producers: append(failedDAG("sub", apiv2.PipelineTask_SUCCEEDED), succeeded("other"))},
		{name: "failed loop with a running iteration", inputs: withOther(output("loop", "pipelinechannel--score-Output")), listInput: true, producers: append(failedLoopWithRunningIteration("loop"), succeeded("other")), wantErr: "pipelinechannel--score-Output not found"},
		{name: "failed loop with an iteration that has not started", inputs: withOther(output("loop", "pipelinechannel--score-Output")), listInput: true, producers: append(failedLoop("loop", apiv2.PipelineTask_FAILED), succeeded("other")), wantErr: "pipelinechannel--score-Output not found"},
		{name: "failed loop whose iterations finished", inputs: withOther(output("loop", "pipelinechannel--score-Output")), listInput: true, producers: append(failedLoop("loop", apiv2.PipelineTask_FAILED, apiv2.PipelineTask_SUCCEEDED), succeeded("other"))},
		{name: "succeeded producer without output", inputs: withOther(output("produce", "Output")), producers: []*apiv2.PipelineTask{produce(apiv2.PipelineTask_SUCCEEDED), succeeded("other")}, wantErr: notFound},
		{name: "cached producer without output", inputs: withOther(output("produce", "Output")), producers: []*apiv2.PipelineTask{produce(apiv2.PipelineTask_CACHED), succeeded("other")}, wantErr: notFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, run := upstreamRun(test.producers...)
			root.ScopePath = "root"
			destinations := map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": optionalString, "y": optionalString}
			want := fallback
			if test.listInput {
				destinations["x"], want = optionalList, listDefault
			}
			task := ignoringUpstreamFailures(&pipelinespec.PipelineTaskSpec{
				DependentTasks: test.dependentTasks,
				Inputs:         &pipelinespec.TaskInputsSpec{Parameters: test.inputs},
			})
			parameters, err := resolveParameters(common.Options{
				Run:            run,
				ParentTask:     root,
				ScopePath:      upstreamScopePath(t, task, upstreamSiblings{produceRetry: test.retry}),
				IterationIndex: -1,
				Task:           task,
				Component: &pipelinespec.ComponentSpec{
					InputDefinitions: &pipelinespec.ComponentInputsSpec{Parameters: destinations},
				},
			})
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			x, err := findParameterByIOKey("x", parameters)
			require.NoError(t, err)
			assert.Equal(t, apiv2.IOType_COMPONENT_DEFAULT_INPUT, x.GetType())
			assert.Equal(t, want.AsInterface(), x.GetValue().AsInterface())
		})
	}
}

func TestResolveParameters_FailedGroupFinalityFollowsArgoDependencies(t *testing.T) {
	conditionGroup := &pipelinespec.PipelineTaskSpec{
		ComponentRef:  &pipelinespec.ComponentRef{Name: "comp-cond"},
		TriggerPolicy: &pipelinespec.PipelineTaskSpec_TriggerPolicy{Condition: "inputs.parameter_values['flag'] == true"},
	}
	cleanup := ignoringUpstreamFailures(leafTask("train"))
	retriedTrain := leafTask()
	retriedTrain.RetryPolicy = &pipelinespec.PipelineTaskSpec_RetryPolicy{MaxRetryCount: 2}
	// body runs the given tasks after the task "train", which failed.
	body := func(tasks map[string]*pipelinespec.PipelineTaskSpec) map[string]*pipelinespec.PipelineTaskSpec {
		if _, ok := tasks["train"]; !ok {
			tasks["train"] = leafTask()
		}
		return tasks
	}
	type child struct {
		name     string
		state    apiv2.PipelineTask_TaskState
		taskType apiv2.PipelineTask_TaskType
		// parent names another child as the parent instead of the group.
		parent    string
		iteration int64
	}
	failedTrain := child{name: "train", state: apiv2.PipelineTask_FAILED}
	// useAfterInner runs "use" after the nested pipeline "inner", which runs
	// "step" and then "clean" even when "step" fails.
	useAfterInner := map[string]*pipelinespec.PipelineTaskSpec{"inner": groupTask("comp-inner"), "use": leafTask("inner")}
	innerComponent := map[string]map[string]*pipelinespec.PipelineTaskSpec{
		"comp-inner": {"step": leafTask(), "clean": ignoringUpstreamFailures(leafTask("step"))},
	}
	// useAfterDeep runs "use" after the nested pipeline "deep", which runs "train".
	useAfterDeep := map[string]*pipelinespec.PipelineTaskSpec{"deep": groupTask("comp-deep"), "use": leafTask("deep")}
	deepComponent := map[string]map[string]*pipelinespec.PipelineTaskSpec{"comp-deep": {"train": leafTask()}}
	succeeded := func(name string) *apiv2.PipelineTask {
		return upstreamProducer(name, apiv2.PipelineTask_SUCCEEDED, &apiv2.PipelineTask_InputOutputs{
			Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
				ParameterKey: "Output", Type: apiv2.IOType_OUTPUT, Value: structpb.NewStringValue("produced"),
				Producer: &apiv2.IOProducer{TaskName: name},
			}},
		})
	}

	tests := []struct {
		name string
		// loop makes the group the loop "loop" of two iterations instead of
		// the DAG "sub".
		loop bool
		// driverFailed makes the group's driver fail before the group started
		// any child or counted its iterations.
		driverFailed bool
		body         map[string]*pipelinespec.PipelineTaskSpec
		components   map[string]map[string]*pipelinespec.PipelineTaskSpec
		children     []child
		// wantErr is false when x takes its default.
		wantErr bool
	}{
		{name: "dependent of the failed task", body: body(map[string]*pipelinespec.PipelineTaskSpec{"report": leafTask("train")}), children: []child{failedTrain}},
		{name: "group whose driver failed", body: body(map[string]*pipelinespec.PipelineTaskSpec{}), driverFailed: true},
		{name: "group of nested groups whose driver failed", body: useAfterDeep, components: deepComponent, driverFailed: true},
		{name: "loop whose driver failed", loop: true, body: body(map[string]*pipelinespec.PipelineTaskSpec{"report": leafTask("train")}), driverFailed: true},
		{name: "dependent of a nested group whose driver failed", body: useAfterDeep, components: deepComponent, children: []child{
			{name: "deep", state: apiv2.PipelineTask_FAILED, taskType: apiv2.PipelineTask_DAG},
		}},
		{name: "dependent of a group that failed only through a task ignoring upstream failures", body: useAfterInner, components: innerComponent, children: []child{
			{name: "inner", state: apiv2.PipelineTask_FAILED, taskType: apiv2.PipelineTask_DAG},
			{name: "step", state: apiv2.PipelineTask_SUCCEEDED, parent: "inner"}, {name: "clean", state: apiv2.PipelineTask_FAILED, parent: "inner"},
		}, wantErr: true},
		{name: "dependent of a group that failed a regular task", body: useAfterInner, components: innerComponent, children: []child{
			{name: "inner", state: apiv2.PipelineTask_FAILED, taskType: apiv2.PipelineTask_DAG},
			{name: "step", state: apiv2.PipelineTask_FAILED, parent: "inner"}, {name: "clean", state: apiv2.PipelineTask_SUCCEEDED, parent: "inner"},
		}},
		{name: "dependent of a task that never starts", body: body(map[string]*pipelinespec.PipelineTaskSpec{"report": leafTask("train"), "publish": leafTask("report")}), children: []child{failedTrain}},
		{name: "dependent of a condition group skipped by its condition", body: body(map[string]*pipelinespec.PipelineTaskSpec{"condition-1": conditionGroup, "after": leafTask("condition-1")}), children: []child{
			failedTrain, {name: "condition-1", state: apiv2.PipelineTask_SKIPPED, taskType: apiv2.PipelineTask_CONDITION_BRANCH},
		}},
		{name: "dependent of a condition group whose children were skipped", body: body(map[string]*pipelinespec.PipelineTaskSpec{"condition-1": conditionGroup, "after": leafTask("condition-1")}), children: []child{
			failedTrain, {name: "condition-1", state: apiv2.PipelineTask_SKIPPED, taskType: apiv2.PipelineTask_CONDITION_BRANCH},
			{name: "inside", state: apiv2.PipelineTask_SKIPPED, parent: "condition-1"},
		}, wantErr: true},
		{name: "dependent of a loop without iterations", body: body(map[string]*pipelinespec.PipelineTaskSpec{"empty-loop": leafTask(), "collect": leafTask("empty-loop")}), children: []child{
			failedTrain, {name: "empty-loop", state: apiv2.PipelineTask_SKIPPED, taskType: apiv2.PipelineTask_LOOP},
		}, wantErr: true},
		{name: "dependent of a running task", body: body(map[string]*pipelinespec.PipelineTaskSpec{"slow": leafTask(), "report": leafTask("slow")}), children: []child{
			failedTrain, {name: "slow", state: apiv2.PipelineTask_RUNNING},
		}, wantErr: true},
		{name: "dependent of a succeeded task", body: body(map[string]*pipelinespec.PipelineTaskSpec{"slow": leafTask(), "report": leafTask("slow")}), children: []child{
			failedTrain, {name: "slow", state: apiv2.PipelineTask_SUCCEEDED},
		}, wantErr: true},
		{name: "dependent of a failed task that may retry", body: body(map[string]*pipelinespec.PipelineTaskSpec{"train": retriedTrain, "report": leafTask("train")}), children: []child{failedTrain}, wantErr: true},
		{name: "task that ignores upstream failures", body: body(map[string]*pipelinespec.PipelineTaskSpec{"cleanup": cleanup}), children: []child{failedTrain}, wantErr: true},
		{name: "loop iterations with a sequential body", loop: true, body: body(map[string]*pipelinespec.PipelineTaskSpec{"report": leafTask("train")}), children: []child{
			failedTrain, {name: "train", state: apiv2.PipelineTask_SUCCEEDED, iteration: 1}, {name: "report", state: apiv2.PipelineTask_SUCCEEDED, iteration: 1},
		}},
		{name: "loop iteration whose dependent may start", loop: true, body: body(map[string]*pipelinespec.PipelineTaskSpec{"report": leafTask("train")}), children: []child{
			failedTrain, {name: "train", state: apiv2.PipelineTask_SUCCEEDED, iteration: 1},
		}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			groupName, output := "sub", "Output"
			siblings := upstreamSiblings{subBody: test.body, components: test.components}
			group := upstreamProducer(groupName, apiv2.PipelineTask_FAILED, nil)
			group.Type = apiv2.PipelineTask_DAG
			if test.loop {
				groupName, output = "loop", "pipelinechannel--report-Output"
				siblings = upstreamSiblings{loopBody: test.body, components: test.components}
				group = upstreamProducer(groupName, apiv2.PipelineTask_FAILED, nil)
				group.Type = apiv2.PipelineTask_LOOP
				if !test.driverFailed {
					group.TypeAttributes = &apiv2.PipelineTask_TypeAttributes{IterationCount: util.Int64Pointer(2)}
				}
			}
			group.ScopePath = "root." + groupName
			tasks := []*apiv2.PipelineTask{group, succeeded("other")}
			byName := map[string]*apiv2.PipelineTask{}
			for _, c := range test.children {
				parent := group
				if c.parent != "" {
					parent = byName[c.parent]
				}
				task := &apiv2.PipelineTask{
					TaskId: fmt.Sprintf("%s-%s-%d-id", parent.GetName(), c.name, c.iteration), Name: c.name,
					ParentTaskId: util.StringPointer(parent.GetTaskId()), Type: c.taskType, State: c.state,
					ScopePath: parent.GetScopePath() + "." + c.name,
				}
				if task.Type == apiv2.PipelineTask_TASK_TYPE_UNSPECIFIED {
					task.Type = apiv2.PipelineTask_RUNTIME
				}
				if parent.GetType() == apiv2.PipelineTask_LOOP {
					task.TypeAttributes = &apiv2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(c.iteration)}
				}
				byName[c.name] = task
				tasks = append(tasks, task)
			}
			root, run := upstreamRun(tasks...)
			root.ScopePath = "root"
			task := ignoringUpstreamFailures(&pipelinespec.PipelineTaskSpec{
				Inputs: &pipelinespec.TaskInputsSpec{Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"x": common.InputParamTaskOutput(groupName, output),
					"y": common.InputParamTaskOutput("other", "Output"),
				}},
			})
			optionalString := &pipelinespec.ComponentInputsSpec_ParameterSpec{
				ParameterType: pipelinespec.ParameterType_STRING, DefaultValue: structpb.NewStringValue("fallback"), IsOptional: true,
			}
			parameters, err := resolveParameters(common.Options{
				Run:            run,
				ParentTask:     root,
				ScopePath:      upstreamScopePath(t, task, siblings),
				IterationIndex: -1,
				Task:           task,
				Component: &pipelinespec.ComponentSpec{InputDefinitions: &pipelinespec.ComponentInputsSpec{
					Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": optionalString, "y": optionalString},
				}},
			})
			if test.wantErr {
				require.ErrorContains(t, err, output+" not found")
				return
			}
			require.NoError(t, err)
			x, err := findParameterByIOKey("x", parameters)
			require.NoError(t, err)
			assert.Equal(t, apiv2.IOType_COMPONENT_DEFAULT_INPUT, x.GetType())
			assert.Equal(t, "fallback", x.GetValue().GetStringValue())
		})
	}
}

func TestBlocksDependents_RequiresAFailedArgoNode(t *testing.T) {
	stepThenClean := map[string]*pipelinespec.PipelineTaskSpec{
		"step": leafTask(), "clean": ignoringUpstreamFailures(leafTask("step")),
	}
	subBody := map[string]*pipelinespec.PipelineTaskSpec{
		"step": leafTask(), "clean": ignoringUpstreamFailures(leafTask("step")), "inner": groupTask("comp-inner"),
	}
	scope := upstreamScopePath(t, &pipelinespec.PipelineTaskSpec{}, upstreamSiblings{
		subBody:    subBody,
		loopBody:   stepThenClean,
		components: map[string]map[string]*pipelinespec.PipelineTaskSpec{"comp-inner": stepThenClean},
	})
	failed, succeeded := apiv2.PipelineTask_FAILED, apiv2.PipelineTask_SUCCEEDED
	container, dag := apiv2.PipelineTask_RUNTIME, apiv2.PipelineTask_DAG
	// newTask returns a task of the root DAG, or of parent when it is set.
	newTask := func(name string, taskType apiv2.PipelineTask_TaskType, state apiv2.PipelineTask_TaskState, parent *apiv2.PipelineTask) *apiv2.PipelineTask {
		task := &apiv2.PipelineTask{TaskId: name, Name: name, Type: taskType, State: state, ScopePath: "root." + name}
		if parent != nil {
			task.TaskId = parent.GetTaskId() + "/" + name
			task.ParentTaskId = util.StringPointer(parent.GetTaskId())
			task.ScopePath = parent.GetScopePath() + "." + name
		}
		return task
	}
	// loopOf returns a FAILED loop of two iterations that ran step and clean
	// in the given states, one pair per iteration.
	loopOf := func(states ...[2]apiv2.PipelineTask_TaskState) []*apiv2.PipelineTask {
		loop := newTask("loop", apiv2.PipelineTask_LOOP, failed, nil)
		loop.TypeAttributes = &apiv2.PipelineTask_TypeAttributes{IterationCount: util.Int64Pointer(int64(len(states)))}
		tasks := []*apiv2.PipelineTask{loop}
		for iteration, state := range states {
			for i, name := range []string{"step", "clean"} {
				task := newTask(name, container, state[i], loop)
				task.TaskId = fmt.Sprintf("%s-%d", task.GetTaskId(), iteration)
				task.TypeAttributes = &apiv2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(int64(iteration))}
				tasks = append(tasks, task)
			}
		}
		return tasks
	}
	// subWithInner returns the FAILED DAG "sub", whose step and clean
	// succeeded, and its nested pipeline "inner" with step and clean in the
	// given states.
	subWithInner := func(step, clean apiv2.PipelineTask_TaskState) []*apiv2.PipelineTask {
		sub := newTask("sub", dag, failed, nil)
		inner := newTask("inner", dag, failed, sub)
		return []*apiv2.PipelineTask{
			sub, newTask("step", container, succeeded, sub), newTask("clean", container, succeeded, sub),
			inner, newTask("step", container, step, inner), newTask("clean", container, clean, inner),
		}
	}

	tests := []struct {
		name string
		// tasks holds the task under test first, then its descendants.
		tasks []*apiv2.PipelineTask
		want  bool
	}{
		{name: "failed container", tasks: []*apiv2.PipelineTask{newTask("produce", container, failed, nil)}, want: true},
		{name: "group whose driver failed before it started a child", tasks: []*apiv2.PipelineTask{newTask("sub", dag, failed, nil)}, want: true},
		{name: "group with a failed regular child", tasks: func() []*apiv2.PipelineTask {
			sub := newTask("sub", dag, failed, nil)
			return []*apiv2.PipelineTask{sub, newTask("step", container, failed, sub), newTask("clean", container, succeeded, sub)}
		}(), want: true},
		{name: "group whose only failure ignores upstream failures", tasks: func() []*apiv2.PipelineTask {
			sub := newTask("sub", dag, failed, nil)
			return []*apiv2.PipelineTask{sub, newTask("step", container, succeeded, sub), newTask("clean", container, failed, sub)}
		}()},
		{name: "group failing only through a nested failure that ignores upstream failures", tasks: subWithInner(succeeded, failed)},
		{name: "group with a nested group that failed a regular child", tasks: subWithInner(failed, succeeded), want: true},
		{name: "loop whose iterations failed only through tasks ignoring upstream failures", tasks: loopOf([2]apiv2.PipelineTask_TaskState{succeeded, failed}, [2]apiv2.PipelineTask_TaskState{succeeded, failed})},
		{name: "loop with a regular failure in one iteration", tasks: loopOf([2]apiv2.PipelineTask_TaskState{succeeded, failed}, [2]apiv2.PipelineTask_TaskState{failed, succeeded}), want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			index := newRunIndex(&apiv2.Run{Tasks: test.tasks})
			assert.Equal(t, test.want, index.blocksDependents(scope, test.tasks[0], nil))
		})
	}
}

func TestResolveParameters_IterationProducerLeavesStoredProducersUnchanged(t *testing.T) {
	loopInput := &apiv2.PipelineTask_InputOutputs_IOParameter{
		ParameterKey: "pipelinechannel--train-Output",
		Type:         apiv2.IOType_TASK_OUTPUT_INPUT,
		Value:        structpb.NewStringValue("trained"),
		Producer:     &apiv2.IOProducer{TaskName: "train"},
	}
	loop := &apiv2.PipelineTask{
		TaskId: "loop-id", Name: "for-loop", Type: apiv2.PipelineTask_LOOP,
		Inputs: &apiv2.PipelineTask_InputOutputs{Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{loopInput}},
	}
	// A nested pipeline in the iteration exports its child's output without an iteration.
	nested := upstreamProducer("nested", apiv2.PipelineTask_SUCCEEDED, &apiv2.PipelineTask_InputOutputs{
		Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
			ParameterKey: "Output", Type: apiv2.IOType_OUTPUT, Value: structpb.NewStringValue("nested"),
			Producer: &apiv2.IOProducer{TaskName: "child"},
		}},
	})
	nested.Type = apiv2.PipelineTask_DAG
	nested.ParentTaskId = util.StringPointer(loop.GetTaskId())
	nested.TypeAttributes = &apiv2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(1)}
	stringInput := &pipelinespec.ComponentInputsSpec_ParameterSpec{ParameterType: pipelinespec.ParameterType_STRING}

	parameters, err := resolveParameters(common.Options{
		Run:            &apiv2.Run{Tasks: []*apiv2.PipelineTask{loop, nested}},
		ParentTask:     loop,
		IterationIndex: 1,
		Task: &pipelinespec.PipelineTaskSpec{Inputs: &pipelinespec.TaskInputsSpec{
			Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
				"outside": common.InputParamComponent("pipelinechannel--train-Output"),
				"nested":  common.InputParamTaskOutput("nested", "Output"),
			},
		}},
		Component: &pipelinespec.ComponentSpec{InputDefinitions: &pipelinespec.ComponentInputsSpec{
			Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"outside": stringInput, "nested": stringInput},
		}},
	})
	require.NoError(t, err)
	require.Len(t, parameters, 2)
	for _, parameter := range parameters {
		assert.Equal(t, util.Int64Pointer(1), parameter.ParameterIO.GetProducer().Iteration, parameter.Key)
	}
	assert.Nil(t, loopInput.GetProducer().Iteration)
	assert.Nil(t, nested.GetOutputs().GetParameters()[0].GetProducer().Iteration)
}

func TestResolveParameters_StaticListValidatesLiterals(t *testing.T) {
	allowed := structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{
		structpb.NewNumberValue(1), structpb.NewNumberValue(2),
	}})
	for second, wantErr := range map[float64]bool{2: false, 3: true} {
		t.Run(fmt.Sprintf("second item %v", second), func(t *testing.T) {
			opts := staticParameterListOptions(t,
				map[string]interface{}{"first": 1.0, "second": second},
				referenceItem("first", ""),
				referenceItem("second", ""),
			)
			opts.Component.GetInputDefinitions().GetParameters()["values"].Literals = []*structpb.Value{allowed}

			parameters, err := resolveParameters(opts)
			if wantErr {
				require.ErrorContains(t, err, `validating parameter "values"`)
				return
			}
			require.NoError(t, err)
			require.Len(t, parameters, 1)
			assert.Equal(t, []interface{}{1.0, 2.0}, parameters[0].ParameterIO.GetValue().AsInterface())
		})
	}
}

func TestResolveParameters_StaticListRejectsNullConstant(t *testing.T) {
	opts := staticParameterListOptions(t,
		map[string]interface{}{"name": "a"},
		referenceItem("name", ""),
		constantItem(t, nil),
	)
	_, err := resolveParameters(opts)
	require.ErrorContains(t, err, "list item 1: static list items must not be null")
}

func TestResolveParameters_StaticListRejectsNullTaskOutput(t *testing.T) {
	opts := flatFanInOptions(2)
	opts.Task.Inputs.Artifacts = nil
	opts.Run.GetTasks()[2].GetOutputs().GetParameters()[0].Value = structpb.NewNullValue()
	_, err := resolveParameters(opts)
	require.ErrorContains(t, err, "list item 1: static list items must not be null")
}

func TestResolveParameters_DefaultReplacesWorkspacePath(t *testing.T) {
	for name, test := range map[string]struct {
		parameterType pipelinespec.ParameterType_ParameterTypeEnum
		defaultValue  interface{}
		expected      interface{}
	}{
		"list": {
			parameterType: pipelinespec.ParameterType_LIST,
			defaultValue:  []interface{}{"{{$.workspace_path}}/model", "other"},
			expected:      []interface{}{"/kfp-workspace/model", "other"},
		},
		"string": {
			parameterType: pipelinespec.ParameterType_STRING,
			defaultValue:  "{{$.workspace_path}}/model",
			expected:      "/kfp-workspace/model",
		},
	} {
		t.Run(name, func(t *testing.T) {
			defaultValue, err := structpb.NewValue(test.defaultValue)
			require.NoError(t, err)
			opts := staticParameterListOptions(t, nil)
			opts.Task.Inputs.Parameters = nil
			opts.Component.InputDefinitions.Parameters["values"] = &pipelinespec.ComponentInputsSpec_ParameterSpec{
				ParameterType: test.parameterType,
				DefaultValue:  defaultValue,
				IsOptional:    true,
			}

			parameters, err := resolveParameters(opts)
			require.NoError(t, err)
			require.Len(t, parameters, 1)
			assert.Equal(t, test.expected, parameters[0].ParameterIO.GetValue().AsInterface())
			assert.Equal(t, test.defaultValue, defaultValue.AsInterface(), "the pipeline spec must not change")
		})
	}
}

func Test_getItems(t *testing.T) {
	tests := []struct {
		name           string
		value          *structpb.Value
		wantCount      int
		wantErr        bool
		wantErrContain string
	}{
		{
			name: "list value returns items directly",
			value: structpb.NewListValue(&structpb.ListValue{
				Values: []*structpb.Value{
					structpb.NewStringValue("a"),
					structpb.NewStringValue("b"),
				},
			}),
			wantCount: 2,
		},
		{
			name:      "string value with valid JSON array",
			value:     structpb.NewStringValue(`["x","y"]`),
			wantCount: 2,
		},
		{
			name:      "string value with empty JSON array",
			value:     structpb.NewStringValue(`[]`),
			wantCount: 0,
		},
		{
			name:    "string value with invalid JSON",
			value:   structpb.NewStringValue(`not-json`),
			wantErr: true,
		},
		{
			name:    "string value with empty string",
			value:   structpb.NewStringValue(``),
			wantErr: true,
		},
		{
			name:           "string value with JSON null",
			value:          structpb.NewStringValue(`null`),
			wantErr:        true,
			wantErrContain: "cannot be iterated",
		},
		{
			name:           "string value with JSON number",
			value:          structpb.NewStringValue(`42`),
			wantErr:        true,
			wantErrContain: "cannot be iterated",
		},
		{
			name:           "string value with JSON object",
			value:          structpb.NewStringValue(`{"a":1}`),
			wantErr:        true,
			wantErrContain: "cannot be iterated",
		},
		{
			name:           "string value with JSON boolean",
			value:          structpb.NewStringValue(`true`),
			wantErr:        true,
			wantErrContain: "cannot be iterated",
		},
		{
			name:           "string value with JSON string",
			value:          structpb.NewStringValue(`"hello"`),
			wantErr:        true,
			wantErrContain: "cannot be iterated",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			items, err := getItems(test.value)
			if test.wantErr {
				require.Error(t, err)
				if test.wantErrContain != "" {
					assert.ErrorContains(t, err, test.wantErrContain)
				}
			} else {
				require.NoError(t, err)
				assert.Len(t, items, test.wantCount)
			}
		})
	}
}

func iterationInputResolveOptions(iteration1Value *structpb.Value, optional bool, defaultValue *structpb.Value) common.Options {
	return common.Options{
		ParentTask: &apiv2.PipelineTask{
			TaskId: "parent-task",
			Inputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{
					{
						ParameterKey: "loop-param",
						Value:        structpb.NewStringValue("iter0-val"),
						Producer: &apiv2.IOProducer{
							TaskName:  "producer",
							Iteration: util.Int64Pointer(0),
						},
					},
					{
						ParameterKey: "loop-param",
						Value:        iteration1Value,
						Producer: &apiv2.IOProducer{
							TaskName:  "producer",
							Iteration: util.Int64Pointer(1),
						},
					},
				},
			},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"input": common.InputParamComponent("loop-param"),
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"input": {
						ParameterType: pipelinespec.ParameterType_STRING,
						IsOptional:    optional,
						DefaultValue:  defaultValue,
					},
				},
			},
		},
		IterationIndex: 1,
	}
}

func TestResolveParameters_IterationOptionalNullWithoutDefault(t *testing.T) {
	opts := iterationInputResolveOptions(structpb.NewNullValue(), true, nil)

	parameters, err := resolveParameters(opts)
	require.NoError(t, err)
	assert.Empty(t, parameters)
}

func TestResolveParameters_IterationRequiredNullReturnsError(t *testing.T) {
	opts := iterationInputResolveOptions(structpb.NewNullValue(), false, nil)

	_, err := resolveParameters(opts)
	require.ErrorIs(t, err, ErrResolvedParameterNull)
}

func TestResolveParameters_IterationSelectsNonNullValue(t *testing.T) {
	opts := iterationInputResolveOptions(structpb.NewStringValue("iter1-val"), false, nil)

	parameters, err := resolveParameters(opts)
	require.NoError(t, err)
	require.Len(t, parameters, 1)
	assert.Equal(t, "iter1-val", parameters[0].ParameterIO.GetValue().GetStringValue())
}
