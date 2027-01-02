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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/expression"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

func resolveParameters(opts common.Options) ([]ParameterMetadata, error) {
	var parameters []ParameterMetadata
	expr, err := expression.New()
	if err != nil {
		return nil, err
	}
	index := newRunIndex(opts.Run)
	for key, paramSpec := range opts.Task.GetInputs().GetParameters() {
		destination := opts.Component.GetInputDefinitions().GetParameters()[key]
		// Skip resolving dsl.TaskConfig because that information is only available after initPodSpecPatch and
		// extendPodSpecPatch are called.
		if destination.GetParameterType() == pipelinespec.ParameterType_TASK_CONFIG {
			continue
		}
		pm, err := resolveParameterInput(opts, key, paramSpec, destination, expr, index)
		if err != nil {
			return nil, err
		}
		if pm != nil {
			parameters = append(parameters, *pm)
		}
	}

	// Check for parameters in the Component's InputDefinitions that aren't in the task's inputs
	// and add them with their default values if they have one
	if opts.Component.GetInputDefinitions() != nil {
		// Build a map of existing parameter keys
		existingParams := make(map[string]bool)
		for key := range opts.Task.GetInputs().GetParameters() {
			existingParams[key] = true
		}

		// Find default parameters that aren't already in the task
		for name, paramSpec := range opts.Component.GetInputDefinitions().GetParameters() {
			// Skip parameters that are already wired by the task or are injected by
			// this task's own iterator after regular parameter resolution completes.
			if existingParams[name] || isCurrentParameterIteratorInput(opts, name) {
				continue
			}

			// Skip TASK_CONFIG parameters
			if paramSpec.GetParameterType() == pipelinespec.ParameterType_TASK_CONFIG {
				continue
			}

			if paramSpec.GetDefaultValue() == nil {
				if paramSpec.IsOptional {
					continue
				}
				return nil, fmt.Errorf("neither value nor default value provided for non-optional parameter %q", name)
			}

			// Add the default value for any missing input that defines one.
			parameters = append(parameters, componentDefaultParameter(opts, name, nil, paramSpec.GetDefaultValue()))
		}
	}

	return parameters, nil
}

// resolveParameterInput resolves one parameter input of opts.Task. It returns
// nil when an optional input resolves to null and has no default.
func resolveParameterInput(
	opts common.Options,
	key string,
	paramSpec *pipelinespec.TaskInputsSpec_InputParameterSpec,
	destination *pipelinespec.ComponentInputsSpec_ParameterSpec,
	expr *expression.Expr,
	index *runIndex,
) (*ParameterMetadata, error) {
	if listSpec := paramSpec.GetParameterList(); listSpec != nil {
		if destination == nil {
			return nil, fmt.Errorf("static parameter collection %q has no destination input definition", key)
		}
		if destination.GetParameterType() != pipelinespec.ParameterType_LIST {
			return nil, fmt.Errorf("static parameter collection %q requires a LIST destination, got %s", key, destination.GetParameterType())
		}
		value, err := resolveParameterList(opts, key, listSpec, opts.ParentTask.GetInputs().GetParameters(), expr, index)
		if err != nil {
			return nil, err
		}
		if err := util.ValidateLiteralParameter(key, value, destination.GetLiterals()); err != nil {
			return nil, fmt.Errorf("validating parameter %q: %w", key, err)
		}
		return &ParameterMetadata{
			Key:                key,
			InputParameterSpec: paramSpec,
			ParameterIO: &apiv2.PipelineTask_InputOutputs_IOParameter{
				Value:        value,
				Type:         apiv2.IOType_COLLECTED_INPUTS,
				ParameterKey: key,
				Producer: &apiv2.IOProducer{
					TaskName: opts.ParentTask.GetName(),
				},
			},
		}, nil
	}

	v, ioType, err := resolveInputParameter(opts, paramSpec, opts.ParentTask.GetInputs().GetParameters(), index)
	if err != nil {
		// A null optional input takes its default value if it has one, and is
		// skipped otherwise. A channel with no value inside the input's text
		// is not a null input: the input has a value that cannot be built.
		if errors.Is(err, ErrResolvedParameterNull) && !errors.Is(err, errNullPipelineChannelInText) &&
			destination != nil && destination.IsOptional {
			if destination.GetDefaultValue() == nil {
				return nil, nil
			}
			pm := componentDefaultParameter(opts, key, paramSpec, destination.GetDefaultValue())
			return &pm, nil
		}
		// A pipeline channel input that the component does not define only
		// feeds the constants that reference it, so a null one is skipped:
		// each such constant decides what null means where the channel
		// appears.
		if errors.Is(err, ErrResolvedParameterNull) && !errors.Is(err, errNullPipelineChannelInText) &&
			destination == nil && strings.HasPrefix(key, "pipelinechannel--") {
			return nil, nil
		}
		return nil, err
	}

	value := v.GetValue()
	if selector := paramSpec.GetParameterExpressionSelector(); selector != "" {
		selectedValue, err := expr.Select(value, selector)
		if err != nil {
			return nil, fmt.Errorf(
				"resolving parameter %q: evaluation of parameter expression selector %q failed: %w",
				key,
				selector,
				err,
			)
		}
		value = selectedValue
	}
	if destination != nil {
		value, err = normalizeResolvedParameterValue(key, destination, value)
		if err != nil {
			return nil, err
		}
		if err := util.ValidateLiteralParameter(key, value, destination.GetLiterals()); err != nil {
			return nil, fmt.Errorf("validating parameter %q: %w", key, err)
		}
	}

	producer := v.GetProducer()
	if producer == nil {
		return nil, fmt.Errorf("producer cannot be nil")
	}

	return &ParameterMetadata{
		Key:                key,
		InputParameterSpec: paramSpec,
		ParameterIO: &apiv2.PipelineTask_InputOutputs_IOParameter{
			Value:        value,
			Type:         ioType,
			ParameterKey: key,
			Producer:     producerInIteration(producer, opts.IterationIndex),
		},
	}, nil
}

