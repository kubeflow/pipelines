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
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	apicommon "github.com/kubeflow/pipelines/backend/src/apiserver/common"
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

func TestResolveTaskFinalStatus_ExitHandlerResolutionPath(t *testing.T) {
	rootTask := &apiv2.PipelineTask{TaskId: "root", Name: "root"}

	// 1. Order 1: dag-1 with child-1 (FAILED) and child-2 (SUCCEEDED) -> dag-1 is FAILED
	dag1 := &apiv2.PipelineTask{
		TaskId:         "dag-1-id",
		Name:           "dag-1",
		ParentTaskId:   util.StringPointer("root"),
		Type:           apiv2.PipelineTask_DAG,
		State:          apiv2.PipelineTask_FAILED,
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "child 1 failed"},
	}
	opts1 := common.Options{
		ParentTask:     rootTask,
		Run:            &apiv2.Run{Tasks: []*apiv2.PipelineTask{dag1}},
		RunName:        "pipeline-run",
		IterationIndex: -1,
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler-1"},
			DependentTasks: []string{"dag-1"},
		},
	}
	spec1 := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "dag-1"},
		},
	}
	res1, err := resolveTaskFinalStatus(opts1, spec1)
	require.NoError(t, err)
	assert.Equal(t, "FAILED", res1.GetStructValue().GetFields()["state"].GetStringValue())
	assert.Equal(t, "dag-1", res1.GetStructValue().GetFields()["pipelineTaskName"].GetStringValue())
	assert.Equal(t, float64(codes.Unknown), res1.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["code"].GetNumberValue())

	// 2. Order 2: dag-2 with child-a (SUCCEEDED) and child-b (FAILED) -> dag-2 is FAILED
	dag2 := &apiv2.PipelineTask{
		TaskId:         "dag-2-id",
		Name:           "dag-2",
		ParentTaskId:   util.StringPointer("root"),
		Type:           apiv2.PipelineTask_DAG,
		State:          apiv2.PipelineTask_FAILED,
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "child b failed"},
	}
	opts2 := common.Options{
		ParentTask:     rootTask,
		Run:            &apiv2.Run{Tasks: []*apiv2.PipelineTask{dag2}},
		RunName:        "pipeline-run",
		IterationIndex: -1,
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler-2"},
			DependentTasks: []string{"dag-2"},
		},
	}
	spec2 := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "dag-2"},
		},
	}
	res2, err := resolveTaskFinalStatus(opts2, spec2)
	require.NoError(t, err)
	assert.Equal(t, "FAILED", res2.GetStructValue().GetFields()["state"].GetStringValue())
	assert.Equal(t, float64(codes.Unknown), res2.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["code"].GetNumberValue())

	// 3. Sibling still running (deferred parent): dag-running is still RUNNING
	dagRunning := &apiv2.PipelineTask{
		TaskId:       "dag-running-id",
		Name:         "dag-running",
		ParentTaskId: util.StringPointer("root"),
		Type:         apiv2.PipelineTask_DAG,
		State:        apiv2.PipelineTask_RUNNING,
	}
	optsRunning := common.Options{
		ParentTask:     rootTask,
		Run:            &apiv2.Run{Tasks: []*apiv2.PipelineTask{dagRunning}},
		RunName:        "pipeline-run",
		IterationIndex: -1,
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "interim-monitor"},
			DependentTasks: []string{"dag-running"},
		},
	}
	specRunning := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "dag-running"},
		},
	}
	_, err = resolveTaskFinalStatus(optsRunning, specRunning)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "producer task state RUNNING is not terminal")

	// 4. Nested exit handlers: outer DAG -> inner DAG
	outerDag := &apiv2.PipelineTask{
		TaskId:       "outer-dag-id",
		Name:         "outer-dag",
		ParentTaskId: util.StringPointer("root"),
		Type:         apiv2.PipelineTask_DAG,
		State:        apiv2.PipelineTask_FAILED,
	}
	innerDag := &apiv2.PipelineTask{
		TaskId:       "inner-dag-id",
		Name:         "inner-dag",
		ParentTaskId: util.StringPointer("outer-dag-id"),
		Type:         apiv2.PipelineTask_DAG,
		State:        apiv2.PipelineTask_FAILED,
	}
	allNestedTasks := []*apiv2.PipelineTask{outerDag, innerDag}

	// Inner exit handler resolves inner-dag (parent is outer-dag)
	optsInner := common.Options{
		ParentTask:     outerDag,
		Run:            &apiv2.Run{Tasks: allNestedTasks},
		RunName:        "pipeline-run",
		IterationIndex: -1,
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "inner-exit-handler"},
			DependentTasks: []string{"inner-dag"},
		},
	}
	specInner := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "inner-dag"},
		},
	}
	resInner, err := resolveTaskFinalStatus(optsInner, specInner)
	require.NoError(t, err)
	assert.Equal(t, "FAILED", resInner.GetStructValue().GetFields()["state"].GetStringValue())
	assert.Equal(t, "inner-dag", resInner.GetStructValue().GetFields()["pipelineTaskName"].GetStringValue())
	assert.Equal(t, float64(codes.Unknown), resInner.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["code"].GetNumberValue())

	// Outer exit handler resolves outer-dag (parent is root)
	optsOuter := common.Options{
		ParentTask:     rootTask,
		Run:            &apiv2.Run{Tasks: allNestedTasks},
		RunName:        "pipeline-run",
		IterationIndex: -1,
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "outer-exit-handler"},
			DependentTasks: []string{"outer-dag"},
		},
	}
	specOuter := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "outer-dag"},
		},
	}
	resOuter, err := resolveTaskFinalStatus(optsOuter, specOuter)
	require.NoError(t, err)
	assert.Equal(t, "FAILED", resOuter.GetStructValue().GetFields()["state"].GetStringValue())
	assert.Equal(t, "outer-dag", resOuter.GetStructValue().GetFields()["pipelineTaskName"].GetStringValue())
	assert.Equal(t, float64(codes.Unknown), resOuter.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["code"].GetNumberValue())
}

