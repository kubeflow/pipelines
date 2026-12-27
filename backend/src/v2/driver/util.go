// Copyright 2021-2024 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/resolver"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// ifPresentCondition is the named schema for the IfPresent conditional clause
// embedded in container arguments by the KFP compiler.
type ifPresentCondition struct {
	IfPresent struct {
		InputName string      `json:"InputName"`
		Then      interface{} `json:"Then"`
		Else      interface{} `json:"Else"`
	} `json:"IfPresent"`
}

// inputPipelineChannelPattern define a regex pattern to match the content within single quotes
// example input channel looks like "{{$.inputs.parameters['pipelinechannel--val']}}"
const inputPipelineChannelPattern = `\$.inputs.parameters\['(.+?)'\]`

// fullInputParameterRe matches the complete {{$.inputs.parameters['name']}} placeholder
// including the surrounding braces, for template substitution in container arguments.
var fullInputParameterRe = regexp.MustCompile(`\{\{\$\.inputs\.parameters\['(.+?)']}}`)

func isInputParameterChannel(inputChannel string) bool {
	re := regexp.MustCompile(inputPipelineChannelPattern)
	match := re.FindStringSubmatch(inputChannel)
	return len(match) == 2
}

// isAlreadyExistsErr checks whether the error is a gRPC AlreadyExists error, or whether
// the error message contains "AlreadyExists" or "Duplicate entry" as a fallback.
func isAlreadyExistsErr(err error) bool {
	if s, ok := status.FromError(err); ok && s.Code() == codes.AlreadyExists {
		return true
	}

	// Some callers still wrap duplicate-entry errors, so also check the
	// message string for known markers as a fallback.
	return strings.Contains(err.Error(), "AlreadyExists") || strings.Contains(err.Error(), "Duplicate entry")
}

// extractInputParameterFromChannel takes an inputChannel that adheres to
// inputPipelineChannelPattern and extracts the channel parameter name.
// For example given an input channel of the form "{{$.inputs.parameters['pipelinechannel--val']}}"
// the channel parameter name "pipelinechannel--val" is returned.
func extractInputParameterFromChannel(inputChannel string) (string, error) {
	re := regexp.MustCompile(inputPipelineChannelPattern)
	match := re.FindStringSubmatch(inputChannel)
	if len(match) > 1 {
		return match[1], nil
	}
	return "", fmt.Errorf("failed to extract input parameter from channel: %s", inputChannel)
}

// inputParamConstant convert and return value as a RuntimeValue
func inputParamConstant(value string) *pipelinespec.TaskInputsSpec_InputParameterSpec {
	return &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_RuntimeValue{
			RuntimeValue: &pipelinespec.ValueOrRuntimeParameter{
				Value: &pipelinespec.ValueOrRuntimeParameter_Constant{
					Constant: structpb.NewStringValue(value),
				},
			},
		},
	}
}

// inputParamComponent convert and return value as a ComponentInputParameter
func inputParamComponent(value string) *pipelinespec.TaskInputsSpec_InputParameterSpec {
	return &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ComponentInputParameter{
			ComponentInputParameter: value,
		},
	}
}

// inputParamTaskOutput convert and return producerTask & outputParamKey
// as a TaskOutputParameter.
func inputParamTaskOutput(producerTask, outputParamKey string) *pipelinespec.TaskInputsSpec_InputParameterSpec {
	return &pipelinespec.TaskInputsSpec_InputParameterSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskOutputParameter{
			TaskOutputParameter: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskOutputParameterSpec{
				ProducerTask:       producerTask,
				OutputParameterKey: outputParamKey,
			},
		},
	}
}

// Get iteration items from a structpb.Value.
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
		return listValue.GetListValue().GetValues(), nil
	default:
		return nil, fmt.Errorf("value of type %T cannot be iterated", v)
	}
}