// componentDefaultParameter returns input key set to the destination
// component's default value, with the workspace path placeholder replaced as
// it is in a constant argument.
func componentDefaultParameter(
	opts common.Options,
	key string,
	paramSpec *pipelinespec.TaskInputsSpec_InputParameterSpec,
	defaultValue *structpb.Value,
) ParameterMetadata {
	value, _ := substituteWorkspacePath(defaultValue)
	pm := ParameterMetadata{
		Key:                key,
		InputParameterSpec: paramSpec,
		ParameterIO: &apiv2.PipelineTask_InputOutputs_IOParameter{
			Value:        value,
			Type:         apiv2.IOType_COMPONENT_DEFAULT_INPUT,
			ParameterKey: key,
			Producer: &apiv2.IOProducer{
				TaskName: opts.ParentTask.GetName(),
			},
		},
	}
	if opts.IterationIndex >= 0 {
		pm.ParameterIO.Producer.Iteration = util.Int64Pointer(int64(opts.IterationIndex))
	}
	return pm
}

func resolveParameterList(
	opts common.Options,
	inputName string,
	listSpec *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListSpec,
	inputParameters []*apiv2.PipelineTask_InputOutputs_IOParameter,
	expr *expression.Expr,
	index *runIndex,
) (*structpb.Value, error) {
	values := make([]*structpb.Value, 0, len(listSpec.GetItems()))
	if len(listSpec.GetItems()) == 0 {
		return nil, fmt.Errorf("static parameter collection %q must contain at least one item", inputName)
	}
	inputsByKey := make(map[string][]*apiv2.PipelineTask_InputOutputs_IOParameter)
	for _, input := range inputParameters {
		inputsByKey[input.GetParameterKey()] = append(inputsByKey[input.GetParameterKey()], input)
	}
	for itemIndex, item := range listSpec.GetItems() {
		if item.GetConstant() != nil {
			if item.GetParameterExpressionSelector() != "" {
				return nil, fmt.Errorf("resolving parameter %q list item %d: a selector is invalid on a constant item", inputName, itemIndex)
			}
			if _, isNull := item.GetConstant().GetKind().(*structpb.Value_NullValue); isNull || item.GetConstant().GetKind() == nil {
				return nil, fmt.Errorf("resolving parameter %q list item %d: static list items must not be null", inputName, itemIndex)
			}
			constant, _ := substituteWorkspacePath(item.GetConstant())
			values = append(values, constant)
			continue
		}
		scalarSpec := &pipelinespec.TaskInputsSpec_InputParameterSpec{}
		switch item.GetKind().(type) {
		case *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_TaskOutputParameter:
			scalarSpec.Kind = &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskOutputParameter{
				TaskOutputParameter: item.GetTaskOutputParameter(),
			}
		case *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_ComponentInputParameter:
			scalarSpec.Kind = &pipelinespec.TaskInputsSpec_InputParameterSpec_ComponentInputParameter{
				ComponentInputParameter: item.GetComponentInputParameter(),
			}
		default:
			return nil, fmt.Errorf("resolving parameter %q list item %d: unsupported item kind %T", inputName, itemIndex, item.GetKind())
		}

		resolved, _, err := resolveInputParameter(opts, scalarSpec, inputsByKey[item.GetComponentInputParameter()], index)
		if err != nil {
			return nil, fmt.Errorf("resolving parameter %q list item %d: %w", inputName, itemIndex, err)
		}
		value := resolved.GetValue()
		if selector := item.GetParameterExpressionSelector(); selector != "" {
			value, err = expr.Select(value, selector)
			if err != nil {
				return nil, fmt.Errorf("resolving parameter %q list item %d: evaluation of parameter expression selector %q failed: %w", inputName, itemIndex, selector, err)
			}
		}
		// A selector can extract a list or struct from a STRING source, so
		// scalar-ness is only known after resolution.
		switch value.GetKind().(type) {
		case nil, *structpb.Value_NullValue:
			return nil, fmt.Errorf("resolving parameter %q list item %d: static list items must not be null", inputName, itemIndex)
		case *structpb.Value_ListValue, *structpb.Value_StructValue:
			return nil, fmt.Errorf("resolving parameter %q list item %d: static list items must resolve to scalar values, got %T", inputName, itemIndex, value.GetKind())
		}
		values = append(values, value)
	}
	return structpb.NewListValue(&structpb.ListValue{Values: values}), nil
}

// errNullPipelineChannelInText marks a pipeline channel with no value inside
// text. Errors that carry it also match ErrResolvedParameterNull.
var errNullPipelineChannelInText = errors.New("a pipeline channel with no value has no text to splice into a string")

