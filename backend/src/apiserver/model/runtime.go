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

package model

// State of the KFP runtime. Argo-backed runs have no rows here, and the tables
// exist only in databases that the KFP runtime has used.
//
// There are no foreign keys to run_details or tasks: creating them would lock
// tables that may be large and busy. Integrity is kept by transactions in
// RunStore and checks in the resource manager.

// RuntimeModels returns the models of the KFP runtime's tables.
func RuntimeModels() []any {
	return []any{&RuntimeRun{}, &RuntimeTask{}}
}

// RuntimeRun records how the KFP runtime executes a run. It lives as long as
// the run.
type RuntimeRun struct {
	RunUUID string `gorm:"column:RunUUID; not null; primaryKey; type:varchar(191);"`
	// ExecutorType is fixed while the run is unfinished; a worker with another
	// executor refuses to start.
	ExecutorType string `gorm:"column:ExecutorType; not null; type:varchar(64);"`
	// WorkspaceProvisioner is set only when the pipeline requests a workspace.
	WorkspaceProvisioner *string `gorm:"column:WorkspaceProvisioner; type:varchar(64); default:null;"`
	// WorkspaceReference is the provisioner's JSON handle, kept until cleanup
	// succeeds.
	WorkspaceReference *LargeText `gorm:"column:WorkspaceReference; default:null;"`
}

func (RuntimeRun) TableName() string {
	return "runtime_runs"
}

// RuntimeTaskState is the phase of an unfinished task. Stored as text so that
// new phases need no schema change.
type RuntimeTaskState string

const (
	// RuntimeTaskSubmitting has an attempt ID but no reference: the workload
	// may or may not exist.
	RuntimeTaskSubmitting RuntimeTaskState = "SUBMITTING"
	// RuntimeTaskRunning has a recorded execution reference.
	RuntimeTaskRunning RuntimeTaskState = "RUNNING"
	// RuntimeTaskBackoff waits for NextEligibleAtInSec before a retry.
	RuntimeTaskBackoff RuntimeTaskState = "BACKOFF"
	// RuntimeTaskRetryDecided has a finished attempt that will be retried.
	// RetryCount and NextEligibleAtInSec describe the retry, which replaces the
	// row once the attempt is released.
	RuntimeTaskRetryDecided RuntimeTaskState = "RETRY_DECIDED"
)

// RuntimeTask is the state of one unfinished task. The row is deleted when the
// task's final state is recorded.
type RuntimeTask struct {
	TaskUUID string `gorm:"column:TaskUUID; not null; primaryKey; type:varchar(191);"`
	RunUUID  string `gorm:"column:RunUUID; not null; type:varchar(191); index:idx_runtime_tasks_run;"`
	// AttemptUUID is assigned before submission, so that a crash after launch
	// can be recovered.
	AttemptUUID *string          `gorm:"column:AttemptUUID; type:varchar(191); default:null; uniqueIndex:idx_runtime_tasks_attempt;"`
	State       RuntimeTaskState `gorm:"column:State; not null; type:varchar(32);"`
	// RetryCount counts task retries, not recoveries or an executor's own
	// retries.
	RetryCount int32 `gorm:"column:RetryCount; not null; default:0;"`
	// NextEligibleAtInSec is the earliest dispatch time of a scheduled retry.
	NextEligibleAtInSec *int64 `gorm:"column:NextEligibleAtInSec; default:null;"`
	// FirstSubmittedAtInSec is when the first attempt was submitted. A policy's
	// time limit for retries counts from it.
	FirstSubmittedAtInSec *int64 `gorm:"column:FirstSubmittedAtInSec; default:null;"`
	// ExecutionRequest is the attempt's resolved JSON request. It holds
	// credential references, never secrets.
	ExecutionRequest *LargeText `gorm:"column:ExecutionRequest; default:null;"`
	// ExecutionReference is the executor's JSON handle for the workload.
	ExecutionReference *LargeText `gorm:"column:ExecutionReference; default:null;"`
}

func (RuntimeTask) TableName() string {
	return "runtime_tasks"
}
