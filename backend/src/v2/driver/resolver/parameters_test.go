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

// GH-13977. Pipeline channels inside a list or struct constant, such as a dict argument, are resolved at any depth.
func TestResolveInputParameter_StructAndListConstantsWithPipelineChannels(t *testing.T) {
	structValue, err := structpb.NewValue(map[string]interface{}{"a": "heads"})
	require.NoError(t, err)
	selected := common.InputParamComponent("item")
	selected.ParameterExpressionSelector = `parseJson(string_value)["a"]`
	parentInputs := []*apiv2.PipelineTask_InputOutputs_IOParameter{
		{ParameterKey: "name", Value: structpb.NewStringValue("world")},
		{ParameterKey: "num", Value: structpb.NewNumberValue(3)},
		{ParameterKey: "item", Value: structValue},
		{ParameterKey: "null", Value: structpb.NewNullValue()},
	}
	opts := common.Options{
		ParentTask: &apiv2.PipelineTask{TaskId: "parent-task", Name: "parent"},
		Run:        &apiv2.Run{RunId: "run-1"},
		Task: &pipelinespec.PipelineTaskSpec{Inputs: &pipelinespec.TaskInputsSpec{
			Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
				"pipelinechannel--name": common.InputParamComponent("name"),
				"pipelinechannel--num":  common.InputParamComponent("num"),
				"pipelinechannel--item": common.InputParamComponent("item"),
				"pipelinechannel--null": common.InputParamComponent("null"),
				"pipelinechannel--sub":  selected,
			},
		}},
	}
	channel := func(name string) string { return "{{$.inputs.parameters['pipelinechannel--" + name + "']}}" }
	constant := func(t *testing.T, value interface{}) *pipelinespec.TaskInputsSpec_InputParameterSpec {
		constantValue, err := structpb.NewValue(value)
		require.NoError(t, err)
		return &pipelinespec.TaskInputsSpec_InputParameterSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_RuntimeValue{
				RuntimeValue: &pipelinespec.ValueOrRuntimeParameter{
					Value: &pipelinespec.ValueOrRuntimeParameter_Constant{Constant: constantValue},
				},
			},
		}
	}

	tests := []struct {
		name     string
		constant interface{}
		want     interface{}
	}{
		{"struct member keeps type", map[string]interface{}{"n": channel("num"), "s": channel("name")}, map[string]interface{}{"n": float64(3), "s": "world"}},
		{"struct member with text", map[string]interface{}{"path": "/mnt/" + channel("name") + "/data"}, map[string]interface{}{"path": "/mnt/world/data"}},
		{"struct member with a struct channel", map[string]interface{}{"item": channel("item")}, map[string]interface{}{"item": map[string]interface{}{"a": "heads"}}},
		{"struct member with selector", map[string]interface{}{"side": channel("sub")}, map[string]interface{}{"side": "heads"}},
		{"nested struct and list", map[string]interface{}{"a": map[string]interface{}{"b": []interface{}{channel("num"), "n=" + channel("num"), true}}}, map[string]interface{}{"a": map[string]interface{}{"b": []interface{}{float64(3), "n=3", true}}}},
		{"list of structs", []interface{}{map[string]interface{}{"s": channel("name")}, "fixed"}, []interface{}{map[string]interface{}{"s": "world"}, "fixed"}},
		{"keys and other placeholders kept", map[string]interface{}{channel("name"): "{{$.inputs.parameters['x']}}"}, map[string]interface{}{channel("name"): "{{$.inputs.parameters['x']}}"}},
		{"no channels", map[string]interface{}{"n": float64(2), "l": []interface{}{"a"}}, map[string]interface{}{"n": float64(2), "l": []interface{}{"a"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			paramSpec := constant(t, test.constant)
			before := paramSpec.GetRuntimeValue().GetConstant().AsInterface()
			resolved, ioType, err := ResolveInputParameter(opts, paramSpec, parentInputs)
			require.NoError(t, err)
			assert.Equal(t, apiv2.IOType_RUNTIME_VALUE_INPUT, ioType)
			assert.Equal(t, test.want, resolved.GetValue().AsInterface())
			assert.Equal(t, before, paramSpec.GetRuntimeValue().GetConstant().AsInterface(), "the pipeline spec's constant must not change")
		})
	}

	_, _, err = ResolveInputParameter(opts, constant(t, map[string]interface{}{"a": []interface{}{channel("missing")}}), parentInputs)
	require.ErrorContains(t, err, "pipelinechannel--missing")
	// A member that is only a channel with no value, such as an optional parameter set to None, is null; a channel with
	// no value has no text to splice into a string, so that is an error, as it is for a string constant.
	resolved, _, err := ResolveInputParameter(opts, constant(t, map[string]interface{}{"a": channel("null"), "l": []interface{}{channel("null")}}), parentInputs)
	require.NoError(t, err)
	assert.Equal(t, map[string]interface{}{"a": nil, "l": []interface{}{nil}}, resolved.GetValue().AsInterface())
	_, _, err = ResolveInputParameter(opts, constant(t, map[string]interface{}{"a": "x=" + channel("null")}), parentInputs)
	require.ErrorContains(t, err, "pipelinechannel--null")
	require.ErrorIs(t, err, ErrResolvedParameterNull)

	// A channel can also resolve to a null value without an error, here a null
	// constant: null as a whole member, and an error inside text, not empty
	// text.
	opts.Task.Inputs.Parameters["pipelinechannel--none"] = constant(t, nil)
	resolved, _, err = ResolveInputParameter(opts, constant(t, map[string]interface{}{"a": channel("none")}), parentInputs)
	require.NoError(t, err)
	assert.Equal(t, map[string]interface{}{"a": nil}, resolved.GetValue().AsInterface())
	_, _, err = ResolveInputParameter(opts, constant(t, map[string]interface{}{"a": "x=" + channel("none")}), parentInputs)
	require.ErrorIs(t, err, errNullPipelineChannelInText)
	require.ErrorContains(t, err, "pipelinechannel--none")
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

// A pipeline channel input with no value fails the task only where a
// constant needs its text.
func TestResolveParameters_NullPipelineChannelInConstants(t *testing.T) {
	channel := "{{$.inputs.parameters['pipelinechannel--note']}}"
	constant := func(t *testing.T, value interface{}) *pipelinespec.TaskInputsSpec_InputParameterSpec {
		constantValue, err := structpb.NewValue(value)
		require.NoError(t, err)
		return &pipelinespec.TaskInputsSpec_InputParameterSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_RuntimeValue{
				RuntimeValue: &pipelinespec.ValueOrRuntimeParameter{
					Value: &pipelinespec.ValueOrRuntimeParameter_Constant{Constant: constantValue},
				},
			},
		}
	}
	optionsFor := func(input *pipelinespec.TaskInputsSpec_InputParameterSpec, destination *pipelinespec.ComponentInputsSpec_ParameterSpec) common.Options {
		return common.Options{
			// The parent has no value for note, as when an optional
			// pipeline input is left unset.
			ParentTask: &apiv2.PipelineTask{TaskId: "parent-task", Name: "parent", Inputs: &apiv2.PipelineTask_InputOutputs{}},
			Run:        &apiv2.Run{RunId: "run-1"},
			Task: &pipelinespec.PipelineTaskSpec{Inputs: &pipelinespec.TaskInputsSpec{
				Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"pipelinechannel--note": common.InputParamComponent("note"),
					"config":                input,
				},
			}},
			Component: &pipelinespec.ComponentSpec{InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"config": destination},
			}},
		}
	}
	values := func(parameters []ParameterMetadata) map[string]interface{} {
		got := map[string]interface{}{}
		for _, parameter := range parameters {
			got[parameter.Key] = parameter.ParameterIO.GetValue().AsInterface()
		}
		return got
	}

	t.Run("whole dict member is null", func(t *testing.T) {
		parameters, err := resolveParameters(optionsFor(
			constant(t, map[string]interface{}{"note": channel, "tags": []interface{}{channel}}),
			&pipelinespec.ComponentInputsSpec_ParameterSpec{ParameterType: pipelinespec.ParameterType_STRUCT},
		))
		require.NoError(t, err)
		assert.Equal(t, map[string]interface{}{
			"config": map[string]interface{}{"note": nil, "tags": []interface{}{nil}},
		}, values(parameters))
	})

	t.Run("text in a dict member fails", func(t *testing.T) {
		_, err := resolveParameters(optionsFor(
			constant(t, map[string]interface{}{"path": "/mnt/" + channel}),
			&pipelinespec.ComponentInputsSpec_ParameterSpec{ParameterType: pipelinespec.ParameterType_STRUCT},
		))
		require.ErrorIs(t, err, ErrResolvedParameterNull)
	})

	// A channel with no value inside text fails the task even when the input is
	// optional: the input has a value, which cannot be built.
	for name, test := range map[string]struct {
		constant      interface{}
		parameterType pipelinespec.ParameterType_ParameterTypeEnum
	}{
		"text in an optional string fails": {"x-" + channel, pipelinespec.ParameterType_STRING},
		"text in an optional dict fails":   {map[string]interface{}{"path": "/mnt/" + channel}, pipelinespec.ParameterType_STRUCT},
		"text in an optional list fails":   {[]interface{}{"/mnt/" + channel}, pipelinespec.ParameterType_LIST},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := resolveParameters(optionsFor(
				constant(t, test.constant),
				&pipelinespec.ComponentInputsSpec_ParameterSpec{
					ParameterType: test.parameterType,
					IsOptional:    true,
					DefaultValue:  structpb.NewStringValue("default"),
				},
			))
			require.ErrorIs(t, err, errNullPipelineChannelInText)
			require.ErrorIs(t, err, ErrResolvedParameterNull)
			require.ErrorContains(t, err, "pipelinechannel--note")
		})
	}

	// A channel whose own value is text with a channel that has no value is not
	// a null channel: its value cannot be built, so the task fails wherever it
	// is used, and also where nothing uses it.
	aux := "{{$.inputs.parameters['pipelinechannel--aux']}}"
	withAux := func(options common.Options) common.Options {
		options.Task.Inputs.Parameters["pipelinechannel--aux"] = constant(t, "x-"+channel)
		return options
	}
	t.Run("whole dict member whose channel has text with no value fails", func(t *testing.T) {
		_, err := resolveParameters(withAux(optionsFor(
			constant(t, map[string]interface{}{"a": aux}),
			&pipelinespec.ComponentInputsSpec_ParameterSpec{ParameterType: pipelinespec.ParameterType_STRUCT},
		)))
		require.ErrorIs(t, err, errNullPipelineChannelInText)
		require.ErrorContains(t, err, "pipelinechannel--note")
	})
	t.Run("unused channel with text with no value fails", func(t *testing.T) {
		_, err := resolveParameters(withAux(optionsFor(
			constant(t, "plain"),
			&pipelinespec.ComponentInputsSpec_ParameterSpec{ParameterType: pipelinespec.ParameterType_STRING},
		)))
		require.ErrorIs(t, err, errNullPipelineChannelInText)
	})

	t.Run("whole optional string takes its default", func(t *testing.T) {
		parameters, err := resolveParameters(optionsFor(
			constant(t, channel),
			&pipelinespec.ComponentInputsSpec_ParameterSpec{
				ParameterType: pipelinespec.ParameterType_STRING,
				IsOptional:    true,
				DefaultValue:  structpb.NewStringValue("default"),
			},
		))
		require.NoError(t, err)
		assert.Equal(t, map[string]interface{}{"config": "default"}, values(parameters))
	})

	t.Run("whole optional string without a default is left out", func(t *testing.T) {
		parameters, err := resolveParameters(optionsFor(
			constant(t, channel),
			&pipelinespec.ComponentInputsSpec_ParameterSpec{
				ParameterType: pipelinespec.ParameterType_STRING,
				IsOptional:    true,
			},
		))
		require.NoError(t, err)
		assert.Empty(t, values(parameters))
	})

	t.Run("whole required string fails", func(t *testing.T) {
		_, err := resolveParameters(optionsFor(
			constant(t, channel),
			&pipelinespec.ComponentInputsSpec_ParameterSpec{ParameterType: pipelinespec.ParameterType_STRING},
		))
		require.ErrorIs(t, err, ErrResolvedParameterNull)
	})
}