// isNullValue reports whether value is absent or a protobuf null.
func isNullValue(value *structpb.Value) bool {
	if value == nil {
		return true
	}
	_, isNull := value.GetKind().(*structpb.Value_NullValue)
	return isNull
}

// wholePipelineChannel reports whether s is exactly one pipeline channel placeholder, and returns its parameter name.
func wholePipelineChannel(s string) (string, bool) {
	isMatch, isPipelineChannel, paramName := common.ParsePipelineParam(s)
	if isMatch && isPipelineChannel && s == "{{$.inputs.parameters['"+paramName+"']}}" {
		return paramName, true
	}
	return "", false
}

// resolvePipelineChannelsInValue returns value with the pipeline channel placeholders in its strings replaced,
// including the strings of lists and structs at any depth. A list or struct member that is exactly one channel becomes
// the channel's value, so it keeps the value's type. Any other string gets each channel's text. Struct keys and other
// placeholders are left as they are. value is not modified, since it belongs to the pipeline spec.
func resolvePipelineChannelsInValue(value *structpb.Value, resolveChannel func(paramName string) (*structpb.Value, error)) (*structpb.Value, error) {
	switch kind := value.GetKind().(type) {
	case *structpb.Value_StringValue:
		interpolated, err := common.ReplacePipelineChannels(kind.StringValue, func(paramName string) (string, error) {
			resolved, err := resolveChannel(paramName)
			if errors.Is(err, ErrResolvedParameterNull) {
				return "", fmt.Errorf("%w: %w", errNullPipelineChannelInText, err)
			}
			if err != nil {
				return "", err
			}
			if isNullValue(resolved) {
				return "", fmt.Errorf("pipeline channel %s: %w: %w", paramName, errNullPipelineChannelInText, ErrResolvedParameterNull)
			}
			return util.PBValueToText(resolved)
		})
		if err != nil || interpolated == kind.StringValue {
			return value, err
		}
		return structpb.NewStringValue(interpolated), nil
	case *structpb.Value_ListValue:
		elements := make([]*structpb.Value, len(kind.ListValue.GetValues()))
		for i, element := range kind.ListValue.GetValues() {
			resolved, err := resolvePipelineChannelsInMember(element, resolveChannel)
			if err != nil {
				return nil, err
			}
			elements[i] = resolved
		}
		return structpb.NewListValue(&structpb.ListValue{Values: elements}), nil
	case *structpb.Value_StructValue:
		fields := make(map[string]*structpb.Value, len(kind.StructValue.GetFields()))
		for key, field := range kind.StructValue.GetFields() {
			resolved, err := resolvePipelineChannelsInMember(field, resolveChannel)
			if err != nil {
				return nil, err
			}
			fields[key] = resolved
		}
		return structpb.NewStructValue(&structpb.Struct{Fields: fields}), nil
	}
	return value, nil
}

// resolvePipelineChannelsInMember resolves a member of a list or struct constant: a member that is exactly one channel
// takes the channel's value, or null when the channel has none, such as an optional pipeline parameter set to None. A
// channel whose value cannot be built, because it is text with a channel that has no value, is an error. Any other
// member is resolved by resolvePipelineChannelsInValue.
func resolvePipelineChannelsInMember(member *structpb.Value, resolveChannel func(paramName string) (*structpb.Value, error)) (*structpb.Value, error) {
	paramName, ok := wholePipelineChannel(member.GetStringValue())
	if !ok {
		return resolvePipelineChannelsInValue(member, resolveChannel)
	}
	resolved, err := resolveChannel(paramName)
	if errors.Is(err, errNullPipelineChannelInText) {
		return nil, err
	}
	if errors.Is(err, ErrResolvedParameterNull) || (err == nil && isNullValue(resolved)) {
		return structpb.NewNullValue(), nil
	}
	return resolved, err
}

// substituteWorkspacePath returns value with the workspace path placeholder
// replaced by the workspace mount path in every string, including the strings
// of lists and structs at any depth, and reports whether it had any. value is
// not modified, since it belongs to the pipeline spec.
func substituteWorkspacePath(value *structpb.Value) (*structpb.Value, bool) {
	switch kind := value.GetKind().(type) {
	case *structpb.Value_StringValue:
		if !strings.Contains(kind.StringValue, component.WorkspacePathPlaceholder) {
			return value, false
		}
		return structpb.NewStringValue(strings.ReplaceAll(kind.StringValue, component.WorkspacePathPlaceholder, component.WorkspaceMountPath)), true
	case *structpb.Value_ListValue:
		elements := make([]*structpb.Value, len(kind.ListValue.GetValues()))
		substituted := false
		for i, element := range kind.ListValue.GetValues() {
			var found bool
			elements[i], found = substituteWorkspacePath(element)
			substituted = substituted || found
		}
		if !substituted {
			return value, false
		}
		return structpb.NewListValue(&structpb.ListValue{Values: elements}), true
	case *structpb.Value_StructValue:
		fields := make(map[string]*structpb.Value, len(kind.StructValue.GetFields()))
		substituted := false
		for key, field := range kind.StructValue.GetFields() {
			var found bool
			fields[key], found = substituteWorkspacePath(field)
			substituted = substituted || found
		}
		if !substituted {
			return value, false
		}
		return structpb.NewStructValue(&structpb.Struct{Fields: fields}), true
	}
	return value, false
}

