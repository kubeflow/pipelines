package plugins

import (
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
)

// TaskInfo contains Task-level information
type TaskInfo struct {
	Name         string                      `json:"name"`
	RunID        string                      `json:"runId,omitempty"`
	ParentTaskID string                      `json:"parentTaskId,omitempty"`
	ScopePath    string                      `json:"scopePath,omitempty"`
	TaskType     apiV2.PipelineTask_TaskType `json:"taskType,omitempty"`
	DriverType   string                      `json:"driverType,omitempty"`
	// DriverRetryGeneration is the manual retry generation that produced this
	// driver invocation, or nil when the driver has no live generation to
	// report. nil is not generation 0: zero is a real generation, the first
	// attempt. A manual retry must derive a different nested-run identity from
	// the attempt it retries, so a caller that cannot prove the generation
	// leaves this nil instead of defaulting it to zero.
	//
	// Every driver call site passes nil on current main; PR #14622 propagates
	// the live generation.
	DriverRetryGeneration *int64                       `json:"driverRetryGeneration,omitempty"`
	IterationIndex        *int64                       `json:"iterationIndex,omitempty"`
	RunEndTime            int64                        `json:"runEndTime"`
	RunStatus             apiV2.PipelineTask_TaskState `json:"runStatus"`
	ScalarMetrics         map[string]float64
	Parameters            map[string]interface{}
	Tags                  map[string]string
}

// HasDriverRetryGeneration reports whether the driver supplied a live manual
// retry generation for this invocation. Callers must not scope recoverable
// state to an attempt identity unless this is true: without the generation, a
// manual retry of the task is indistinguishable from a replay of the same
// attempt, and reusing state across the two conflates separate attempts.
func (t *TaskInfo) HasDriverRetryGeneration() bool {
	return t != nil && t.DriverRetryGeneration != nil
}

// UpdateTaskInfoWithMetadata updates the task's scalar metrics and parameters with the provided metadata maps.
func (t *TaskInfo) UpdateTaskInfoWithMetadata(state apiV2.PipelineTask_TaskState, metrics map[string]float64, params map[string]interface{}) {
	t.RunStatus = state
	if metrics != nil {
		t.ScalarMetrics = metrics
	}
	if params != nil {
		t.Parameters = params
	}
}

func (t *TaskInfo) UpdateTaskInfoWithRunEndTime(runEndTime int64) {
	t.RunEndTime = runEndTime
}
