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

package compiler

import (
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

type (
	parameterItem = pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec
	artifactItem  = pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec
)

func producerOutputItem(producer, key string) *parameterItem {
	return &parameterItem{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_TaskOutputParameter{
			TaskOutputParameter: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskOutputParameterSpec{
				ProducerTask: producer, OutputParameterKey: key,
			},
		},
	}
}

func parentInputItem(name string) *parameterItem {
	return &parameterItem{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_ComponentInputParameter{
			ComponentInputParameter: name,
		},
	}
}

func constantListItem(value string) *parameterItem {
	return &parameterItem{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_Constant{
			Constant: structpb.NewStringValue(value),
		},
	}
}

func producerArtifactItem(producer, key string) *artifactItem {
	return &artifactItem{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact{
			TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
				ProducerTask: producer, OutputArtifactKey: key,
			},
		},
	}
}

func artifactSchema(title, version string) *pipelinespec.ArtifactTypeSchema {
	return &pipelinespec.ArtifactTypeSchema{
		Kind:          &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: title},
		SchemaVersion: version,
	}
}

// staticListFixture returns a spec whose root DAG contains a producer task
// with scalar, list, and artifact outputs and a STRING/LIST parent input.
func staticListFixture() (*pipelinespec.PipelineSpec, *pipelinespec.ComponentSpec) {
	producer := &pipelinespec.ComponentSpec{
		OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
			Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
				"scalar": {ParameterType: pipelinespec.ParameterType_STRING},
				"list":   {ParameterType: pipelinespec.ParameterType_LIST},
			},
			Artifacts: map[string]*pipelinespec.ComponentOutputsSpec_ArtifactSpec{
				"model":   {ArtifactType: artifactSchema("system.Model", "0.0.1")},
				"dataset": {ArtifactType: artifactSchema("system.Dataset", "0.0.1")},
				"generic": {ArtifactType: artifactSchema("system.Artifact", "0.0.1")},
				"models":  {ArtifactType: artifactSchema("system.Model", "0.0.1"), IsArtifactList: true},
			},
		},
	}
	parent := &pipelinespec.ComponentSpec{
		InputDefinitions: &pipelinespec.ComponentInputsSpec{
			Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
				"name":  {ParameterType: pipelinespec.ParameterType_STRING},
				"names": {ParameterType: pipelinespec.ParameterType_LIST},
			},
		},
		Implementation: &pipelinespec.ComponentSpec_Dag{Dag: &pipelinespec.DagSpec{
			Tasks: map[string]*pipelinespec.PipelineTaskSpec{
				"producer": {ComponentRef: &pipelinespec.ComponentRef{Name: "comp-producer"}},
			},
		}},
	}
	spec := &pipelinespec.PipelineSpec{
		Root:       parent,
		Components: map[string]*pipelinespec.ComponentSpec{"comp-producer": producer},
	}
	return spec, parent
}

func consumerComponent() *pipelinespec.ComponentSpec {
	return &pipelinespec.ComponentSpec{
		InputDefinitions: &pipelinespec.ComponentInputsSpec{
			Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
				"values": {ParameterType: pipelinespec.ParameterType_LIST},
				"single": {ParameterType: pipelinespec.ParameterType_STRING},
			},
			Artifacts: map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec{
				"models": {ArtifactType: artifactSchema("system.Model", "0.0.1"), IsArtifactList: true},
				"model":  {ArtifactType: artifactSchema("system.Model", "0.0.1")},
			},
		},
	}
}

func parameterListTask(name, outerSelector string, items ...*parameterItem) *pipelinespec.PipelineTaskSpec {
	return &pipelinespec.PipelineTaskSpec{
		Inputs: &pipelinespec.TaskInputsSpec{
			Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
				name: {
					Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterList{
						ParameterList: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListSpec{Items: items},
					},
					ParameterExpressionSelector: outerSelector,
				},
			},
		},
	}
}

func artifactListTask(name string, items ...*artifactItem) *pipelinespec.PipelineTaskSpec {
	return &pipelinespec.PipelineTaskSpec{
		Inputs: &pipelinespec.TaskInputsSpec{
			Artifacts: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				name: {
					Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
						ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{Items: items},
					},
				},
			},
		},
	}
}