// pbValueToString converts a structpb.Value to its string representation.
// This handles all parameter types including STRING, NUMBER_INTEGER, NUMBER_DOUBLE, and BOOLEAN,
// unlike GetStringValue() which returns an empty string for non-string types.
// LIST and STRUCT values are serialized as JSON for parity with the launcher's
// placeholder substitution behavior.
func pbValueToString(v *structpb.Value) string {
	switch v.GetKind().(type) {
	case *structpb.Value_StringValue:
		return v.GetStringValue()
	case *structpb.Value_NumberValue:
		n := v.GetNumberValue()
		if n == float64(int64(n)) {
			return fmt.Sprintf("%d", int64(n))
		}
		return fmt.Sprintf("%g", n)
	case *structpb.Value_BoolValue:
		if v.GetBoolValue() {
			return "true"
		}
		return "false"
	case *structpb.Value_NullValue:
		return ""
	default:
		b, err := json.Marshal(v.AsInterface())
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// resolveSinglePlaceholder resolves a single matched {{$.inputs.parameters['name']}}
// placeholder to its string value from executorInput.
func resolveSinglePlaceholder(match string, executorInput *pipelinespec.ExecutorInput) (string, error) {
	submatch := fullInputParameterRe.FindStringSubmatch(match)
	if len(submatch) < 2 {
		return "", fmt.Errorf("failed to extract parameter name from: %s", match)
	}
	paramName := submatch[1]
	val, ok := executorInput.GetInputs().GetParameterValues()[paramName]
	if !ok {
		return "", fmt.Errorf("parameter %q not found in executor input", paramName)
	}
	return pbValueToString(val), nil
}

// resolveInputParameterPlaceholders replaces every
// {{$.inputs.parameters['name']}} placeholder in arg with its resolved value.
func resolveInputParameterPlaceholders(arg string, executorInput *pipelinespec.ExecutorInput) (string, error) {
	if !fullInputParameterRe.MatchString(arg) {
		return arg, nil
	}
	var resolveErr error
	result := fullInputParameterRe.ReplaceAllStringFunc(arg, func(match string) string {
		if resolveErr != nil {
			return match
		}
		resolved, err := resolveSinglePlaceholder(match, executorInput)
		if err != nil {
			resolveErr = err
			return match
		}
		return resolved
	})
	if resolveErr != nil {
		return "", resolveErr
	}
	return result, nil
}

func isConditionClause(arg string) bool {
	return strings.HasPrefix(strings.TrimSpace(arg), `{"IfPresent":`)
}

func isConcatClause(arg string) bool {
	return strings.HasPrefix(strings.TrimSpace(arg), `{"Concat":`)
}

func isInputPresent(inputName string, executorInput *pipelinespec.ExecutorInput) bool {
	if value, ok := executorInput.GetInputs().GetParameterValues()[inputName]; ok {
		if value == nil {
			return false
		}
		_, isNull := value.GetKind().(*structpb.Value_NullValue)
		return !isNull
	}

	artifacts, ok := executorInput.GetInputs().GetArtifacts()[inputName]
	return ok && len(artifacts.GetArtifacts()) > 0
}

func resolveCommandLineValue(value any, executorInput *pipelinespec.ExecutorInput) ([]string, error) {
	switch typedValue := value.(type) {
	case nil:
		return nil, nil
	case string:
		resolvedArg, err := resolveInputParameterPlaceholders(typedValue, executorInput)
		if err != nil {
			return nil, err
		}
		return []string{resolvedArg}, nil
	case []any:
		var resolved []string
		for _, item := range typedValue {
			resolvedItem, err := resolveCommandLineValue(item, executorInput)
			if err != nil {
				return nil, err
			}
			resolved = append(resolved, resolvedItem...)
		}
		return resolved, nil
	case map[string]any:
		if concat, ok := typedValue["Concat"]; ok {
			resolved, err := resolveCommandLineValue(concat, executorInput)
			if err != nil {
				return nil, err
			}
			return []string{strings.Join(resolved, "")}, nil
		}

		ifPresentValue, ok := typedValue["IfPresent"]
		if !ok {
			return nil, fmt.Errorf("unexpected structured command-line value")
		}
		ifPresent, ok := ifPresentValue.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("unexpected IfPresent value type: %T", ifPresentValue)
		}
		inputName, ok := ifPresent["InputName"].(string)
		if !ok || inputName == "" {
			return nil, fmt.Errorf("IfPresent InputName must be a non-empty string")
		}
		if isInputPresent(inputName, executorInput) {
			return resolveCommandLineValue(ifPresent["Then"], executorInput)
		}
		return resolveCommandLineValue(ifPresent["Else"], executorInput)
	default:
		return nil, fmt.Errorf("unexpected command-line value type: %T", value)
	}
}

func resolveCondition(arg string, executorInput *pipelinespec.ExecutorInput) ([]string, error) {
	var ifPresent ifPresentCondition
	if err := json.Unmarshal([]byte(arg), &ifPresent); err != nil {
		return nil, fmt.Errorf("failed to parse IfPresent JSON: %w", err)
	}

	var values interface{}
	if isInputPresent(ifPresent.IfPresent.InputName, executorInput) {
		values = ifPresent.IfPresent.Then
	} else {
		values = ifPresent.IfPresent.Else
	}
	return resolveCommandLineValue(values, executorInput)
}

// resolveConcat parses the JSON before substituting input parameters, so
// parameter values containing quotes cannot break the structure.
func resolveConcat(arg string, executorInput *pipelinespec.ExecutorInput) ([]string, error) {
	var concat map[string]any
	if err := json.Unmarshal([]byte(arg), &concat); err != nil {
		return nil, fmt.Errorf("failed to parse Concat JSON: %w", err)
	}
	return resolveCommandLineValue(concat, executorInput)
}

func resolveContainerArgs(args []string, executorInput *pipelinespec.ExecutorInput) ([]string, error) {
	var resolvedArgs []string
	for _, arg := range args {
		if isConditionClause(arg) {
			resolved, err := resolveCondition(arg, executorInput)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve condition: %w", err)
			}
			resolvedArgs = append(resolvedArgs, resolved...)
			continue
		}
		if isConcatClause(arg) {
			resolved, err := resolveConcat(arg, executorInput)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve concat: %w", err)
			}
			resolvedArgs = append(resolvedArgs, resolved...)
			continue
		}

		if strings.Contains(arg, "$.outputs") {
			resolvedArgs = append(resolvedArgs, arg)
			continue
		}
		resolvedArg, err := resolveInputParameterPlaceholders(arg, executorInput)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve input parameters: %w", err)
		}
		resolvedArgs = append(resolvedArgs, resolvedArg)
	}
	return resolvedArgs, nil
}