func TestResolveTaskFinalStatus_BoundedWait_SucceedsWhenProducerBecomesTerminal(t *testing.T) {
	parent := &apiv2.PipelineTask{TaskId: "parent-1", Name: "root"}
	producer := &apiv2.PipelineTask{
		TaskId:       "task-1",
		Name:         "producer",
		Type:         apiv2.PipelineTask_RUNTIME,
		ParentTaskId: util.StringPointer("parent-1"),
		State:        apiv2.PipelineTask_RUNNING,
	}

	callCount := 0
	opts := common.Options{
		ParentTask:              parent,
		Run:                     &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{producer}},
		RunName:                 "run-1",
		IterationIndex:          -1,
		FinalStatusPollInterval: 10 * time.Millisecond,
		FinalStatusTimeout:      1 * time.Second,
		RunRefresher: func(ctx context.Context) (*apiv2.Run, error) {
			callCount++
			terminalState := apiv2.PipelineTask_RUNNING
			if callCount >= 2 {
				terminalState = apiv2.PipelineTask_SUCCEEDED
			}
			refreshedProducer := &apiv2.PipelineTask{
				TaskId:       "task-1",
				Name:         "producer",
				Type:         apiv2.PipelineTask_RUNTIME,
				ParentTaskId: util.StringPointer("parent-1"),
				State:        terminalState,
			}
			return &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{refreshedProducer}}, nil
		},
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler"},
			DependentTasks: []string{"producer"},
		},
	}

	spec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "producer"},
		},
	}

	res, err := resolveTaskFinalStatus(opts, spec)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "SUCCEEDED", res.GetStructValue().GetFields()["state"].GetStringValue())
	assert.GreaterOrEqual(t, callCount, 2)
}

