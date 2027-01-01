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
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// selectorOptions returns options for a task whose input "x" reads the parent
// input "item" through spec.
func selectorOptions(spec *pipelinespec.TaskInputsSpec_InputParameterSpec, destination *pipelinespec.ComponentInputsSpec_ParameterSpec) common.Options {
	return common.Options{
		ParentTask: &apiv2.PipelineTask{
			TaskId: "parent-task",
			Name:   "parent",
			Inputs: &apiv2.PipelineTask_InputOutputs{
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
					ParameterKey: "item",
					Value:        structpb.NewStringValue("[1, 2, 3]"),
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
		_, err := resolveParameters(selectorOptions(selectedInput(long), &pipelinespec.ComponentInputsSpec_ParameterSpec{
			ParameterType: pipelinespec.ParameterType_STRING,
		}))
		requireTruncated(t, err)
	})
	t.Run("list item", func(t *testing.T) {
		_, err := resolveParameters(selectorOptions(listItemInput(long), &pipelinespec.ComponentInputsSpec_ParameterSpec{
			ParameterType: pipelinespec.ParameterType_LIST,
		}))
		requireTruncated(t, err)
	})
	t.Run("channel inside a constant", func(t *testing.T) {
		opts := selectorOptions(nil, nil)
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