// validateRootDAG contains validation for root DAG driver options.
func validateRootDAG(opts common.Options) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("invalid root DAG driver args: %w", err)
		}
	}()
	if opts.PipelineName == "" {
		return fmt.Errorf("pipeline name is required")
	}
	if opts.Run.GetRunId() == "" {
		return fmt.Errorf("KFP run ID is required")
	}
	if opts.Component == nil {
		return fmt.Errorf("component spec is required")
	}
	if opts.RuntimeConfig == nil {
		return fmt.Errorf("runtime config is required")
	}
	if opts.Namespace == "" {
		return fmt.Errorf("namespace is required")
	}
	if opts.Task != nil && opts.Task.GetTaskInfo().GetName() != "" {
		return fmt.Errorf("task spec is unnecessary")
	}
	if opts.ParentTask != nil && opts.ParentTask.GetTaskId() == "" {
		return fmt.Errorf("parent task is required")
	}
	if opts.Container != nil {
		return fmt.Errorf("container spec is unnecessary")
	}
	if opts.IterationIndex >= 0 {
		return fmt.Errorf("iteration index is unnecessary")
	}
	return nil
}

// validateDAG validates non-root DAG options.
func validateDAG(opts common.Options) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("invalid DAG driver args: %w", err)
		}
	}()
	if opts.Container != nil {
		return fmt.Errorf("container spec is unnecessary")
	}
	return validateNonRoot(opts)
}

