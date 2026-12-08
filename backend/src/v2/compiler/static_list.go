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
	"fmt"
	"sort"
	"strings"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"google.golang.org/protobuf/types/known/structpb"
)

const genericArtifactSchemaTitle = "system.Artifact"

// validateStaticListInputs checks the parameter_list and artifact_list inputs
// of a task before any backend consumes them.
func validateStaticListInputs(
	spec *pipelinespec.PipelineSpec,
	parent *pipelinespec.ComponentSpec,
	task *pipelinespec.PipelineTaskSpec,
	component *pipelinespec.ComponentSpec,
) error {
	scope := staticListScope{spec: spec, parent: parent}
	parameters := task.GetInputs().GetParameters()
	for _, name := range sortedKeys(parameters) {
		input := parameters[name]
		if input.GetParameterList() == nil {
			continue
		}
		if err := scope.validateParameterList(name, input, component); err != nil {
			return err
		}
	}
	artifacts := task.GetInputs().GetArtifacts()
	for _, name := range sortedKeys(artifacts) {
		input := artifacts[name]
		if input.GetArtifactList() == nil {
			continue
		}
		if err := scope.validateArtifactList(name, input.GetArtifactList(), component); err != nil {
			return err
		}
	}
	return nil
}

// ValidateStaticLists validates the static list inputs of every task in spec,
// so that an invalid list is rejected when the pipeline is uploaded instead of
// when a run is created.
func ValidateStaticLists(spec *pipelinespec.PipelineSpec) error {
	type dag struct {
		name      string
		component *pipelinespec.ComponentSpec
	}
	dags := []dag{{name: "root", component: spec.GetRoot()}}
	components := spec.GetComponents()
	for _, name := range sortedKeys(components) {
		if components[name].GetDag() != nil {
			dags = append(dags, dag{name: name, component: components[name]})
		}
	}
	for _, parent := range dags {
		tasks := parent.component.GetDag().GetTasks()
		for _, taskName := range sortedKeys(tasks) {
			task := tasks[taskName]
			component := components[task.GetComponentRef().GetName()]
			if component == nil {
				// The compiler reports undefined components when a run is created.
				continue
			}
			if err := validateStaticListInputs(spec, parent.component, task, component); err != nil {
				return fmt.Errorf("task %q in %q: %w", taskName, parent.name, err)
			}
		}
	}
	return nil
}

// staticListScope resolves list item sources within the consumer's DAG.
type staticListScope struct {
	spec   *pipelinespec.PipelineSpec
	parent *pipelinespec.ComponentSpec
}

func (s staticListScope) validateParameterList(
	name string,
	input *pipelinespec.TaskInputsSpec_InputParameterSpec,
	component *pipelinespec.ComponentSpec,
) error {
	destination := component.GetInputDefinitions().GetParameters()[name]
	if destination == nil {
		return fmt.Errorf("static parameter list %q has no destination input definition", name)
	}
	if destination.GetParameterType() != pipelinespec.ParameterType_LIST {
		return fmt.Errorf("static parameter list %q requires a LIST destination, got %s", name, destination.GetParameterType())
	}
	if input.GetParameterExpressionSelector() != "" {
		return fmt.Errorf("static parameter list %q cannot use an outer parameter expression selector", name)
	}
	references := 0
	for index, item := range input.GetParameterList().GetItems() {
		var sourceType pipelinespec.ParameterType_ParameterTypeEnum
		var err error
		switch item.GetKind().(type) {
		case *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_Constant:
			if item.GetParameterExpressionSelector() != "" {
				return fmt.Errorf("static parameter list %q item %d: a selector is invalid on a constant item", name, index)
			}
			if isNullValue(item.GetConstant()) {
				return fmt.Errorf("static parameter list %q item %d is null: static list items must be scalar values; remove the item or pass the list as a constant", name, index)
			}
			continue
		case *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_TaskOutputParameter:
			sourceType, err = s.taskOutputParameterType(item.GetTaskOutputParameter())
		case *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_ComponentInputParameter:
			sourceType, err = s.componentInputParameterType(item.GetComponentInputParameter())
		default:
			return fmt.Errorf("static parameter list %q item %d has unsupported kind %T", name, index, item.GetKind())
		}
		if err != nil {
			return fmt.Errorf("static parameter list %q item %d: %w", name, index, err)
		}
		// A selector may extract a scalar from a structured source; the driver checks the selected value.
		if item.GetParameterExpressionSelector() == "" &&
			(sourceType == pipelinespec.ParameterType_LIST || sourceType == pipelinespec.ParameterType_STRUCT) {
			return fmt.Errorf("static parameter list %q item %d must reference a scalar parameter, got %s", name, index, sourceType)
		}
		references++
	}
	if references == 0 {
		return fmt.Errorf("static parameter list %q must contain at least one reference item", name)
	}
	return nil
}

