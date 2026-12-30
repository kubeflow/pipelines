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

// Package runtime defines the boundary between the KFP runtime and the backends
// that execute workloads.
//
// The runtime interprets the pipeline. Plugins run one resolved task at a time
// and never see the run, the DAG or a database.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"google.golang.org/protobuf/types/known/structpb"
)

// ExecutorCapabilities declares supported features. All default to unsupported.
type ExecutorCapabilities struct {
	// RecoverLostTasks means the plugin implements LostTaskRecoverer.
	RecoverLostTasks bool
	// SupportsLeaseTakeover guarantees that attempts transfer safely between
	// workers, even with a late submission. It requires RecoverLostTasks.
	SupportsLeaseTakeover bool
	// SupportsMultiUser means tenants are isolated. It does not replace KFP
	// authorization.
	SupportsMultiUser bool
	// SupportsContainers means tasks run inside their container image.
	SupportsContainers bool
	// SupportsKubernetes means Kubernetes-specific task settings are honored.
	SupportsKubernetes bool
	// SupportsResourceLimits means CPU and memory limits are enforced.
	SupportsResourceLimits bool
	// SupportedWorkspaceProvisioners lists compatible provisioner types. Empty
	// means no workspace support.
	SupportedWorkspaceProvisioners []string
}

// Validate reports inconsistent capability declarations.
func (c ExecutorCapabilities) Validate() error {
	if c.SupportsLeaseTakeover && !c.RecoverLostTasks {
		return errors.New("SupportsLeaseTakeover requires RecoverLostTasks; declare both or neither")
	}
	return nil
}

// ExecutorCapacity limits concurrent attempts per worker. A slot is held until
// termination is confirmed.
type ExecutorCapacity struct {
	// MaxActiveTasks is nil for unlimited capacity.
	MaxActiveTasks *int
}

// Validate reports a capacity that could never admit a task.
func (c ExecutorCapacity) Validate() error {
	if c.MaxActiveTasks != nil && *c.MaxActiveTasks <= 0 {
		return fmt.Errorf("MaxActiveTasks is %d; specify a positive value or omit it for unlimited capacity", *c.MaxActiveTasks)
	}
	return nil
}

// TaskAttemptIdentity identifies one attempt of a task. Each loop iteration is
// a task of its own.
type TaskAttemptIdentity struct {
	RunID     string
	TaskID    string
	AttemptID string
}

// Validate reports an identity that cannot locate an attempt.
func (i TaskAttemptIdentity) Validate() error {
	if i.RunID == "" || i.TaskID == "" || i.AttemptID == "" {
		return fmt.Errorf("attempt identity %+v is incomplete; set the run, task and attempt IDs", i)
	}
	return nil
}

// TaskExecutionRequest is the resolved work of one attempt. It carries
// credential references, never secrets.
type TaskExecutionRequest struct {
	Identity TaskAttemptIdentity
	// Container is the component's image and command. An executor that runs
	// host processes ignores the image.
	Container            *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
	ExecutorInput        *pipelinespec.ExecutorInput
	OutputParameterTypes map[string]pipelinespec.ParameterType_ParameterTypeEnum
	// Workspace is set only for tasks that use the pipeline run workspace.
	Workspace *WorkspaceAttachment
}

// Validate reports a request that no executor could run.
func (r TaskExecutionRequest) Validate() error {
	if err := r.Identity.Validate(); err != nil {
		return err
	}
	if r.Container == nil {
		return errors.New("a task execution request has no workload; set Container")
	}
	return nil
}

// ExecutionReference locates a workload. Data is versioned, owned by Executor
// and stored verbatim.
type ExecutionReference struct {
	Executor string
	Version  int
	Identity TaskAttemptIdentity
	Data     json.RawMessage
}

// ExecutionTarget says where a workspace must be accessible. Data is owned by
// the executor.
type ExecutionTarget struct {
	Executor string
	Version  int
	Data     json.RawMessage
}

// WorkspaceRequest asks for the shared storage of one pipeline run.
type WorkspaceRequest struct {
	// RunID identifies the workspace: provisioning twice must return the same
	// one.
	RunID string
}