func validateNonRoot(opts common.Options) error {
	if opts.PipelineName == "" {
		return fmt.Errorf("pipeline name is required")
	}
	if opts.Run.GetRunId() == "" {
		return fmt.Errorf("KFP run ID is required")
	}
	if opts.Component == nil {
		return fmt.Errorf("component spec is required")
	}
	if opts.Task == nil {
		return fmt.Errorf("task spec is required")
	}
	if opts.Task.GetTaskInfo().GetName() == "" {
		return fmt.Errorf("task spec is required")
	}
	if opts.RuntimeConfig != nil {
		return fmt.Errorf("runtime config is unnecessary")
	}
	if opts.ParentTask != nil && opts.ParentTask.GetTaskId() == "" {
		return fmt.Errorf("parent task is required")
	}
	if opts.ParentTask.GetScopePath() == "" {
		return fmt.Errorf("parent task scope path is required for DAG")
	}
	return nil
}

// handleInputTaskParametersCreation creates a new PipelineTask_InputOutputs_IOParameter
// for each parameter in the executor input.
func handleInputTaskParametersCreation(
	parameterMetadata []resolver.ParameterMetadata,
	task *apiV2.PipelineTask,
) (*apiV2.PipelineTask, error) {
	if task == nil {
		return nil, fmt.Errorf("task is nil")
	}
	if task.Inputs == nil {
		task.Inputs = &apiV2.PipelineTask_InputOutputs{
			Parameters: []*apiV2.PipelineTask_InputOutputs_IOParameter{},
		}
	} else if task.Inputs.Parameters == nil {
		task.Inputs.Parameters = []*apiV2.PipelineTask_InputOutputs_IOParameter{}
	}

	for _, pm := range parameterMetadata {
		task.Inputs.Parameters = append(task.Inputs.Parameters, pm.ParameterIO)
	}
	return task, nil
}

