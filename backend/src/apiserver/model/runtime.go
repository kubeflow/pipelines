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

// The KFP-owned runtime (KEP-15214) keeps its state in the tables below.
// Argo-backed runs have no rows in them.
//
// Neither table declares a foreign key to run_details or tasks. Creating one
// takes a lock on the referenced table, and those tables can be large and busy
// in existing installations that never use this runtime. A run's row in
// runtime_runs is written and deleted in the same transaction as the run
// (RunStore.CreateRuntimeRun and DeleteRuntimeRun), and run deletion is
// guarded in the resource manager instead.

// RuntimeRun records how the KFP-owned runtime executes one run. It exists for
// the lifetime of the run so the selection stays visible after completion.
type RuntimeRun struct {
	RunUUID string `gorm:"column:RunUUID; not null; primaryKey; type:varchar(191);"`
	// ExecutorType is fixed while the run has unfinished work: a worker
	// configured with a different executor leaves the run as it is and does
	// not start, so that one with the run's executor can continue it.
	ExecutorType string `gorm:"column:ExecutorType; not null; type:varchar(64);"`
	// WorkspaceProvisioner is set only when the pipeline requests a workspace.
	WorkspaceProvisioner *string `gorm:"column:WorkspaceProvisioner; type:varchar(64); default:null;"`
	// WorkspaceReference is the provisioner's versioned JSON handle. It is
	// retained until workspace cleanup succeeds so a failed cleanup can retry.
	WorkspaceReference *LargeText `gorm:"column:WorkspaceReference; default:null;"`
}

func (RuntimeRun) TableName() string {
	return "runtime_runs"
}

// RuntimeTaskState is the scheduling or execution phase of a task that the
// runtime has not finalized. It is stored as text so adding a phase needs no
// schema change.
type RuntimeTaskState string

const (
	// RuntimeTaskWaiting has unfinished dependencies.
	RuntimeTaskWaiting RuntimeTaskState = "WAITING"
	// RuntimeTaskReady is eligible for dispatch once capacity allows.
	RuntimeTaskReady RuntimeTaskState = "READY"
	// RuntimeTaskSubmitting has a durable attempt identity but no recorded
	// execution reference; the workload may or may not exist.
	RuntimeTaskSubmitting RuntimeTaskState = "SUBMITTING"
	// RuntimeTaskRunning has a recorded execution reference.
	RuntimeTaskRunning RuntimeTaskState = "RUNNING"
	// RuntimeTaskBackoff waits for NextEligibleAtInSec before a retry.
	RuntimeTaskBackoff RuntimeTaskState = "BACKOFF"
	// RuntimeTaskRetryDecided has an attempt that is over and is to be
	// retried: RetryCount and NextEligibleAtInSec are the retry's. The
	// attempt stays recorded until what it holds is released, and the
	// retry's attempt replaces it then.
	RuntimeTaskRetryDecided RuntimeTaskState = "RETRY_DECIDED"
	// RuntimeTaskRecovering has an outcome that could not be established and
	// must be reconciled before any resubmission.
	RuntimeTaskRecovering RuntimeTaskState = "RECOVERING"
	// RuntimeTaskFinalizing has a terminal result and awaits log retention
	// and executor cleanup before its row is deleted.
	RuntimeTaskFinalizing RuntimeTaskState = "FINALIZING"
)

// RuntimeTask holds the coordination state of one non-terminal task. Like an
// Argo Workflow object it is durable but temporary: the row is deleted in the
// transaction that finalizes the task's public state in the tasks table.
type RuntimeTask struct {
	TaskUUID string `gorm:"column:TaskUUID; not null; primaryKey; type:varchar(191);"`
	RunUUID  string `gorm:"column:RunUUID; not null; type:varchar(191); index:idx_runtime_tasks_run;"`
	// AttemptUUID identifies the current execution. It is assigned before
	// submission so a crash between launch and bookkeeping can be recovered.
	AttemptUUID *string          `gorm:"column:AttemptUUID; type:varchar(191); default:null; uniqueIndex:idx_runtime_tasks_attempt;"`
	State       RuntimeTaskState `gorm:"column:State; not null; type:varchar(32); index:idx_runtime_tasks_dispatch,priority:1;"`
	// RetryCount counts task retries. Recovery of the same attempt and an
	// executor's internal retries do not increment it.
	RetryCount int32 `gorm:"column:RetryCount; not null; default:0;"`
	// NextEligibleAtInSec is the earliest dispatch time of a scheduled retry.
	NextEligibleAtInSec *int64 `gorm:"column:NextEligibleAtInSec; default:null; index:idx_runtime_tasks_dispatch,priority:2;"`
	// FirstSubmittedAtInSec is when the task's first attempt was submitted,
	// once executor capacity was free. The time a retry policy allows for
	// retries is counted from it, so later attempts keep it.
	FirstSubmittedAtInSec *int64 `gorm:"column:FirstSubmittedAtInSec; default:null;"`
	// ExecutionRequest is the resolved, versioned JSON request, immutable
	// within an attempt. It holds credential references, never secrets.
	ExecutionRequest *LargeText `gorm:"column:ExecutionRequest; default:null;"`
	// ExecutionReference is the executor's versioned JSON handle for the
	// workload, absent until the executor reports it.
	ExecutionReference *LargeText `gorm:"column:ExecutionReference; default:null;"`
}

func (RuntimeTask) TableName() string {
	return "runtime_tasks"
}
