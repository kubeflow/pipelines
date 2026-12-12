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

// Package runtime defines the boundary between the KFP-owned pipeline runtime
// and the backends that execute its workloads (KEP-15214).
//
// The runtime interprets the pipeline: dependencies, conditions, loops,
// caching, retries and run completion. Plugins run one resolved task at a
// time and never see the run, the DAG, upstream tasks or a database client.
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

// ExecutorCapabilities declares supported execution features and recovery
// guarantees. Every field defaults to unsupported.
type ExecutorCapabilities struct {
	// RecoverLostTasks means the plugin implements LostTaskRecoverer.
	RecoverLostTasks bool
	// SupportsLeaseTakeover additionally guarantees that in-flight attempts
	// transfer safely between workers, including a submission that arrives
	// after the attempt was declared stopped. It requires RecoverLostTasks.
	SupportsLeaseTakeover bool
	// SupportsMultiUser must be set explicitly by an executor that isolates
	// tenants. It does not replace KFP authorization.
	SupportsMultiUser bool
	// SupportsContainers means tasks run inside their container image.
	SupportsContainers bool
	// SupportsKubernetes means Kubernetes-specific task settings are honored.
	SupportsKubernetes bool
	// SupportsResourceLimits means a task's CPU and memory limits are
	// enforced on its workload.
	SupportsResourceLimits bool
	// SupportedWorkspaceProvisioners lists compatible provisioners by Type.
	// Empty means the executor does not support pipeline run workspaces.
	SupportedWorkspaceProvisioners []string
}

// Validate reports inconsistent capability declarations.
func (c ExecutorCapabilities) Validate() error {
	if c.SupportsLeaseTakeover && !c.RecoverLostTasks {
		return errors.New("SupportsLeaseTakeover requires RecoverLostTasks; declare both or neither")
	}
	return nil
}

// ExecutorCapacity limits concurrent active attempts of one executor instance
// in one worker. A slot is held from submission until workload termination is
// confirmed, including during cancellation.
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

// TaskAttemptIdentity identifies one attempt of a task instance. Each loop
// iteration is its own task; a retry keeps the task and gets a new attempt.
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

// ProcessSpec describes a host process without requiring a container image.
type ProcessSpec struct {
	Command   []string
	Args      []string
	Env       map[string]string
	Resources *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec
}

// TaskExecutionRequest is the resolved work for one attempt. It is immutable
// within the attempt and carries credential references, never secrets.
type TaskExecutionRequest struct {
	Identity TaskAttemptIdentity
	// Exactly one of Process and Container is set.
	Process              *ProcessSpec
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
	if (r.Process == nil) == (r.Container == nil) {
		return errors.New("a task execution request must set exactly one of Process and Container")
	}
	return nil
}

// ExecutionReference locates an attempt's workload. Data is versioned and
// owned by the executor named in Executor; the runtime stores it verbatim.
type ExecutionReference struct {
	Executor string
	Version  int
	Identity TaskAttemptIdentity
	Data     json.RawMessage
}

// ExecutionTarget describes where a provisioner must make a workspace
// accessible. Data is versioned and owned by the executor.
type ExecutionTarget struct {
	Executor string
	Version  int
	Data     json.RawMessage
}

// WorkspaceRequest asks for the shared storage of one pipeline run.
type WorkspaceRequest struct {
	// RunID is the stable workspace identity: provisioning it twice must
	// return the same workspace.
	RunID string
	// Spec is the pipeline's workspace configuration.
	Spec *pipelinespec.WorkspaceConfig
}

// WorkspaceReference is the durable identity of a provisioned workspace. Data
// is versioned and owned by the provisioner named in Provisioner.
type WorkspaceReference struct {
	Provisioner string
	Version     int
	Data        json.RawMessage
}

// WorkspaceAttachment carries what an execution target needs to access a
// workspace, such as a directory or bind mount.
type WorkspaceAttachment struct {
	Provisioner string
	Version     int
	Data        json.RawMessage
}

// FailureCondition classifies why an executor could not report success. The
// runtime selects its handling from the condition, never from message text.
type FailureCondition string