func TestResolveTaskFinalStatus_BoundedWait_DeadlineExceeded(t *testing.T) {
	parent := &apiv2.PipelineTask{TaskId: "parent-1", Name: "root"}
	producer := &apiv2.PipelineTask{
		TaskId:       "task-1",
		Name:         "producer",
		Type:         apiv2.PipelineTask_RUNTIME,
		ParentTaskId: util.StringPointer("parent-1"),
		State:        apiv2.PipelineTask_RUNNING,
	}

	opts := common.Options{
		ParentTask:              parent,
		Run:                     &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{producer}},
		RunName:                 "run-1",
		IterationIndex:          -1,
		FinalStatusPollInterval: 10 * time.Millisecond,
		FinalStatusTimeout:      40 * time.Millisecond,
		RunRefresher: func(ctx context.Context) (*apiv2.Run, error) {
			return &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{producer}}, nil
		},
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler"},
			DependentTasks: []string{"producer"},
		},
	}

	spec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "producer"},
		},
	}

	_, err := resolveTaskFinalStatus(opts, spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out waiting for producer task")
}

func TestResolveTaskFinalStatus_BoundedWait_DeadlineExceededWithFailedChild_FailsClosedToFailed(t *testing.T) {
	parent := &apiv2.PipelineTask{TaskId: "parent-1", Name: "root"}
	producerDAG := &apiv2.PipelineTask{
		TaskId:       "dag-1",
		Name:         "producer-dag",
		Type:         apiv2.PipelineTask_DAG,
		ParentTaskId: util.StringPointer("parent-1"),
		State:        apiv2.PipelineTask_RUNNING,
	}
	failedChild := &apiv2.PipelineTask{
		TaskId:         "child-failed",
		Name:           "child-failed",
		Type:           apiv2.PipelineTask_RUNTIME,
		ParentTaskId:   util.StringPointer("dag-1"),
		State:          apiv2.PipelineTask_FAILED,
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "child OOMKilled"},
	}
	runningChild := &apiv2.PipelineTask{
		TaskId:       "child-running",
		Name:         "child-running",
		Type:         apiv2.PipelineTask_RUNTIME,
		ParentTaskId: util.StringPointer("dag-1"),
		State:        apiv2.PipelineTask_RUNNING,
	}

	tasks := []*apiv2.PipelineTask{producerDAG, failedChild, runningChild}

	opts := common.Options{
		ParentTask:              parent,
		Run:                     &apiv2.Run{RunId: "run-1", Tasks: tasks},
		RunName:                 "run-1",
		IterationIndex:          -1,
		FinalStatusPollInterval: 10 * time.Millisecond,
		FinalStatusTimeout:      40 * time.Millisecond,
		RunRefresher: func(ctx context.Context) (*apiv2.Run, error) {
			return &apiv2.Run{RunId: "run-1", Tasks: tasks}, nil
		},
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler"},
			DependentTasks: []string{"producer-dag"},
		},
	}

	spec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "producer-dag"},
		},
	}

	res, err := resolveTaskFinalStatus(opts, spec)
	require.NoError(t, err, "Must fail closed to FAILED on deadline timeout when a child is failed")
	assert.Equal(t, "FAILED", res.GetStructValue().GetFields()["state"].GetStringValue())
	assert.Equal(t, "producer-dag", res.GetStructValue().GetFields()["pipelineTaskName"].GetStringValue())
	assert.Equal(t, "child OOMKilled", res.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["message"].GetStringValue())
}

func TestResolveTaskFinalStatus_BoundedWait_ContextCanceled(t *testing.T) {
	parent := &apiv2.PipelineTask{TaskId: "parent-1", Name: "root"}
	producer := &apiv2.PipelineTask{
		TaskId:       "task-1",
		Name:         "producer",
		Type:         apiv2.PipelineTask_RUNTIME,
		ParentTaskId: util.StringPointer("parent-1"),
		State:        apiv2.PipelineTask_RUNNING,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel context

	opts := common.Options{
		ParentTask:              parent,
		Run:                     &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{producer}},
		RunName:                 "run-1",
		IterationIndex:          -1,
		FinalStatusPollInterval: 10 * time.Millisecond,
		FinalStatusTimeout:      5 * time.Second,
		RunRefresher: func(ctx context.Context) (*apiv2.Run, error) {
			return &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{producer}}, nil
		},
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler"},
			DependentTasks: []string{"producer"},
		},
	}

	spec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "producer"},
		},
	}

	_, err := resolveTaskFinalStatusWithContext(ctx, &opts, spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "canceled")
}