func isCurrentParameterIteratorInput(opts common.Options, name string) bool {
	iterator := opts.Task.GetParameterIterator()
	return iterator != nil && iterator.GetItemInput() == name
}

func canExportIterationCollection(task *apiv2.PipelineTask) bool {
	switch task.GetType() {
	case apiv2.PipelineTask_LOOP, apiv2.PipelineTask_DAG,
		apiv2.PipelineTask_ROOT, apiv2.PipelineTask_CONDITION,
		apiv2.PipelineTask_CONDITION_BRANCH:
		return true
	default:
		return false
	}
}

func isZeroIterationLoopTask(task *apiv2.PipelineTask) bool {
	if task == nil || task.GetType() != apiv2.PipelineTask_LOOP || task.GetTypeAttributes() == nil {
		return false
	}
	return task.GetTypeAttributes().GetIterationCount() == 0
}

func emptyCollectedParameterOutput(key, producerTaskName string) *apiv2.PipelineTask_InputOutputs_IOParameter {
	return &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        ToListValue(nil),
		Type:         apiv2.IOType_COLLECTED_INPUTS,
		ParameterKey: key,
		Producer: &apiv2.IOProducer{
			TaskName: producerTaskName,
		},
	}
}

func canonicalTaskFinalStatusCode(task *apiv2.PipelineTask) int32 {
	if task != nil && task.GetState() == apiv2.PipelineTask_FAILED {
		return int32(codes.Unknown)
	}
	return int32(codes.OK)
}

func normalizeResolvedParameterValue(
	name string,
	spec *pipelinespec.ComponentInputsSpec_ParameterSpec,
	value *structpb.Value,
) (*structpb.Value, error) {
	if spec == nil {
		return value, nil
	}
	if value == nil {
		return nil, fmt.Errorf("input parameter %q has no value", name)
	}

	if spec.GetParameterType() == pipelinespec.ParameterType_STRING {
		if _, isValueString := value.GetKind().(*structpb.Value_StringValue); isValueString {
			return value, nil
		}
		text, err := util.PBValueToText(value)
		if err != nil {
			return nil, fmt.Errorf("converting input parameter %q to string: %w", name, err)
		}
		return structpb.NewStringValue(text), nil
	}

	typeMismatch := func(actual string) error {
		return fmt.Errorf("input parameter %q type mismatch: expect %s, got %s", name, spec.GetParameterType(), actual)
	}

	switch value.GetKind().(type) {
	case *structpb.Value_NullValue:
		return nil, fmt.Errorf("got null for input parameter %q", name)
	case *structpb.Value_StringValue:
		return nil, typeMismatch("string")
	case *structpb.Value_NumberValue:
		if spec.GetParameterType() != pipelinespec.ParameterType_NUMBER_DOUBLE &&
			spec.GetParameterType() != pipelinespec.ParameterType_NUMBER_INTEGER {
			return nil, typeMismatch("number")
		}
	case *structpb.Value_BoolValue:
		if spec.GetParameterType() != pipelinespec.ParameterType_BOOLEAN {
			return nil, typeMismatch("bool")
		}
	case *structpb.Value_ListValue:
		if spec.GetParameterType() != pipelinespec.ParameterType_LIST {
			return nil, typeMismatch("list")
		}
	case *structpb.Value_StructValue:
		if spec.GetParameterType() != pipelinespec.ParameterType_STRUCT &&
			spec.GetParameterType() != pipelinespec.ParameterType_TASK_FINAL_STATUS &&
			spec.GetParameterType() != pipelinespec.ParameterType_TASK_CONFIG {
			return nil, typeMismatch("struct")
		}
	default:
		return nil, fmt.Errorf("parameter %s has unknown protobuf.Value type", name)
	}
	return value, nil
}

// ResolveInputParameter resolves the parameter bound by paramSpec, reading
// component inputs from inputParams.
func ResolveInputParameter(
	opts common.Options,
	paramSpec *pipelinespec.TaskInputsSpec_InputParameterSpec,
	inputParams []*apiv2.PipelineTask_InputOutputs_IOParameter,
) (*apiv2.PipelineTask_InputOutputs_IOParameter, apiv2.IOType, error) {
	return resolveInputParameter(opts, paramSpec, inputParams, newRunIndex(opts.Run))
}