const (
	// UserWorkloadFailure is a nonzero exit of the user's program. The task
	// retry policy applies.
	UserWorkloadFailure FailureCondition = "UserWorkloadFailure"
	// InvalidDeclaredOutput means the program exited successfully without a
	// usable declared output. The task retry policy applies.
	InvalidDeclaredOutput FailureCondition = "InvalidDeclaredOutput"
	// RetryableInfrastructureFailure covers environment setup, input staging
	// and backend errors. The task retry policy and infrastructure backoff
	// apply.
	RetryableInfrastructureFailure FailureCondition = "RetryableInfrastructureFailure"
	// FatalInfrastructureFailure must not be retried automatically under any
	// policy, for example exhausted output publication after the computation
	// succeeded. Only a user-requested run retry may repeat the task.
	FatalInfrastructureFailure FailureCondition = "FatalInfrastructureFailure"
	// ObservationError means the outcome is unknown because the backend could
	// not be reached. The runtime reconciles; it does not resubmit.
	ObservationError FailureCondition = "ObservationError"
	// UncertainSubmission means Submit may or may not have created a workload.
	// The runtime reconciles; it does not resubmit.
	UncertainSubmission FailureCondition = "UncertainSubmission"
	// ExecutionCleanupError means retained backend resources could not be
	// released. The runtime keeps the reference and retries cleanup, not the
	// task.
	ExecutionCleanupError FailureCondition = "ExecutionCleanupError"
	// StaleAttemptReport means a report named an attempt that is no longer
	// current. It is rejected without creating a new attempt.
	StaleAttemptReport FailureCondition = "StaleAttemptReport"
)

// Terminal reports whether the condition is a known task outcome rather than
// an inability to establish one.
func (c FailureCondition) Terminal() bool {
	switch c {
	case UserWorkloadFailure, InvalidDeclaredOutput, RetryableInfrastructureFailure, FatalInfrastructureFailure:
		return true
	default:
		return false
	}
}

// ExecutionError is returned by plugin methods that could not establish an
// outcome or complete an operation. A plain error from a plugin method is
// treated as an ObservationError.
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

// ConditionOf returns the failure condition carried by err, or
// ObservationError when err does not carry one.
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

// TaskExecutionResult is the terminal result of one attempt. Success requires
// every declared output to be durably published.
type TaskExecutionResult struct {
	// Failure is nil on success.
	Failure *TaskFailure
	// OutputParameters holds the produced parameter values by output name.
	OutputParameters map[string]*structpb.Value
	// OutputArtifacts holds durable references to published artifacts by
	// output name.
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
	// TerminationPending means the backend accepted the request and the
	// workload has not stopped yet.
	TerminationPending TerminationState = "Pending"
	// TerminationUnknown means the backend could not report the outcome.
	TerminationUnknown TerminationState = "Unknown"
)

// CancellationResult reports the outcome of a cancellation request.
type CancellationResult struct {
	State TerminationState
	// NeverRan reports that the workload had been created and not started,
	// and was removed so that it never runs. It has no log and no outputs,
	// and nothing of it is left on the backend to ask for them.
	NeverRan bool
}

// RecoveryState reports what recovery found for an attempt.
type RecoveryState string

const (
	// RecoveryRunning means the workload exists; the runtime waits on
	// RecoveryResult.Reference.
	RecoveryRunning RecoveryState = "Running"
	// RecoveryCompleted means the workload finished with a durable result,
	// returned in RecoveryResult.Result.
	RecoveryCompleted RecoveryState = "Completed"
	// RecoveryStopped means the workload is confirmed absent or stopped
	// without a result; the runtime may retry according to policy.
	RecoveryStopped RecoveryState = "Stopped"
	// RecoveryUnknown leaves the attempt unresolved. It never authorizes a
	// replacement execution.
	RecoveryUnknown RecoveryState = "Unknown"
)

// RecoveryResult is what LostTaskRecoverer found for an attempt.
type RecoveryResult struct {
	State     RecoveryState
	Reference *ExecutionReference
	Result    *TaskExecutionResult
}