func TestResolveTaskFinalStatus_BoundedWait_RefresherErrorFailsClosed(t *testing.T) {
	parent := &apiv2.PipelineTask{TaskId: "parent-1", Name: "root"}
	producer := &apiv2.PipelineTask{
		TaskId:       "task-1",
		Name:         "producer",
		Type:         apiv2.PipelineTask_RUNTIME,
		ParentTaskId: util.StringPointer("parent-1"),
		State:        apiv2.PipelineTask_RUNNING,
	}

	opts := common.Options{
		ParentTask:              parent,
		Run:                     &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{producer}},
		RunName:                 "run-1",
		IterationIndex:          -1,
		FinalStatusPollInterval: 10 * time.Millisecond,
		FinalStatusTimeout:      1 * time.Second,
		RunRefresher: func(ctx context.Context) (*apiv2.Run, error) {
			return nil, fmt.Errorf("network disconnect")
		},
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler"},
			DependentTasks: []string{"producer"},
		},
	}

	spec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "producer"},
		},
	}

	_, err := resolveTaskFinalStatus(opts, spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "network disconnect")
}

func TestResolveTaskFinalStatus_InconsistentParentSucceededWithFailedChild_FailsClosedToFailed(t *testing.T) {
	root := &apiv2.PipelineTask{TaskId: "root", Name: "root"}
	parentDAG := &apiv2.PipelineTask{
		TaskId:       "dag-1",
		Name:         "main-dag",
		Type:         apiv2.PipelineTask_DAG,
		ParentTaskId: util.StringPointer("root"),
		State:        apiv2.PipelineTask_SUCCEEDED, // stale fast-path in DB!
	}
	childTask := &apiv2.PipelineTask{
		TaskId:         "child-1",
		Name:           "child-task",
		Type:           apiv2.PipelineTask_RUNTIME,
		ParentTaskId:   util.StringPointer("dag-1"),
		State:          apiv2.PipelineTask_FAILED,
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "child task failed with OOMKilled"},
	}

	opts := common.Options{
		ParentTask: root,
		Run: &apiv2.Run{
			RunId: "run-1",
			Tasks: []*apiv2.PipelineTask{parentDAG, childTask},
		},
		RunName:        "pipeline-run",
		IterationIndex: -1,
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler"},
			DependentTasks: []string{"main-dag"},
		},
	}
	spec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "main-dag"},
		},
	}

	// Must NOT return SUCCEEDED even though parentDAG was SUCCEEDED; must fail closed to FAILED.
	res, err := resolveTaskFinalStatus(opts, spec)
	require.NoError(t, err)
	assert.Equal(t, "FAILED", res.GetStructValue().GetFields()["state"].GetStringValue(), "Must never return SUCCEEDED when a child task failed")
	assert.Equal(t, "main-dag", res.GetStructValue().GetFields()["pipelineTaskName"].GetStringValue())
	assert.Equal(t, float64(codes.Unknown), res.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["code"].GetNumberValue())
	assert.Equal(t, "child task failed with OOMKilled", res.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["message"].GetStringValue())
}