// resolveInputParameter resolves the parameter bound by paramSpec, looking up
// task outputs through index.
func resolveInputParameter(
	opts common.Options,
	paramSpec *pipelinespec.TaskInputsSpec_InputParameterSpec,
	inputParams []*apiv2.PipelineTask_InputOutputs_IOParameter,
	index *runIndex,
) (*apiv2.PipelineTask_InputOutputs_IOParameter, apiv2.IOType, error) {
	switch t := paramSpec.Kind.(type) {
	case *pipelinespec.TaskInputsSpec_InputParameterSpec_ComponentInputParameter:
		glog.V(4).Infof("resolving component input parameter %s", paramSpec.GetComponentInputParameter())
		resolvedInput, err := resolveParameterComponentInputParameter(opts, paramSpec, inputParams)
		if err != nil {
			return nil, apiv2.IOType_COMPONENT_INPUT, err
		}
		return resolvedInput, apiv2.IOType_COMPONENT_INPUT, nil
	case *pipelinespec.TaskInputsSpec_InputParameterSpec_TaskOutputParameter:
		parameter, err := resolveTaskOutputParameter(opts, paramSpec, index)
		if err != nil {
			return nil, apiv2.IOType_TASK_OUTPUT_INPUT, err
		}
		ioType := apiv2.IOType_TASK_OUTPUT_INPUT
		if parameter.GetType() == apiv2.IOType_COLLECTED_INPUTS {
			ioType = apiv2.IOType_COLLECTED_INPUTS
		}
		return parameter, ioType, nil
	case *pipelinespec.TaskInputsSpec_InputParameterSpec_RuntimeValue:
		glog.V(4).Infof("resolving runtime value %s", paramSpec.GetRuntimeValue().String())
		runtimeValue := paramSpec.GetRuntimeValue()
		switch t := runtimeValue.Value.(type) {
		case *pipelinespec.ValueOrRuntimeParameter_Constant:
			val := runtimeValue.GetConstant()
			valStr := val.GetStringValue()
			var v *structpb.Value
			switch valStr {
			case "{{$.pipeline_job_name}}":
				v = structpb.NewStringValue(opts.RunDisplayName)
			case "{{$.pipeline_job_resource_name}}":
				v = structpb.NewStringValue(opts.RunName)
			case "{{$.pipeline_job_uuid}}":
				v = structpb.NewStringValue(opts.Run.GetRunId())
			case "{{$.pipeline_job_create_time_utc}}":
				v = structpb.NewStringValue(opts.PipelineJobCreateTimeUTC)
			case "{{$.pipeline_job_schedule_time_utc}}":
				v = structpb.NewStringValue(opts.PipelineJobScheduleTimeUTC)
			case "{{$.pipeline_task_name}}":
				v = structpb.NewStringValue(opts.TaskName)
			case "{{$.pipeline_task_uuid}}":
				if opts.ParentTask == nil {
					return nil, apiv2.IOType_UNSPECIFIED, fmt.Errorf("parent task should not be nil")
				}
				v = structpb.NewStringValue(opts.ParentTask.GetTaskId())
			default:
				v, _ = substituteWorkspacePath(val)
			}
			// When a constant runtime value is a pipeline channel, then we expect the source value to be found
			// via the pipeline channel's key within this task's inputs.
			resolveChannel := func(paramName string) (*apiv2.PipelineTask_InputOutputs_IOParameter, apiv2.IOType, error) {
				channelParamSpec, ok := opts.Task.Inputs.GetParameters()[paramName]
				if !ok {
					return nil, apiv2.IOType_RUNTIME_VALUE_INPUT, fmt.Errorf("pipeline channel %s not found in task %s", paramName, opts.TaskName)
				}
				resolved, ioType, err := resolveInputParameter(opts, channelParamSpec, inputParams, index)
				if err != nil {
					return nil, ioType, fmt.Errorf("resolving pipeline channel %s in task %s: %w", paramName, opts.TaskName, err)
				}
				selector := channelParamSpec.GetParameterExpressionSelector()
				if selector == "" {
					return resolved, ioType, nil
				}
				expr, err := expression.New()
				if err != nil {
					return nil, ioType, err
				}
				selected, err := expr.Select(resolved.GetValue(), selector)
				if err != nil {
					return nil, ioType, fmt.Errorf("resolving pipeline channel %s in task %s: evaluation of parameter expression selector %q failed: %w", paramName, opts.TaskName, selector, err)
				}
				// Build a new parameter, since resolved belongs to the run.
				return &apiv2.PipelineTask_InputOutputs_IOParameter{
					Value:        selected,
					Type:         resolved.GetType(),
					ParameterKey: resolved.GetParameterKey(),
					Producer:     resolved.GetProducer(),
				}, ioType, nil
			}
			if paramName, ok := wholePipelineChannel(v.GetStringValue()); ok {
				// The whole constant is one channel, so keep the channel value's type.
				return resolveChannel(paramName)
			}
			// Otherwise splice the channels into the constant: into its text when it is a template (e.g. an
			// f-string), or into its strings at any depth when it is a list or struct (e.g. a dict argument).
			v, err := resolvePipelineChannelsInValue(v, func(paramName string) (*structpb.Value, error) {
				resolved, _, err := resolveChannel(paramName)
				return resolved.GetValue(), err
			})
			if err != nil {
				return nil, apiv2.IOType_RUNTIME_VALUE_INPUT, err
			}

			ioParameter := &apiv2.PipelineTask_InputOutputs_IOParameter{
				ParameterKey: "",
				Value:        v,
				Producer: &apiv2.IOProducer{
					TaskName: opts.ParentTask.GetName(),
				},
			}
			return ioParameter, apiv2.IOType_RUNTIME_VALUE_INPUT, nil
		default:
			return nil, apiv2.IOType_UNSPECIFIED, paramError(paramSpec, fmt.Errorf("param runtime value spec of type %T not implemented", t))
		}
	case *pipelinespec.TaskInputsSpec_InputParameterSpec_TaskFinalStatus_:
		value, err := resolveTaskFinalStatus(opts, paramSpec)
		if err != nil {
			return nil, apiv2.IOType_TASK_FINAL_STATUS_OUTPUT, err
		}
		return &apiv2.PipelineTask_InputOutputs_IOParameter{
			ParameterKey: "status",
			Value:        value,
			Producer: &apiv2.IOProducer{
				TaskName: opts.ParentTask.GetName(),
			},
		}, apiv2.IOType_TASK_FINAL_STATUS_OUTPUT, nil
	default:
		return nil, apiv2.IOType_UNSPECIFIED, paramError(paramSpec, fmt.Errorf("parameter spec of type %T not implemented yet", t))
	}
}