// WorkspaceReference identifies a provisioned workspace. Data is owned by
// Provisioner.
type WorkspaceReference struct {
	Provisioner string
	Version     int
	Data        json.RawMessage
}

// WorkspaceAttachment is how a target reaches a workspace, such as a bind
// mount.
type WorkspaceAttachment struct {
	Provisioner string
	Version     int
	Data        json.RawMessage
}

// FailureCondition classifies failures. The runtime acts on it, never on
// message text.
type FailureCondition string

const (
	// UserWorkloadFailure is a nonzero exit of the user's program. The retry
	// policy applies.
	UserWorkloadFailure FailureCondition = "UserWorkloadFailure"
	// InvalidDeclaredOutput means success without a usable declared output. The
	// retry policy applies.
	InvalidDeclaredOutput FailureCondition = "InvalidDeclaredOutput"
	// RetryableInfrastructureFailure covers setup, staging and backend errors.
	// The retry policy and infrastructure backoff apply.
	RetryableInfrastructureFailure FailureCondition = "RetryableInfrastructureFailure"
	// FatalInfrastructureFailure is never retried automatically, for example
	// when publishing fails after the computation succeeded.
	FatalInfrastructureFailure FailureCondition = "FatalInfrastructureFailure"
	// ObservationError means the outcome is unknown. The runtime reconciles and
	// does not resubmit.
	ObservationError FailureCondition = "ObservationError"
	// UncertainSubmission means a workload may exist. The runtime reconciles
	// and does not resubmit.
	UncertainSubmission FailureCondition = "UncertainSubmission"
	// ExecutionCleanupError means resources were not released. The runtime
	// retries the cleanup, not the task.
	ExecutionCleanupError FailureCondition = "ExecutionCleanupError"
	// StaleAttemptReport names an attempt that is no longer current, and is
	// rejected.
	StaleAttemptReport FailureCondition = "StaleAttemptReport"
)

// Terminal reports whether the condition is a known outcome.
func (c FailureCondition) Terminal() bool {
	switch c {
	case UserWorkloadFailure, InvalidDeclaredOutput, RetryableInfrastructureFailure, FatalInfrastructureFailure:
		return true
	default:
		return false
	}
}

// ExecutionError is a plugin error with a condition. Plain errors count as
// ObservationError.
type ExecutionError struct {
	Condition FailureCondition
	Err       error
}

func (e *ExecutionError) Error() string {
	return fmt.Sprintf("%s: %v", e.Condition, e.Err)
}

func (e *ExecutionError) Unwrap() error {
	return e.Err
}

// ConditionOf returns err's failure condition, by default ObservationError.
func ConditionOf(err error) FailureCondition {
	var executionError *ExecutionError
	if errors.As(err, &executionError) {
		return executionError.Condition
	}
	return ObservationError
}

// TaskFailure describes a terminal failure of one attempt.
type TaskFailure struct {
	// Condition is one of the terminal failure conditions.
	Condition FailureCondition
	// Message is a diagnostic for the user, without sensitive data.
	Message string
}

// TaskExecutionResult is an attempt's final result. Success requires every
// declared output to be published.
type TaskExecutionResult struct {
	// Failure is nil on success.
	Failure *TaskFailure
	// OutputParameters holds the produced parameter values by output name.
	OutputParameters map[string]*structpb.Value
	// OutputArtifacts maps output names to published artifacts.
	OutputArtifacts map[string]*pipelinespec.ArtifactList
}

// Validate reports a result the runtime cannot act on.
func (r TaskExecutionResult) Validate() error {
	if r.Failure != nil && !r.Failure.Condition.Terminal() {
		return fmt.Errorf("task result carries non-terminal condition %q; return it as an ExecutionError instead", r.Failure.Condition)
	}
	return nil
}

// TerminationState reports what is known about a canceled workload.
type TerminationState string

const (
	// TerminationConfirmed releases the attempt's execution capacity.
	TerminationConfirmed TerminationState = "Confirmed"
	// TerminationPending means the workload has not stopped yet.
	TerminationPending TerminationState = "Pending"
	// TerminationUnknown means the backend could not report the outcome.
	TerminationUnknown TerminationState = "Unknown"
)