func TestValidateStaticListInputs(t *testing.T) {
	selectorOnConstant := constantListItem("x")
	selectorOnConstant.ParameterExpressionSelector = "string_value"
	selectedListField := parentInputItem("names")
	selectedListField.ParameterExpressionSelector = "parseJson(string_value)[0]"

	tests := []struct {
		name    string
		task    *pipelinespec.PipelineTaskSpec
		wantErr string
	}{
		{
			name: "parameter references and constants",
			task: parameterListTask("values", "",
				producerOutputItem("producer", "scalar"), constantListItem("b"), parentInputItem("name")),
		},
		{
			name:    "constants only",
			task:    parameterListTask("values", "", constantListItem("a")),
			wantErr: "at least one reference item",
		},
		{
			name: "null constant",
			task: parameterListTask("values", "", parentInputItem("name"), &parameterItem{
				Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_Constant{
					Constant: structpb.NewNullValue(),
				},
			}),
			wantErr: "item 1 is null",
		},
		{
			name:    "selector on constant",
			task:    parameterListTask("values", "", parentInputItem("name"), selectorOnConstant),
			wantErr: "selector is invalid on a constant item",
		},
		{
			name:    "outer selector",
			task:    parameterListTask("values", "string_value", parentInputItem("name")),
			wantErr: "outer parameter expression selector",
		},
		{
			name:    "list-valued producer output",
			task:    parameterListTask("values", "", producerOutputItem("producer", "list")),
			wantErr: "must reference a scalar parameter",
		},
		{
			name:    "list-valued parent input",
			task:    parameterListTask("values", "", parentInputItem("names")),
			wantErr: "must reference a scalar parameter",
		},
		{
			name: "selector on list-valued source",
			task: parameterListTask("values", "", selectedListField),
		},
		{
			name:    "producer outside DAG",
			task:    parameterListTask("values", "", producerOutputItem("missing", "scalar")),
			wantErr: "not in the consumer's DAG",
		},
		{
			name:    "non-list parameter destination",
			task:    parameterListTask("single", "", parentInputItem("name")),
			wantErr: "requires a LIST destination",
		},
		{
			name:    "missing parameter destination",
			task:    parameterListTask("missing", "", parentInputItem("name")),
			wantErr: "no destination input definition",
		},
		{
			name: "compatible artifacts",
			task: artifactListTask("models",
				producerArtifactItem("producer", "model"), producerArtifactItem("producer", "generic")),
		},
		{
			name:    "empty artifact list",
			task:    artifactListTask("models"),
			wantErr: "at least one item",
		},
		{
			name:    "incompatible artifact schema",
			task:    artifactListTask("models", producerArtifactItem("producer", "dataset")),
			wantErr: "incompatible",
		},
		{
			name:    "list-valued artifact source",
			task:    artifactListTask("models", producerArtifactItem("producer", "models")),
			wantErr: "must reference a scalar artifact",
		},
		{
			name:    "non-list artifact destination",
			task:    artifactListTask("model", producerArtifactItem("producer", "model")),
			wantErr: "requires an artifact-list destination",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			spec, parent := staticListFixture()
			err := validateStaticListInputs(spec, parent, test.task, consumerComponent())
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), test.wantErr)
		})
	}
}

func TestAccept_RejectsInvalidStaticList(t *testing.T) {
	root := dagComponent("comp-leaf")
	root.GetDag().GetTasks()["task-comp-leaf"].Inputs = parameterListTask("values", "", constantListItem("a")).GetInputs()
	leaf := containerComponent("exec-leaf")
	leaf.InputDefinitions = consumerComponent().GetInputDefinitions()

	err := Accept(pipelineJob(t, root, map[string]*pipelinespec.ComponentSpec{"comp-leaf": leaf}), nil, &recordingVisitor{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), `task "task-comp-leaf"`)
	assert.Contains(t, err.Error(), "at least one reference item")
}

func TestValidateStaticLists_ChecksEveryDAG(t *testing.T) {
	spec, _ := staticListFixture()
	spec.GetRoot().GetDag().GetTasks()["valid"] = parameterListTask("values", "", producerOutputItem("producer", "scalar"))
	spec.GetRoot().GetDag().GetTasks()["valid"].ComponentRef = &pipelinespec.ComponentRef{Name: "comp-consumer"}
	spec.Components["comp-consumer"] = consumerComponent()
	require.NoError(t, ValidateStaticLists(spec))

	nested, _ := staticListFixture()
	nestedDAG := nested.GetRoot()
	nestedDAG.GetDag().GetTasks()["invalid"] = parameterListTask("values", "", constantListItem("a"))
	nestedDAG.GetDag().GetTasks()["invalid"].ComponentRef = &pipelinespec.ComponentRef{Name: "comp-consumer"}
	spec.Components["comp-nested"] = nestedDAG
	spec.GetRoot().GetDag().GetTasks()["nested"] = &pipelinespec.PipelineTaskSpec{
		ComponentRef: &pipelinespec.ComponentRef{Name: "comp-nested"},
	}

	err := ValidateStaticLists(spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `task "invalid" in "comp-nested"`)
	assert.Contains(t, err.Error(), "at least one reference item")
}

func TestArtifactSchemasCompatible_UntitledSchemas(t *testing.T) {
	instance := func(schema string) *pipelinespec.ArtifactTypeSchema {
		return &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_InstanceSchema{InstanceSchema: schema}}
	}
	uri := &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaUri{}}
	tests := []struct {
		name        string
		source      *pipelinespec.ArtifactTypeSchema
		destination *pipelinespec.ArtifactTypeSchema
		want        bool
	}{
		{"same instance schema", instance("title: a"), instance("title: a"), true},
		{"different instance schema", instance("title: a"), instance("title: b"), false},
		{"schema uri", uri, uri, false},
		{"instance schema to titled", instance("title: a"), artifactSchema("system.Model", "0.0.1"), false},
		{"titled to instance schema", artifactSchema("system.Model", "0.0.1"), instance("title: a"), false},
		{"instance schema to generic", instance("title: a"), artifactSchema("system.Artifact", "0.0.1"), true},
		{"generic to schema uri", artifactSchema("system.Artifact", "0.0.1"), uri, true},
		{"unset kind", &pipelinespec.ArtifactTypeSchema{}, artifactSchema("system.Model", "0.0.1"), false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, artifactSchemasCompatible(test.source, test.destination))
		})
	}
}
