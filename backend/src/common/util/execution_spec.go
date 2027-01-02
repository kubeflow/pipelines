// Copyright 2022 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package util

import (
	"context"
	"encoding/json"
	"errors"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

type ExecutionType string

const (
	ArgoWorkflow ExecutionType = "Workflow"
	Unknown      ExecutionType = "Unknown"
)

// ExecutionRuntimeRole identifies a logical container role within an execution engine.
type ExecutionRuntimeRole string

const (
	ExecutionRuntimeRoleDriver   ExecutionRuntimeRole = "driver"
	ExecutionRuntimeRoleLauncher ExecutionRuntimeRole = "launcher"
)

var (
	executionType = ArgoWorkflow // an utility var to store current ExecutionType
)

// Represent the value of a Parameter containing
// Name, Default and Value.
type SpecParameter struct {
	Name string
	// TODO: need to revisit `Default` to see if this is needed
	// https://github.com/kubeflow/pipelines/pull/7766#discussion_r905345651
	Default *string
	Value   *string
}

// Represent the Parameter which is a list of SpecParameters
type SpecParameters []SpecParameter

// Getter of the executionType
func CurrentExecutionType() ExecutionType {
	return executionType
}

// Setter of the executionType
func SetExecutionType(newType ExecutionType) {
	executionType = newType
}

// Abstract interface to encapsulate the resource needed by the underlying execution runtime
// e.g. Workflow is for Argo
// Status related information will go to ExecutionStatus interface.
// TODO: add more methods to make ExecutionSpec fully represent Workflow. At the beginning
//
//	phase, gradually add methods and not break the existing functions. Later on,
//	other execution runtime support could be added too.
type ExecutionSpec interface {
	// ExecutionType
	ExecutionType() ExecutionType

	// SetServiceAccount Set the service account to run the ExecutionSpec.
	SetServiceAccount(serviceAccount string)

	// OverrideParameters overrides some of the parameters.
	OverrideParameters(desiredParams map[string]string)

	// SetAnnotationsToAllTemplatesIfKeyNotExist sets annotations on all templates in a Workflow
	// if the annotation key does not exist
	SetAnnotationsToAllTemplatesIfKeyNotExist(key string, value string)

	SetLabels(key string, value string)
	SetAnnotations(key string, value string)

	ReplaceUID(id string) error
	SetPodMetadataLabels(key string, value string)

	// Get ServiceAccountName
	ServiceAccount() string

	// ServiceAccounts returns every service account the execution can use.
	ServiceAccounts(allowCompilerPodSpecPatch bool) ([]string, error)

	// Get ExecutionStatus which can be used to
	// access status related information
	ExecutionStatus() ExecutionStatus

	// Return a SpecParameters which represents all parameters
	// key is the parameter's name and value is the SpecParameter which
	// contains default and value
	SpecParameters() SpecParameters

	// Override the existing SpecParameters which means the
	// whole data structure is replaced with new one
	SetSpecParameters(newParams SpecParameters)

	// SetSpecParameter sets one argument value while preserving other arguments.
	SetSpecParameter(name, value string)

	// Create an ExecutionSpec for retry, also return a list of
	// failed pods in the existing ExecutionSpec
	GenerateRetryExecution() (ExecutionSpec, []string, error)

	// Convert to JSON string
	ToStringForStore() string

	// An opaque value that represents the internal version of this object that can
	// be used by clients to determine when objects have changed.
	Version() string

	SetVersion(version string)

	// Name of the ExecutionSpec
	// having Execution prefix to avoid name conflict with underlying data struct
	ExecutionName() string

	// Set Name of the ExecutionSpec
	SetExecutionName(name string)

	// Namespace of the ExecutionSpec
	// having Execution prefix to avoid name conflict with underlying data struct
	ExecutionNamespace() string

	SetExecutionNamespace(namespace string)

	// UID of the ExecutionSpec
	// having Execution prefix to avoid name conflict with underlying data struct
	ExecutionUID() string

	// Get ObjectMeta
	ExecutionObjectMeta() *metav1.ObjectMeta

	// Get TypeMeta
	ExecutionTypeMeta() *metav1.TypeMeta

	// Get ScheduledWorkflowUUID from OwnerReferences
	ScheduledWorkflowUUIDAsStringOrEmpty() string

	// PersistedFinalState whether the workflow final state has being persisted.
	PersistedFinalState() bool

	// If the ExecutionSpec was terminated and not finished yet
	IsTerminating() bool

	// Get schedule time from label in second
	ScheduledAtInSecOr0() int64

	// Copy the ExecutionSpec, remove ExecutionStatus
	// To prevent collisions, clear name, set GenerateName to first 200 runes of previous name.
	GetExecutionSpec() ExecutionSpec

	// Validate the ExecutionSpec
	Validate(lint, ignoreEntrypoint bool) error

	// Decompress ExecutionSpec. In most case, decompress information in status
	Decompress() error

	// Check if the ExecutionSpec allows retry, return error if not
	CanRetry() error

	// Convert Spec to JSON string for ScheduleWorkflow
	ToStringForSchedule() string

	// Set Labels for ScheduleWorkflow
	SetCannonicalLabels(name string, nextScheduledEpoch int64, index int64)

	// Set OwnerReferences from a ScheduledWorkflow
	SetOwnerReferences(schedule *swfapi.ScheduledWorkflow)

	// UpsertRuntimeConfig adds or replaces runtime config for the given
	// runtime roles using the transport supported by this execution engine.
	UpsertRuntimeConfig(runtimeConfig map[string]string, roles ...ExecutionRuntimeRole) error

	// UpsertRuntimeEnvVars adds or replaces env vars on containers that
	// implement the given runtime roles for this execution engine.
	UpsertRuntimeEnvVars(envVars []corev1.EnvVar, roles ...ExecutionRuntimeRole) error
}

// DecompressExecution passes request cancellation to runtimes that support it
// while preserving the existing ExecutionSpec contract.
func DecompressExecution(ctx context.Context, spec ExecutionSpec) error {
	if decoder, ok := spec.(interface{ DecompressWithContext(context.Context) error }); ok {
		return decoder.DecompressWithContext(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return spec.Decompress()
}

// Convert YAML in bytes into ExecutionSpec instance
func NewExecutionSpec(bytes []byte) (ExecutionSpec, error) {
	if len(bytes) == 0 {
		return nil, NewInvalidInputError("empty input")
	}
	var meta metav1.TypeMeta
	err := yaml.Unmarshal(bytes, &meta)
	if err != nil {
		return nil, NewInvalidInputErrorWithDetails(err, "Failed to unmarshal the inputs")
	}

	switch meta.Kind {
	case string(ArgoWorkflow):
		return NewWorkflowFromBytes(bytes)
	default:
		return nil, NewInvalidInputError("Unknown execution spec")
	}
}

// Convert JSON in bytes into ExecutionSpec instance
// If the data contains the TypeMeta info, then there is no need to
// specify the ExecutionType. Explicitly specify it for now
func NewExecutionSpecJSON(execType ExecutionType, bytes []byte) (ExecutionSpec, error) {
	if len(bytes) == 0 {
		return nil, NewInvalidInputError("empty input")
	}
	switch execType {
	case ArgoWorkflow:
		return NewWorkflowFromBytesJSON(bytes)
	default:
		return nil, NewInvalidInputError("Unknown execution spec")
	}
}

// Construct a ExecutionSpec based on the data struct. Use this to
// leverage the existing Workflow creation for Argo. Need to support
// other runtime when implementation is added.
func NewExecutionSpecFromInterface(execType ExecutionType, obj interface{}) (ExecutionSpec, error) {
	// try and error, try Workflow first, add other type later
	switch execType {
	case ArgoWorkflow:
		return NewWorkflowFromInterface(obj)
	default:
		return nil, NewInternalServerError(
			errors.New("ExecutionType is not supported"), "type:%s", execType)
	}
}

// Unmarshal parameters from JSON encoded string and convert it to
// SpecParameters
func UnmarshalParameters(execType ExecutionType, paramsString string) (SpecParameters, error) {
	switch execType {
	case ArgoWorkflow:
		return UnmarshParametersWorkflow(paramsString)
	default:
		return nil, NewInternalServerError(
			errors.New("ExecutionType is not supported"), "type:%s", execType)
	}
}

// Marshal parameters to JSON encoded string.
// This also checks result is not longer than a limit.
func MarshalParameters(execType ExecutionType, params SpecParameters) (string, error) {
	switch execType {
	case ArgoWorkflow:
		return MarshalParametersWorkflow(params)
	default:
		return "", NewInternalServerError(
			errors.New("ExecutionType is not supported"), "type:%s", execType)
	}
}

// Unmarshal Spec from ScheduleWorkflow to ExecutionSpec. The returned ExecutionSpec
// only contains Spec information, and has empty values for the metadata part.
func ScheduleSpecToExecutionSpec(
	execType ExecutionType, wfr *swfapi.WorkflowResource,
) (ExecutionSpec, error) {
	switch execType {
	case ArgoWorkflow:
		if executionSpecStr, ok := wfr.Spec.(string); ok {
			return NewWorkflowFromScheduleWorkflowSpecBytesJSON([]byte(executionSpecStr))
		}
		// fall back to Argo WorkflowSpec, need to marshal back to json string then unmarshal to
		// argo WorkflowSpec because wfr.Spec is a map at this moment
		raw, err := json.Marshal(wfr.Spec)
		if err != nil {
			return nil, NewInternalServerError(
				errors.New("can't marshal WorkflowResource.Spec"), "err:%v", err)
		}
		var spec workflowapi.WorkflowSpec
		if err := UnmarshalWorkflowJSON(raw, &spec); err != nil {
			return nil, NewInternalServerError(
				errors.New("can't unmarshal WorkflowResource.Spec"), "err:%v", err)
		}
		workflow := &workflowapi.Workflow{
			Spec: spec,
		}
		workflow.APIVersion = "argoproj.io/v1alpha1"
		workflow.Kind = "Workflow"
		return NewWorkflow(workflow), nil
	default:
		return nil, NewInternalServerError(
			errors.New("ExecutionType is not supported"), "type:%s", execType)
	}
}

func GetTerminatePatch(execType ExecutionType) interface{} {
	switch execType {
	case ArgoWorkflow:
		return map[string]interface{}{
			"spec": map[string]interface{}{
				"activeDeadlineSeconds": 0,
			},
		}
	default:
		return nil
	}
}
