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

package runtime

import (
	"errors"
	"fmt"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutorCapabilities_LeaseTakeoverRequiresRecovery(t *testing.T) {
	require.NoError(t, ExecutorCapabilities{}.Validate())
	require.NoError(t, ExecutorCapabilities{RecoverLostTasks: true}.Validate())
	require.NoError(t, ExecutorCapabilities{RecoverLostTasks: true, SupportsLeaseTakeover: true}.Validate())
	require.ErrorContains(t, ExecutorCapabilities{SupportsLeaseTakeover: true}.Validate(), "requires RecoverLostTasks")
}

func TestExecutorCapacity_RejectsNonPositiveLimit(t *testing.T) {
	require.NoError(t, ExecutorCapacity{}.Validate(), "nil means unlimited")
	for limit, valid := range map[int]bool{-1: false, 0: false, 1: true, 64: true} {
		err := ExecutorCapacity{MaxActiveTasks: &limit}.Validate()
		assert.Equal(t, valid, err == nil, "limit %d", limit)
	}
}

func TestTaskExecutionRequest_RequiresIdentityAndOneWorkload(t *testing.T) {
	identity := TaskAttemptIdentity{RunID: "run", TaskID: "task", AttemptID: "attempt"}
	process := &ProcessSpec{Command: []string{"python3"}}
	container := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "python:3.13"}

	require.NoError(t, TaskExecutionRequest{Identity: identity, Process: process}.Validate())
	require.NoError(t, TaskExecutionRequest{Identity: identity, Container: container}.Validate())
	require.ErrorContains(t, TaskExecutionRequest{Identity: identity}.Validate(), "exactly one")
	require.ErrorContains(t, TaskExecutionRequest{Identity: identity, Process: process, Container: container}.Validate(), "exactly one")

	for _, incomplete := range []TaskAttemptIdentity{
		{TaskID: "task", AttemptID: "attempt"},
		{RunID: "run", AttemptID: "attempt"},
		{RunID: "run", TaskID: "task"},
	} {
		require.ErrorContains(t, TaskExecutionRequest{Identity: incomplete, Process: process}.Validate(), "is incomplete")
	}
}

func TestConditionOf(t *testing.T) {
	uncertain := &ExecutionError{Condition: UncertainSubmission, Err: errors.New("connection reset")}
	assert.Equal(t, UncertainSubmission, ConditionOf(uncertain))
	assert.Equal(t, UncertainSubmission, ConditionOf(fmt.Errorf("submit: %w", uncertain)))
	assert.ErrorContains(t, uncertain, "connection reset")

	// An unclassified error never implies that the workload stopped.
	assert.Equal(t, ObservationError, ConditionOf(errors.New("timeout")))
}

func TestTaskExecutionResult_FailureMustBeAKnownOutcome(t *testing.T) {
	require.NoError(t, TaskExecutionResult{}.Validate())
	for _, condition := range []FailureCondition{UserWorkloadFailure, InvalidDeclaredOutput, RetryableInfrastructureFailure, FatalInfrastructureFailure} {
		assert.True(t, condition.Terminal(), condition)
		require.NoError(t, TaskExecutionResult{Failure: &TaskFailure{Condition: condition}}.Validate())
	}
	for _, condition := range []FailureCondition{ObservationError, UncertainSubmission, ExecutionCleanupError, StaleAttemptReport} {
		assert.False(t, condition.Terminal(), condition)
		require.ErrorContains(t, TaskExecutionResult{Failure: &TaskFailure{Condition: condition}}.Validate(), "non-terminal condition")
	}
}