// updateTaskAttemptLocalFieldsAfterCreate re-applies attempt-local fields that
// CreateTask may drop when it returns an existing logical-identity row (retries
// and duplicate delivery). Mirrors the cache-hit UpdateTask path for pods,
// inputs, fingerprint, state, end time, and plugin status metadata.
func updateTaskAttemptLocalFieldsAfterCreate(
	ctx context.Context,
	kfpAPI kfpapi.API,
	createdTask *apiV2.PipelineTask,
	attemptTask *apiV2.PipelineTask,
) (*apiV2.PipelineTask, error) {
	if createdTask == nil || attemptTask == nil {
		return nil, fmt.Errorf("created task and attempt task are required")
	}
	createdTask.Pods = attemptTask.GetPods()
	createdTask.Inputs = attemptTask.GetInputs()
	createdTask.Outputs = attemptTask.GetOutputs()
	createdTask.CacheFingerprint = attemptTask.GetCacheFingerprint()
	createdTask.State = attemptTask.GetState()
	createdTask.EndTime = attemptTask.GetEndTime()
	createdTask.StatusMetadata = attemptTask.GetStatusMetadata()
	updatedTask, err := kfpAPI.UpdateTask(ctx, &apiV2.UpdateTaskRequest{
		TaskId: createdTask.GetTaskId(),
		Task:   createdTask,
		RunId:  createdTask.GetRunId(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to update attempt-local task fields after create: %w", err)
	}
	return updatedTask, nil
}

// driverRegistrationAttempts and driverRegistrationBackoff bound the retries of a driver attempt
// registration.
var (
	driverRegistrationAttempts = 3
	driverRegistrationBackoff  = 200 * time.Millisecond
)

// registerDriverAttempt records the driver attempt as RUNNING with its pods. Retry fencing rejects
// a terminal update that does not follow a registration, so a transient failure is retried a few
// times before the error is returned.
func registerDriverAttempt(
	ctx context.Context,
	kfpAPI kfpapi.API,
	task *apiV2.PipelineTask,
	pods []*apiV2.PipelineTask_TaskPod,
) (*apiV2.PipelineTask, error) {
	var lastErr error
	for attempt := 0; attempt < driverRegistrationAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("failed to register driver attempt for task %s: %w", task.GetName(), ctx.Err())
			case <-time.After(time.Duration(attempt) * driverRegistrationBackoff):
			}
		}
		registered, err := updateTaskAttemptLocalFieldsAfterCreate(ctx, kfpAPI, task, &apiV2.PipelineTask{
			Pods:  pods,
			State: apiV2.PipelineTask_RUNNING,
		})
		if err == nil {
			return registered, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("failed to register driver attempt for task %s: %w", task.GetName(), lastErr)
}

// handleInputTaskArtifactsCreation creates a new ArtifactTask for each input artifact.
// The artifactsTasks are created as input artifacts. This allows KFP backend to
// list input artifacts for this task. Parameters do not require this additional overhead
// because parameters are stored in the task itself.
func handleInputTaskArtifactsCreation(
	ctx context.Context,
	opts common.Options,
	artifactMetadata []resolver.ArtifactMetadata,
	task *apiV2.PipelineTask,
	kfpAPI kfpapi.API,
) error {
	var artifactTasks []*apiV2.ArtifactTask
	for _, am := range artifactMetadata {
		for index, artifact := range am.ArtifactIO.Artifacts {
			if artifact.ArtifactId == "" {
				return fmt.Errorf("artifact id is required")
			}
			producer := am.ArtifactIO.Producer
			if index < len(am.ArtifactProducers) {
				producer = am.ArtifactProducers[index]
			}
			artifactTasks = append(artifactTasks, &apiV2.ArtifactTask{
				ArtifactId: artifact.ArtifactId,
				RunId:      opts.Run.GetRunId(),
				TaskId:     task.TaskId,
				Type:       am.ArtifactIO.Type,
				Producer:   producer,
				Key:        am.ArtifactIO.ArtifactKey,
			})
		}
	}
	return createArtifactTasksWithRetryReconciliation(ctx, opts.Run.GetRunId(), artifactTasks, kfpAPI)
}

// createArtifactTasksWithRetryReconciliation keeps driver-side relationship
// writes idempotent when Argo replays a driver for the same logical task.
func createArtifactTasksWithRetryReconciliation(
	ctx context.Context,
	runID string,
	artifactTasks []*apiV2.ArtifactTask,
	kfpAPI kfpapi.API,
) error {
	if len(artifactTasks) == 0 {
		return nil
	}
	batchUpdater := component.NewBatchUpdater()
	for _, artifactTask := range artifactTasks {
		batchUpdater.QueueArtifactTask(artifactTask)
	}
	if err := batchUpdater.OmitArtifactTasksAlreadyPresentOnTasks(ctx, kfpAPI, runID); err != nil {
		return err
	}
	return batchUpdater.Flush(ctx, kfpAPI)
}

func parameterValuesToInterfaces(parameterValues map[string]*structpb.Value) map[string]interface{} {
	if len(parameterValues) == 0 {
		return nil
	}
	values := make(map[string]interface{}, len(parameterValues))
	for key, value := range parameterValues {
		if value == nil {
			continue
		}
		values[key] = value.AsInterface()
	}
	return values
}

// scalarMetricsFromTaskOutputs extracts numeric metric values from task API
// outputs (including NumberValue-backed Metric artifacts from cache hits).
func scalarMetricsFromTaskOutputs(outputs *apiV2.PipelineTask_InputOutputs) map[string]float64 {
	if outputs == nil {
		return nil
	}
	metrics := make(map[string]float64)
	for _, artifactList := range outputs.GetArtifacts() {
		for _, artifact := range artifactList.GetArtifacts() {
			if artifact == nil || artifact.GetType() != apiV2.Artifact_Metric {
				continue
			}
			if artifact.NumberValue != nil && artifact.GetName() != "" {
				metrics[artifact.GetName()] = *artifact.NumberValue
			}
			for key, value := range artifact.GetMetadata() {
				numberValue, ok := value.Kind.(*structpb.Value_NumberValue)
				if !ok {
					continue
				}
				metrics[key] = numberValue.NumberValue
			}
		}
	}
	if len(metrics) == 0 {
		return nil
	}
	return metrics
}