func (s staticListScope) validateArtifactList(
	name string,
	list *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec,
	component *pipelinespec.ComponentSpec,
) error {
	destination := component.GetInputDefinitions().GetArtifacts()[name]
	if destination == nil {
		return fmt.Errorf("static artifact list %q has no destination input definition", name)
	}
	if !destination.GetIsArtifactList() {
		return fmt.Errorf("static artifact list %q requires an artifact-list destination", name)
	}
	if len(list.GetItems()) == 0 {
		return fmt.Errorf("static artifact list %q must contain at least one item", name)
	}
	for index, item := range list.GetItems() {
		var source *pipelinespec.ArtifactTypeSchema
		var isList bool
		var err error
		switch item.GetKind().(type) {
		case *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact:
			source, isList, err = s.taskOutputArtifactType(item.GetTaskOutputArtifact())
		case *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_ComponentInputArtifact:
			source, isList, err = s.componentInputArtifactType(item.GetComponentInputArtifact())
		default:
			return fmt.Errorf("static artifact list %q item %d has unsupported kind %T", name, index, item.GetKind())
		}
		if err != nil {
			return fmt.Errorf("static artifact list %q item %d: %w", name, index, err)
		}
		if isList {
			return fmt.Errorf("static artifact list %q item %d must reference a scalar artifact", name, index)
		}
		if !artifactSchemasCompatible(source, destination.GetArtifactType()) {
			return fmt.Errorf("static artifact list %q item %d has schema %q, which is incompatible with %q",
				name, index, describeArtifactSchema(source), describeArtifactSchema(destination.GetArtifactType()))
		}
	}
	return nil
}

func (s staticListScope) producerComponent(producerTask string) (*pipelinespec.ComponentSpec, error) {
	producer := s.parent.GetDag().GetTasks()[producerTask]
	if producer == nil {
		return nil, fmt.Errorf("producer task %q is not in the consumer's DAG", producerTask)
	}
	component := s.spec.GetComponents()[producer.GetComponentRef().GetName()]
	if component == nil {
		return nil, fmt.Errorf("producer task %q references undefined component %q", producerTask, producer.GetComponentRef().GetName())
	}
	return component, nil
}

func (s staticListScope) taskOutputParameterType(
	source *pipelinespec.TaskInputsSpec_InputParameterSpec_TaskOutputParameterSpec,
) (pipelinespec.ParameterType_ParameterTypeEnum, error) {
	component, err := s.producerComponent(source.GetProducerTask())
	if err != nil {
		return 0, err
	}
	output := component.GetOutputDefinitions().GetParameters()[source.GetOutputParameterKey()]
	if output == nil {
		return 0, fmt.Errorf("producer task %q has no output parameter %q", source.GetProducerTask(), source.GetOutputParameterKey())
	}
	return output.GetParameterType(), nil
}

func (s staticListScope) componentInputParameterType(name string) (pipelinespec.ParameterType_ParameterTypeEnum, error) {
	input := s.parent.GetInputDefinitions().GetParameters()[name]
	if input == nil {
		return 0, fmt.Errorf("parent component has no input parameter %q", name)
	}
	return input.GetParameterType(), nil
}

func (s staticListScope) taskOutputArtifactType(
	source *pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec,
) (*pipelinespec.ArtifactTypeSchema, bool, error) {
	component, err := s.producerComponent(source.GetProducerTask())
	if err != nil {
		return nil, false, err
	}
	output := component.GetOutputDefinitions().GetArtifacts()[source.GetOutputArtifactKey()]
	if output == nil {
		return nil, false, fmt.Errorf("producer task %q has no output artifact %q", source.GetProducerTask(), source.GetOutputArtifactKey())
	}
	return output.GetArtifactType(), output.GetIsArtifactList(), nil
}

func (s staticListScope) componentInputArtifactType(name string) (*pipelinespec.ArtifactTypeSchema, bool, error) {
	input := s.parent.GetInputDefinitions().GetArtifacts()[name]
	if input == nil {
		return nil, false, fmt.Errorf("parent component has no input artifact %q", name)
	}
	return input.GetArtifactType(), input.GetIsArtifactList(), nil
}

// artifactSchemasCompatible mirrors the SDK rule that system.Artifact is
// compatible with every artifact schema. Untitled schemas, which the SDK never
// emits, must use the same kind and match exactly.
// isNullValue reports whether value is unset or a protobuf null.
func isNullValue(value *structpb.Value) bool {
	if value == nil {
		return true
	}
	_, isNull := value.GetKind().(*structpb.Value_NullValue)
	return isNull || value.GetKind() == nil
}

func artifactSchemasCompatible(source, destination *pipelinespec.ArtifactTypeSchema) bool {
	sourceTitle := source.GetSchemaTitle()
	destinationTitle := destination.GetSchemaTitle()
	if sourceTitle == genericArtifactSchemaTitle || destinationTitle == genericArtifactSchemaTitle {
		return true
	}
	switch sourceKind := source.GetKind().(type) {
	case *pipelinespec.ArtifactTypeSchema_SchemaTitle:
		return sourceTitle == destinationTitle &&
			majorVersion(source.GetSchemaVersion()) == majorVersion(destination.GetSchemaVersion())
	case *pipelinespec.ArtifactTypeSchema_InstanceSchema:
		destinationKind, ok := destination.GetKind().(*pipelinespec.ArtifactTypeSchema_InstanceSchema)
		return ok && sourceKind.InstanceSchema == destinationKind.InstanceSchema
	default:
		// schema_uri is deprecated and rejected by the launcher.
		return false
	}
}

// describeArtifactSchema returns a readable identifier for error messages.
func describeArtifactSchema(schema *pipelinespec.ArtifactTypeSchema) string {
	switch kind := schema.GetKind().(type) {
	case *pipelinespec.ArtifactTypeSchema_SchemaTitle:
		return kind.SchemaTitle
	case *pipelinespec.ArtifactTypeSchema_InstanceSchema:
		return "instance_schema " + kind.InstanceSchema
	case *pipelinespec.ArtifactTypeSchema_SchemaUri:
		return "schema_uri"
	default:
		return "unspecified schema"
	}
}

func majorVersion(version string) string {
	major, _, _ := strings.Cut(version, ".")
	return major
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