// CancellationResult reports the outcome of a cancellation request.
type CancellationResult struct {
	State TerminationState
	// NeverRan means the workload was removed before starting: it has no log or
	// outputs.
	NeverRan bool
}

// RecoveryState reports what recovery found for an attempt.
type RecoveryState string

const (
	// RecoveryRunning means the workload exists; wait on
	// RecoveryResult.Reference.
	RecoveryRunning RecoveryState = "Running"
	// RecoveryCompleted means the workload finished with RecoveryResult.Result.
	RecoveryCompleted RecoveryState = "Completed"
	// RecoveryStopped means the workload is confirmed gone without a result, so
	// a retry is safe.
	RecoveryStopped RecoveryState = "Stopped"
	// RecoveryUnknown never authorizes a replacement.
	RecoveryUnknown RecoveryState = "Unknown"
)

// RecoveryResult is what LostTaskRecoverer found for an attempt.
type RecoveryResult struct {
	State     RecoveryState
	Reference *ExecutionReference
	Result    *TaskExecutionResult
}

// ExecutionLogSource provides an attempt's stdout and stderr.
type ExecutionLogSource interface {
	Identity() TaskAttemptIdentity
	// Stream copies the log. With follow it continues until the workload ends
	// or ctx is canceled.
	Stream(ctx context.Context, follow bool, destination io.Writer) error
}

// WorkloadExecutorPlugin manages workloads. Implementations must be safe for
// concurrent use.
type WorkloadExecutorPlugin interface {
	// Type is the stable name recorded on runs that use this executor.
	Type() string
	Capabilities() ExecutorCapabilities
	Capacity() ExecutorCapacity
	// CheckRequirements validates the installation and backend access.
	CheckRequirements(ctx context.Context) error
	Start(ctx context.Context) error
	// Shutdown stops accepting submissions. It does not stop workloads.
	Shutdown(ctx context.Context) error
	// Submit launches the attempt. It is idempotent: the same attempt returns
	// the existing workload's reference.
	Submit(ctx context.Context, request TaskExecutionRequest) (ExecutionReference, error)
	// Wait blocks until the attempt has a result. Canceling ctx does not stop
	// the workload.
	Wait(ctx context.Context, reference ExecutionReference) (TaskExecutionResult, error)
	// Cancel requests termination and is idempotent. Outputs and logs are kept.
	Cancel(ctx context.Context, reference ExecutionReference) (CancellationResult, error)
	Logs(ctx context.Context, reference ExecutionReference) (ExecutionLogSource, error)
	// Cleanup releases backend resources and is idempotent. It is called once
	// results and logs are retained, and never touches workspaces.
	Cleanup(ctx context.Context, reference ExecutionReference) error
}

// LostTaskRecoverer finds existing attempts. Required with RecoverLostTasks.
type LostTaskRecoverer interface {
	// Recover finds the attempt by identity. reference is nil if none was
	// recorded.
	Recover(ctx context.Context, identity TaskAttemptIdentity, reference *ExecutionReference) (RecoveryResult, error)
}

// WorkloadLocator finds a workload without acting on it. Recover may complete
// an interrupted launch, which is wrong for a workload about to be stopped.
// Results are read like Recover's.
type WorkloadLocator interface {
	Locate(ctx context.Context, identity TaskAttemptIdentity, reference *ExecutionReference) (RecoveryResult, error)
}

// ExecutionEnvironmentDescriber is for executors whose environment is not
// determined by their type or the task, such as the host's Python. The
// description is part of the cache fingerprint.
type ExecutionEnvironmentDescriber interface {
	// ExecutionEnvironment must be stable across restarts. It is called after
	// Start; "" means nothing to distinguish.
	ExecutionEnvironment() string
}

// WorkspaceProvisionerPlugin manages shared run storage. Provision and Cleanup
// must be idempotent, even after a crash before the reference was recorded.
type WorkspaceProvisionerPlugin interface {
	// Type is the stable name recorded on runs that use this provisioner.
	Type() string
	Provision(ctx context.Context, request WorkspaceRequest) (WorkspaceReference, error)
	ResolveAttachment(ctx context.Context, reference WorkspaceReference, target ExecutionTarget) (WorkspaceAttachment, error)
	Cleanup(ctx context.Context, reference WorkspaceReference) error
}