func TestResolveTaskFinalStatus_InconsistentParentSucceededWithFailedChild_RefreshesAuthoritatively(t *testing.T) {
	root := &apiv2.PipelineTask{TaskId: "root", Name: "root"}
	parentDAG := &apiv2.PipelineTask{
		TaskId:       "dag-1",
		Name:         "main-dag",
		Type:         apiv2.PipelineTask_DAG,
		ParentTaskId: util.StringPointer("root"),
		State:        apiv2.PipelineTask_SUCCEEDED, // stale fast-path
	}
	childTask := &apiv2.PipelineTask{
		TaskId:         "child-1",
		Name:           "child-task",
		Type:           apiv2.PipelineTask_RUNTIME,
		ParentTaskId:   util.StringPointer("dag-1"),
		State:          apiv2.PipelineTask_FAILED,
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "child failed in argo"},
	}

	refreshCallCount := 0
	opts := common.Options{
		ParentTask: root,
		Run: &apiv2.Run{
			RunId: "run-1",
			Tasks: []*apiv2.PipelineTask{parentDAG, childTask},
		},
		RunName:                 "pipeline-run",
		IterationIndex:          -1,
		FinalStatusPollInterval: 10 * time.Millisecond,
		FinalStatusTimeout:      2 * time.Second,
		RunRefresher: func(ctx context.Context) (*apiv2.Run, error) {
			refreshCallCount++
			reconciledDAG := &apiv2.PipelineTask{
				TaskId:         "dag-1",
				Name:           "main-dag",
				Type:           apiv2.PipelineTask_DAG,
				ParentTaskId:   util.StringPointer("root"),
				State:          apiv2.PipelineTask_FAILED,
				StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "reconciled child failure from argo"},
			}
			return &apiv2.Run{
				RunId: "run-1",
				Tasks: []*apiv2.PipelineTask{reconciledDAG, childTask},
			}, nil
		},
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler"},
			DependentTasks: []string{"main-dag"},
		},
	}
	spec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "main-dag"},
		},
	}

	res, err := resolveTaskFinalStatus(opts, spec)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, refreshCallCount, 1, "Must call RunRefresher to obtain authoritative synchronized status")
	assert.Equal(t, "FAILED", res.GetStructValue().GetFields()["state"].GetStringValue())
	assert.Equal(t, float64(codes.Unknown), res.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["code"].GetNumberValue())
	assert.Equal(t, "reconciled child failure from argo", res.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["message"].GetStringValue())
}

func TestResolveTaskFinalStatus_ParentSucceededWithRunningChild_WaitsUntilChildTerminal(t *testing.T) {
	root := &apiv2.PipelineTask{TaskId: "root", Name: "root"}
	parentDAG := &apiv2.PipelineTask{
		TaskId:       "dag-1",
		Name:         "main-dag",
		Type:         apiv2.PipelineTask_DAG,
		ParentTaskId: util.StringPointer("root"),
		State:        apiv2.PipelineTask_SUCCEEDED, // prematurely marked SUCCEEDED
	}
	childRunning := &apiv2.PipelineTask{
		TaskId:       "child-1",
		Name:         "child-task",
		Type:         apiv2.PipelineTask_RUNTIME,
		ParentTaskId: util.StringPointer("dag-1"),
		State:        apiv2.PipelineTask_RUNNING, // still running!
	}

	calls := 0
	opts := common.Options{
		ParentTask: root,
		Run: &apiv2.Run{
			RunId: "run-1",
			Tasks: []*apiv2.PipelineTask{parentDAG, childRunning},
		},
		RunName:                 "pipeline-run",
		IterationIndex:          -1,
		FinalStatusPollInterval: 10 * time.Millisecond,
		FinalStatusTimeout:      2 * time.Second,
		RunRefresher: func(ctx context.Context) (*apiv2.Run, error) {
			calls++
			if calls < 2 {
				return &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{parentDAG, childRunning}}, nil
			}
			terminalChild := &apiv2.PipelineTask{
				TaskId:         "child-1",
				Name:           "child-task",
				Type:           apiv2.PipelineTask_RUNTIME,
				ParentTaskId:   util.StringPointer("dag-1"),
				State:          apiv2.PipelineTask_FAILED,
				StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "child completed with error"},
			}
			reconciledParent := &apiv2.PipelineTask{
				TaskId:         "dag-1",
				Name:           "main-dag",
				Type:           apiv2.PipelineTask_DAG,
				ParentTaskId:   util.StringPointer("root"),
				State:          apiv2.PipelineTask_FAILED,
				StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "child completed with error"},
			}
			return &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{reconciledParent, terminalChild}}, nil
		},
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler"},
			DependentTasks: []string{"main-dag"},
		},
	}
	spec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "main-dag"},
		},
	}

	res, err := resolveTaskFinalStatus(opts, spec)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, calls, 2, "Must wait until running child task completes before resolving final status")
	assert.Equal(t, "FAILED", res.GetStructValue().GetFields()["state"].GetStringValue())
	assert.Equal(t, "child completed with error", res.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["message"].GetStringValue())
}