// resolveTaskOutputParameter resolves a parameter bound to an output of a
// task in opts.ParentTask's scope.
func resolveTaskOutputParameter(
	opts common.Options,
	spec *pipelinespec.TaskInputsSpec_InputParameterSpec,
	index *runIndex,
) (*apiv2.PipelineTask_InputOutputs_IOParameter, error) {
	tasks, err := index.subTasksOf(opts.ParentTask)
	if err != nil {
		return nil, err
	}
	if tasks == nil {
		return nil, fmt.Errorf("failed to get sub tasks for task %s", opts.ParentTask.Name)
	}
	producerTaskAmbiguousName := spec.GetTaskOutputParameter().GetProducerTask()
	if producerTaskAmbiguousName == "" {
		return nil, fmt.Errorf("producerTask task cannot be empty")
	}
	producerTaskUniqueName := siblingTaskKey(producerTaskAmbiguousName, opts.ParentTask, opts.IterationIndex)
	outputKey := spec.GetTaskOutputParameter().GetOutputParameterKey()
	// producerTask is the specific task guaranteed to have the output parameter
	// producerTaskUniqueName may look something like "task_name_a_dag_id_1_idx_0"
	producerTask := tasks[producerTaskUniqueName]
	if producerTask == nil {
		return nil, fmt.Errorf("producerTask task %s not found", producerTaskUniqueName)
	}
	outputs := producerTask.GetOutputs().GetParameters()
	if len(outputs) == 0 && isZeroIterationLoopTask(producerTask) {
		return emptyCollectedParameterOutput(outputKey, producerTask.GetName()), nil
	}
	outputIO, err := findParameterByProducerKeyInList(outputKey, producerTask.GetName(), outputs, canExportIterationCollection(producerTask))
	if err != nil {
		return nil, err
	}
	if outputIO == nil {
		if isZeroIterationLoopTask(producerTask) {
			return emptyCollectedParameterOutput(outputKey, producerTask.GetName()), nil
		}
		return nil, fmt.Errorf("output parameter %s not found", outputKey)
	}
	return outputIO, nil
}

func resolveParameterComponentInputParameter(
	opts common.Options,
	paramSpec *pipelinespec.TaskInputsSpec_InputParameterSpec,
	inputParams []*apiv2.PipelineTask_InputOutputs_IOParameter,
) (*apiv2.PipelineTask_InputOutputs_IOParameter, error) {
	paramName := paramSpec.GetComponentInputParameter()
	if paramName == "" {
		return nil, paramError(paramSpec, fmt.Errorf("empty component input"))
	}

	var matchingParams []*apiv2.PipelineTask_InputOutputs_IOParameter
	for _, param := range inputParams {
		if paramName == param.ParameterKey {
			matchingParams = append(matchingParams, param)
		}
	}

	if len(matchingParams) == 0 {
		return nil, ErrResolvedParameterNull
	}

	selected := matchingParams[0]
	if len(matchingParams) > 1 {
		for _, param := range matchingParams {
			if param.GetProducer() != nil && param.GetProducer().Iteration != nil &&
				*param.GetProducer().Iteration == int64(opts.IterationIndex) {
				selected = param
				break
			}
		}
	}

	// This can occur when a runtime config has a "None" optional value.
	// Return ErrResolvedParameterNull so the caller can handle optional
	// defaults or required-parameter validation.
	val := selected.GetValue()
	if val == nil {
		return nil, ErrResolvedParameterNull
	}
	if _, isNull := val.GetKind().(*structpb.Value_NullValue); isNull {
		return nil, ErrResolvedParameterNull
	}

	return selected, nil
}