// ExecutionLogSource provides the stdout and stderr of one attempt, live or
// retained.
type ExecutionLogSource interface {
	Identity() TaskAttemptIdentity
	// Stream copies the log to destination. With follow it continues until
	// the workload ends or ctx is canceled.
	Stream(ctx context.Context, follow bool, destination io.Writer) error
}

// WorkloadExecutorPlugin manages workloads without interpreting pipeline
// control flow. Implementations must be safe for concurrent use.
type WorkloadExecutorPlugin interface {
	// Type is the stable name recorded on runs that use this executor.
	Type() string
	Capabilities() ExecutorCapabilities
	Capacity() ExecutorCapacity
	// CheckRequirements validates installation and backend access, such as a
	// reachable Docker daemon.
	CheckRequirements(ctx context.Context) error
	Start(ctx context.Context) error
	// Shutdown stops accepting submissions. It does not stop workloads.
	Shutdown(ctx context.Context) error
	// Submit launches the request's attempt. It is idempotent per attempt
	// identity: submitting the same attempt again returns the existing
	// workload's reference rather than launching another.
	Submit(ctx context.Context, request TaskExecutionRequest) (ExecutionReference, error)
	// Wait blocks until the attempt reaches a terminal result. Canceling ctx
	// stops observation, not the workload.
	Wait(ctx context.Context, reference ExecutionReference) (TaskExecutionResult, error)
	// Cancel requests termination and is idempotent. It preserves the
	// attempt's outputs and log source.
	Cancel(ctx context.Context, reference ExecutionReference) (CancellationResult, error)
	Logs(ctx context.Context, reference ExecutionReference) (ExecutionLogSource, error)
	// Cleanup releases retained backend resources and is idempotent. The
	// runtime calls it only after results and logs are durably retained
	// elsewhere. It never touches pipeline run workspaces.
	Cleanup(ctx context.Context, reference ExecutionReference) error
}

// LostTaskRecoverer locates an existing attempt without launching replacement
// work. Executors declaring RecoverLostTasks must implement it.
type LostTaskRecoverer interface {
	// Recover finds the attempt by identity. reference is nil when the
	// runtime crashed before recording one.
	Recover(ctx context.Context, identity TaskAttemptIdentity, reference *ExecutionReference) (RecoveryResult, error)
}

// WorkloadLocator is implemented by an executor that can look for an
// attempt's workload without acting on it.
//
// Recover may complete a launch that was interrupted, such as starting a
// container that was created and never started, which is right for an
// attempt that is to go on. Whoever is about to stop the workload instead,
// because its run was stopped or is over, must not make it run first: Locate
// only finds. Its result is read like Recover's, and a workload it reports
// can be given to Cancel and Cleanup.
type WorkloadLocator interface {
	Locate(ctx context.Context, identity TaskAttemptIdentity, reference *ExecutionReference) (RecoveryResult, error)
}

// ExecutionEnvironmentDescriber is implemented by an executor whose workloads
// run in something that the executor's type does not determine and that a
// task does not declare, such as the host's Python interpreter in place of
// the task's image.
//
// The runtime makes the description part of a task's automatic cache
// fingerprint, next to the executor's type: a result is reused only where
// the same task would compute the same thing.
type ExecutionEnvironmentDescriber interface {
	// ExecutionEnvironment names what the workloads run in, in a form that
	// is the same whenever the environment is, across restarts as well. It
	// is asked after Start, and "" means there is nothing to tell apart.
	ExecutionEnvironment() string
}

// WorkspaceProvisionerPlugin manages shared run storage separately from
// artifacts. Provision and Cleanup must be idempotent, including after a
// crash before the reference was recorded.
type WorkspaceProvisionerPlugin interface {
	// Type is the stable name recorded on runs that use this provisioner.
	Type() string
	Provision(ctx context.Context, request WorkspaceRequest) (WorkspaceReference, error)
	ResolveAttachment(ctx context.Context, reference WorkspaceReference, target ExecutionTarget) (WorkspaceAttachment, error)
	Cleanup(ctx context.Context, reference WorkspaceReference) error
}