func TestResolveTaskFinalStatus_ProductionUnmarkedContext_AllTerminalSnapshotRefreshesEngineFailure(t *testing.T) {
	root := &apiv2.PipelineTask{TaskId: "root", Name: "root"}
	parentDAG := &apiv2.PipelineTask{
		TaskId:       "dag-1",
		Name:         "main-dag",
		Type:         apiv2.PipelineTask_DAG,
		ParentTaskId: util.StringPointer("root"),
		State:        apiv2.PipelineTask_SUCCEEDED,
	}
	childTask := &apiv2.PipelineTask{
		TaskId:       "child-1",
		Name:         "child-task",
		Type:         apiv2.PipelineTask_RUNTIME,
		ParentTaskId: util.StringPointer("dag-1"),
		State:        apiv2.PipelineTask_SUCCEEDED,
	}

	refreshCalls := 0
	opts := common.Options{
		ParentTask: root,
		Run: &apiv2.Run{
			RunId: "run-1",
			// Ordinary database snapshot already appears all-terminal and SUCCEEDED
			Tasks: []*apiv2.PipelineTask{parentDAG, childTask},
		},
		RunName:                 "pipeline-run",
		IterationIndex:          -1,
		FinalStatusPollInterval: 10 * time.Millisecond,
		FinalStatusTimeout:      2 * time.Second,
		RunRefresher: func(ctx context.Context) (*apiv2.Run, error) {
			refreshCalls++
			assert.True(t, apicommon.IsAuthoritativeFinalStatusRequired(ctx), "Refresher must receive authoritative requirement context")
			failedChild := &apiv2.PipelineTask{
				TaskId:         "child-1",
				Name:           "child-task",
				Type:           apiv2.PipelineTask_RUNTIME,
				ParentTaskId:   util.StringPointer("dag-1"),
				State:          apiv2.PipelineTask_FAILED,
				StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "engine observed pod failure"},
			}
			failedParent := &apiv2.PipelineTask{
				TaskId:         "dag-1",
				Name:           "main-dag",
				Type:           apiv2.PipelineTask_DAG,
				ParentTaskId:   util.StringPointer("root"),
				State:          apiv2.PipelineTask_FAILED,
				StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "engine observed pod failure"},
			}
			return &apiv2.Run{RunId: "run-1", Tasks: []*apiv2.PipelineTask{failedParent, failedChild}}, nil
		},
		Task: &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: "exit-handler"},
			DependentTasks: []string{"main-dag"},
		},
	}
	spec := &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_{
			TaskFinalStatus: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus{ProducerTask: "main-dag"},
		},
	}

	// Invoke with unmarked context (matching production driver execution)
	unmarkedCtx := context.Background()
	res, err := resolveTaskFinalStatusWithContext(unmarkedCtx, &opts, spec)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, refreshCalls, 1, "Must authoritatively refresh even when snapshot appears all-terminal SUCCEEDED")
	assert.Equal(t, "FAILED", res.GetStructValue().GetFields()["state"].GetStringValue())
	assert.Equal(t, "engine observed pod failure", res.GetStructValue().GetFields()["error"].GetStructValue().GetFields()["message"].GetStringValue())
}