// resolveParameterIterator handles parameter Iterator Input resolution
func resolveParameterIterator(
	opts common.Options,
	parameters []ParameterMetadata,
) ([]ParameterMetadata, *int, error) {
	var value *structpb.Value
	var iteratorInputDefinitionKey string
	var iterator = opts.Task.GetParameterIterator()
	switch iterator.GetItems().GetKind().(type) {
	case *pipelinespec.ParameterIteratorSpec_ItemsSpec_InputParameter:
		// This should be the key input into the for loop task
		iteratorInputDefinitionKey = iterator.GetItemInput()
		// Used to look up the Parameter from the resolved list
		// The key here should map to a ParameterMetadata.Key that
		// was resolved in the prior loop.
		sourceInputParameterKey := iterator.GetItems().GetInputParameter()

		// Determine if the parameter is a parameter or an artifact

		var err error
		parameterIO, err := findParameterByIOKey(sourceInputParameterKey, parameters)
		if err != nil {
			return nil, nil, err
		}
		value = parameterIO.GetValue()
	case *pipelinespec.ParameterIteratorSpec_ItemsSpec_Raw:
		valueRaw := iterator.GetItems().GetRaw()
		var unmarshalledRaw interface{}
		err := json.Unmarshal([]byte(valueRaw), &unmarshalledRaw)
		if err != nil {
			return nil, nil, fmt.Errorf("error unmarshall raw string: %q", err)
		}
		value, err = structpb.NewValue(unmarshalledRaw)
		if err != nil {
			return nil, nil, fmt.Errorf("error converting unmarshalled raw string into protobuf Value type: %q", err)
		}
		iteratorInputDefinitionKey = iterator.GetItemInput()

	default:
		return nil, nil, fmt.Errorf("cannot find parameter iterator")
	}

	items, err := getItems(value)
	if err != nil {
		return nil, nil, err
	}

	var parameterMetadataList []ParameterMetadata
	for i, item := range items {
		pm := ParameterMetadata{
			Key: iteratorInputDefinitionKey,
			ParameterIO: &apiv2.PipelineTask_InputOutputs_IOParameter{
				Value:        item,
				Type:         apiv2.IOType_ITERATOR_INPUT,
				ParameterKey: iteratorInputDefinitionKey,
				Producer: &apiv2.IOProducer{
					TaskName:  opts.TaskName,
					Iteration: util.Int64Pointer(int64(i)),
				},
			},
			ParameterIterator: iterator,
		}
		parameterMetadataList = append(parameterMetadataList, pm)
	}
	count := len(items)
	return parameterMetadataList, &count, nil
}

func resolveTaskFinalStatus(opts common.Options,
	spec *pipelinespec.TaskInputsSpec_InputParameterSpec,
) (*structpb.Value, error) {
	tasks, err := getSubTasks(opts.ParentTask, opts.Run.Tasks, nil)
	if err != nil {
		return nil, err
	}
	if tasks == nil {
		return nil, fmt.Errorf("failed to get sub tasks for task %s", opts.ParentTask.Name)
	}
	producerTaskAmbiguousName := spec.GetTaskFinalStatus().GetProducerTask()
	if producerTaskAmbiguousName == "" {
		return nil, fmt.Errorf("producerTask task cannot be empty")
	}
	producerTaskUniqueName := getTaskNameWithTaskID(producerTaskAmbiguousName, opts.ParentTask.GetTaskId())
	if opts.IterationIndex >= 0 {
		producerTaskUniqueName = getTaskNameWithIterationIndex(producerTaskUniqueName, int64(opts.IterationIndex))
	}
	producer, ok := tasks[producerTaskUniqueName]

	if len(opts.Task.DependentTasks) == 0 {
		return nil, fmt.Errorf("task %v has no dependent tasks", opts.Task.TaskInfo.GetName())
	}
	if !ok {
		return nil, fmt.Errorf("producer task, %v, not in tasks", producer.GetName())
	}

	finalStatus := pipelinespec.PipelineTaskFinalStatus{
		State:                   producer.GetState().String(),
		PipelineTaskName:        producer.GetName(),
		PipelineJobResourceName: opts.RunName,
		Error: &status.Status{
			Message: producer.GetStatusMetadata().GetMessage(),
			Code:    canonicalTaskFinalStatusCode(producer),
		},
	}
	finalStatusJSON, err := protojson.Marshal(&finalStatus)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal PipelineTaskFinalStatus: %w", err)
	}

	var finalStatusMap map[string]interface{}
	if err := json.Unmarshal(finalStatusJSON, &finalStatusMap); err != nil {
		return nil, fmt.Errorf("failed to unmarshal JSON of PipelineTaskFinalStatus: %w", err)
	}

	finalStatusStruct, err := structpb.NewStruct(finalStatusMap)
	if err != nil {
		return nil, fmt.Errorf("failed to create structpb.Struct: %w", err)
	}

	return structpb.NewStructValue(finalStatusStruct), nil
}

// getItems iteration items from a structpb.Value.
// Return value may be
// * a list of JSON serializable structs
// * a list of structpb.Value
func getItems(value *structpb.Value) (items []*structpb.Value, err error) {
	switch v := value.GetKind().(type) {
	case *structpb.Value_ListValue:
		return v.ListValue.GetValues(), nil
	case *structpb.Value_StringValue:
		listValue := structpb.Value{}
		if err = listValue.UnmarshalJSON([]byte(v.StringValue)); err != nil {
			return nil, err
		}
		lv, ok := listValue.GetKind().(*structpb.Value_ListValue)
		if !ok {
			return nil, fmt.Errorf("value of type %T cannot be iterated", listValue.GetKind())
		}
		return lv.ListValue.GetValues(), nil
	default:
		return nil, fmt.Errorf("value of type %T cannot be iterated", v)
	}
}

// ToListValue will convert []*structpb.Value to a *structpb.Value_ListValue
func ToListValue(items []*structpb.Value) *structpb.Value {
	listValue := structpb.Value{}
	listValue.Kind = &structpb.Value_ListValue{
		ListValue: &structpb.ListValue{
			Values: items,
		},
	}
	return &listValue
}

// ResolveParameterOrPipelineChannel resolves a parameter or pipeline channel value using the executor input.
func ResolveParameterOrPipelineChannel(parameterValueOrPipelineChannel string, executorInput *pipelinespec.ExecutorInput) (string, error) {
	isMatch, isPipelineChannel, paramName := common.ParsePipelineParam(parameterValueOrPipelineChannel)
	if isMatch && isPipelineChannel {
		value, ok := executorInput.GetInputs().GetParameterValues()[paramName]
		if !ok {
			return "", fmt.Errorf("pipeline channel %s not found in executorinput", parameterValueOrPipelineChannel)
		}
		return value.GetStringValue(), nil
	}

	return parameterValueOrPipelineChannel, nil
}

