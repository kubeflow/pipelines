// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resolver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	costLimitMessage = "exceeded the evaluation cost limit"
	// expensiveSelector walks a 1,000-element list once per element.
	expensiveSelector = `parseJson(string_value).map(x, parseJson(string_value).map(y, y)).size()`
)

// selectorOptions returns options for a task whose input "x" reads the parent
// input "item" (a 1,000-element JSON list) through spec.
func selectorOptions(t *testing.T, spec *pipelinespec.TaskInputsSpec_InputParameterSpec, destination *pipelinespec.ComponentInputsSpec_ParameterSpec) common.Options {
	t.Helper()
	items := make([]int, 1000)
	for i := range items {
		items[i] = i
	}
	list, err := json.Marshal(items)
	require.NoError(t, err)
	return common.Options{
		ParentTask: &apiv2.PipelineTask{
			TaskId: "parent-task",
			Name:   "parent",
			Inputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
					ParameterKey: "item",
					Value:        structpb.NewStringValue(string(list)),
					Producer:     &apiv2.IOProducer{TaskName: "upstream"},
				}},
			},
		},
		Run: &apiv2.Run{RunId: "run-1"},
		Task: &pipelinespec.PipelineTaskSpec{Inputs: &pipelinespec.TaskInputsSpec{
			Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{"x": spec},
		}},
		Component: &pipelinespec.ComponentSpec{InputDefinitions: &pipelinespec.ComponentInputsSpec{
			Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{"x": destination},
		}},
	}
}

func selectedInput(selector string) *pipelinespec.TaskInputsSpec_InputParameterSpec {
	return &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind:                        &pipelinespec.TaskInputsSpec_InputParameterSpec_ComponentInputParameter{ComponentInputParameter: "item"},
		ParameterExpressionSelector: selector,
	}
}

func listItemInput(selector string) *pipelinespec.TaskInputsSpec_InputParameterSpec {
	return &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterList{
			ParameterList: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListSpec{
				Items: []*pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec{{
					Kind:                        &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_ComponentInputParameter{ComponentInputParameter: "item"},
					ParameterExpressionSelector: selector,
				}},
			},
		},
	}
}

func TestResolveParameters_SelectorOverCostLimitFails(t *testing.T) {
	opts := selectorOptions(t, selectedInput(expensiveSelector), &pipelinespec.ComponentInputsSpec_ParameterSpec{
		ParameterType: pipelinespec.ParameterType_NUMBER_INTEGER,
	})

	_, err := resolveParameters(opts)
	require.Error(t, err)
	require.ErrorContains(t, err, `resolving parameter "x"`)
	require.ErrorContains(t, err, costLimitMessage)
	require.Equal(t, 1, strings.Count(err.Error(), expensiveSelector), "the selector should appear once: %v", err)
}

func TestResolveParameters_StaticListSelectorOverCostLimitFails(t *testing.T) {
	opts := selectorOptions(t, listItemInput(expensiveSelector), &pipelinespec.ComponentInputsSpec_ParameterSpec{
		ParameterType: pipelinespec.ParameterType_LIST,
	})

	_, err := resolveParameters(opts)
	require.Error(t, err)
	require.ErrorContains(t, err, `resolving parameter "x" list item 0`)
	require.ErrorContains(t, err, costLimitMessage)
}

func TestResolveInputParameter_ConstantChannelSelectorOverCostLimitFails(t *testing.T) {
	opts := selectorOptions(t, nil, nil)
	opts.Task.Inputs.Parameters = map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
		"pipelinechannel--sub": selectedInput(expensiveSelector),
	}

	_, _, err := ResolveInputParameter(
		opts,
		common.InputParamConstant("n={{$.inputs.parameters['pipelinechannel--sub']}}"),
		opts.ParentTask.GetInputs().GetParameters(),
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "pipelinechannel--sub")
	require.ErrorContains(t, err, costLimitMessage)
}

func TestSelectorErrorsTruncateLongSelectors(t *testing.T) {
	long := "string_value == '" + strings.Repeat("x", 300) + "' || undeclared"
	requireTruncated := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		require.ErrorContains(t, err, "undeclared reference to 'undeclared'")
		require.NotContains(t, err.Error(), long)
		require.Contains(t, err.Error(), long[:150])
		require.Less(t, len(err.Error()), 600)
	}

	t.Run("input parameter", func(t *testing.T) {
		_, err := resolveParameters(selectorOptions(t, selectedInput(long), &pipelinespec.ComponentInputsSpec_ParameterSpec{
			ParameterType: pipelinespec.ParameterType_STRING,
		}))
		requireTruncated(t, err)
	})
	t.Run("list item", func(t *testing.T) {
		_, err := resolveParameters(selectorOptions(t, listItemInput(long), &pipelinespec.ComponentInputsSpec_ParameterSpec{
			ParameterType: pipelinespec.ParameterType_LIST,
		}))
		requireTruncated(t, err)
	})
	t.Run("channel inside a constant", func(t *testing.T) {
		opts := selectorOptions(t, nil, nil)
		opts.Task.Inputs.Parameters = map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
			"pipelinechannel--sub": selectedInput(long),
		}
		_, _, err := ResolveInputParameter(
			opts,
			common.InputParamConstant("n={{$.inputs.parameters['pipelinechannel--sub']}}"),
			opts.ParentTask.GetInputs().GetParameters(),
		)
		requireTruncated(t, err)
	})
}