func ResolveK8sJSONParameter[k8sResource any](
	opts common.Options,
	parameter *pipelinespec.TaskInputsSpec_InputParameterSpec,
	params []*apiv2.PipelineTask_InputOutputs_IOParameter,
	res *k8sResource,
) error {

	resolvedParam, _, err := ResolveInputParameter(opts, parameter, params)
	if err != nil {
		return fmt.Errorf("failed to resolve k8s parameter: %w", err)
	}
	if resolvedParam == nil || resolvedParam.GetValue() == nil || resolvedParam.GetValue().GetStructValue() == nil {
		return fmt.Errorf("resolved k8s parameter is nil")
	}
	paramJSON, err := resolvedParam.GetValue().GetStructValue().MarshalJSON()
	if err != nil {
		return err
	}
	err = json.Unmarshal(paramJSON, &res)
	if err != nil {
		return fmt.Errorf("failed to unmarshal k8s Resource json "+
			"ensure that k8s Resource json correctly adheres to its respective k8s spec: %w", err)
	}
	return nil
}

// ResolveInputParameterStr is like ResolveInputParameter but returns an error if the resolved value is not a non-empty
// string.
func ResolveInputParameterStr(
	opts common.Options,
	parameter *pipelinespec.TaskInputsSpec_InputParameterSpec,
	params []*apiv2.PipelineTask_InputOutputs_IOParameter) (*structpb.Value, error) {

	val, _, err := ResolveInputParameter(opts, parameter, params)
	if err != nil || val == nil || val.GetValue() == nil {
		return nil, fmt.Errorf("failed to resolve input parameter. Error: %w", err)
	}
	if typedVal, ok := val.GetValue().GetKind().(*structpb.Value_StringValue); ok && typedVal != nil {
		if typedVal.StringValue == "" {
			return nil, fmt.Errorf("resolving input parameter with spec %s. Expected a non-empty string", parameter.String())
		}
	} else {
		return nil, fmt.Errorf(
			"resolving input parameter with spec %s. Expected a string but got: %T",
			parameter.String(),
			val.GetValue().GetKind(),
		)
	}

	return val.GetValue(), nil
}

func findParameterByProducerKeyInList(
	producerKey, producerTaskName string,
	parametersIO []*apiv2.PipelineTask_InputOutputs_IOParameter,
	collectIterations bool,
) (*apiv2.PipelineTask_InputOutputs_IOParameter, error) {
	var parameterIOList []*apiv2.PipelineTask_InputOutputs_IOParameter
	for _, parameterIO := range parametersIO {
		if parameterIO.GetParameterKey() == producerKey {
			parameterIOList = append(parameterIOList, parameterIO)
		}
	}
	if len(parameterIOList) == 0 {
		return nil, fmt.Errorf("parameter with producer key %s not found", producerKey)
	}

	// Leaf tasks mark their own iteration outputs too. Only group outputs
	// represent collections, including DAGs exporting a descendant loop.
	if !collectIterations && len(parameterIOList) > 1 {
		return nil, fmt.Errorf("multiple outputs with producer key %s outside a loop collection", producerKey)
	}
	if collectIterations && (len(parameterIOList) > 1 || parameterIOList[0].GetType() == apiv2.IOType_ITERATOR_OUTPUT) {
		hasCompleteIterationMetadata := true
		for _, parameterIO := range parameterIOList {
			if parameterIO.GetType() != apiv2.IOType_ITERATOR_OUTPUT {
				return nil, fmt.Errorf("encountered a non iterator output that has the same producer key (%s)", producerKey)
			}
			if parameterIO.GetProducer() == nil || parameterIO.GetProducer().Iteration == nil {
				hasCompleteIterationMetadata = false
			}
		}
		if len(parameterIOList) > 1 && hasCompleteIterationMetadata {
			sort.Slice(parameterIOList, func(i, j int) bool {
				return *parameterIOList[i].GetProducer().Iteration <
					*parameterIOList[j].GetProducer().Iteration
			})
		}

		var parameterValues []*structpb.Value
		for index, parameterIO := range parameterIOList {
			if hasCompleteIterationMetadata && index > 0 &&
				*parameterIO.GetProducer().Iteration ==
					*parameterIOList[index-1].GetProducer().Iteration {
				return nil, fmt.Errorf(
					"iterator outputs with producer key %s have duplicate iteration index %d",
					producerKey,
					*parameterIO.GetProducer().Iteration,
				)
			}
			// Support for an iterator over list of parameters is not supported yet.
			parameterValues = append(parameterValues, parameterIO.GetValue())
		}
		ioType := apiv2.IOType_COLLECTED_INPUTS
		newParameterIO := &apiv2.PipelineTask_InputOutputs_IOParameter{
			Value:        ToListValue(parameterValues),
			Type:         ioType,
			ParameterKey: producerKey,
			Producer: &apiv2.IOProducer{
				TaskName: producerTaskName,
			},
		}
		return newParameterIO, nil
	}
	return parameterIOList[0], nil
}
