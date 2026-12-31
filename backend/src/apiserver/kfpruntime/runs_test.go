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

package kfpruntime

import (
	"context"
	"testing"
	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/coordinator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// newStoredRun returns run state over a database with one pending run and a
// running task.
func newStoredRun(t *testing.T, manifest string) (*Runs, storage.RunStoreInterface, storage.TaskStoreInterface, string) {
	t.Helper()
	db, dbDialect := storage.NewFakeDBOrFatal()
	t.Cleanup(func() { db.Close() })
	gormDB, err := gorm.Open(sqlite.New(sqlite.Config{Conn: db}), &gorm.Config{})
	require.NoError(t, err)

	clock := util.NewFakeTimeForEpoch()
	runStore := storage.NewRunStore(db, clock, dbDialect)
	run, err := runStore.CreateRun(&model.Run{
		UUID:        "run-1",
		DisplayName: "run",
		K8SName:     "run-1",
		Namespace:   "local",
		RunDetails: model.RunDetails{
			State:                   model.RuntimeStatePending,
			PipelineRuntimeManifest: model.LargeText(manifest),
		},
	})
	require.NoError(t, err)
	taskStore := storage.NewTaskStore(db, clock, util.NewUUIDGenerator(), dbDialect)
	task, err := taskStore.CreateTask(&model.Task{RunUUID: run.UUID, Name: "train", State: model.TaskStatus(apiv2.PipelineTask_RUNNING)})
	require.NoError(t, err)
	return NewRuns(runStore, storage.NewRuntimeStore(gormDB), clock), runStore, taskStore, task.UUID
}

func TestRuns_PipelineJob(t *testing.T) {
	runs, _, _, _ := newStoredRun(t, `{"displayName":"run","runtimeConfig":{"parameterValues":{"name":"alex"}}}`)
	job, err := runs.PipelineJob(context.Background(), "run-1")
	require.NoError(t, err)
	assert.Equal(t, "alex", job.GetRuntimeConfig().GetParameterValues()["name"].GetStringValue())

	// A run stored by an Argo deployment holds a Workflow, not a job.
	argo, _, _, _ := newStoredRun(t, `{"kind":"Workflow","spec":{"entrypoint":"root"}}`)
	_, err = argo.PipelineJob(context.Background(), "run-1")
	require.ErrorContains(t, err, "was not created for the KFP runtime")
}

// A new worker is told which attempts have a decided retry, with their
// references.
func TestRuns_AttemptsNameTheOnesWhoseRetryIsDecided(t *testing.T) {
	runs, _, _, taskID := newStoredRun(t, "{}")
	require.NoError(t, runs.StartAttempt("run-1", taskID, "attempt-1", 0, "{}", time.Time{}))
	require.NoError(t, runs.SetAttemptReference(taskID, "attempt-1", `{"containerId":"abc"}`))
	attempts, err := runs.Attempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.False(t, attempts[0].RetryDecided)

	notBefore := time.Unix(1_800_000_000, 0)
	require.NoError(t, runs.DecideRetry(taskID, "attempt-1", 1, notBefore))
	attempts, err = runs.Attempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, coordinator.Attempt{
		TaskID: taskID, AttemptID: "attempt-1", Retry: 1, Request: "{}",
		Reference: `{"containerId":"abc"}`, NotBefore: notBefore, RetryDecided: true,
	}, attempts[0])
}

// The time limit for retries counts from the first submission.
func TestRuns_AttemptsTellWhenTheTaskWasFirstSubmitted(t *testing.T) {
	runs, _, _, taskID := newStoredRun(t, "{}")
	require.NoError(t, runs.StartAttempt("run-1", taskID, "attempt-1", 0, "{}", time.Time{}))
	attempts, err := runs.Attempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.True(t, attempts[0].FirstSubmitted.IsZero(), "an attempt that was not submitted")

	submitted := time.Unix(1_800_000_000, 0)
	require.NoError(t, runs.SetFirstSubmission(taskID, "attempt-1", submitted))
	require.NoError(t, runs.StartAttempt("run-1", taskID, "attempt-2", 1, "{}", time.Unix(1_800_000_010, 0)))
	attempts, err = runs.Attempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, "attempt-2", attempts[0].AttemptID)
	assert.True(t, submitted.Equal(attempts[0].FirstSubmitted), "the retry's attempt does not tell when the task was first submitted: %s", attempts[0].FirstSubmitted)
}

func TestRuns_SetRunStateRecordsTransitions(t *testing.T) {
	runs, runStore, taskStore, taskID := newStoredRun(t, `{}`)
	ctx := context.Background()

	require.NoError(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_RUNNING, ""))
	run, err := runStore.GetRun("run-1", false)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, run.State)
	assert.Zero(t, run.FinishedAtInSec, "a running run has not finished")

	require.NoError(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_FAILED, "the worker stopped"))
	run, err = runStore.GetRun("run-1", false)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, run.State)
	assert.NotZero(t, run.FinishedAtInSec)
	states := make([]model.RuntimeState, 0, len(run.StateHistory))
	for _, status := range run.StateHistory {
		states = append(states, status.State)
	}
	assert.Equal(t, []model.RuntimeState{model.RuntimeStatePending, model.RuntimeStateRunning, model.RuntimeStateFailed}, states)

	// A failed run leaves no task running.
	task, err := taskStore.GetTask(taskID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), task.State)
	assert.Equal(t, "the worker stopped", task.StatusMetadata["message"])

	require.ErrorContains(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_PAUSED, ""), "does not record run state")
}

func TestRuns_StopRequestSurvivesUntilTheRunIsCanceled(t *testing.T) {
	runs, runStore, taskStore, taskID := newStoredRun(t, `{}`)
	ctx := context.Background()

	requested, err := runs.CancelRequested(ctx, "run-1")
	require.NoError(t, err)
	assert.False(t, requested)

	// The API records a stop request as the canceling state.
	require.NoError(t, runStore.TerminateRun("run-1"))
	requested, err = runs.CancelRequested(ctx, "run-1")
	require.NoError(t, err)
	assert.True(t, requested)

	// A coordinator that starts the run only now must not erase the request.
	require.NoError(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_RUNNING, ""))
	requested, err = runs.CancelRequested(ctx, "run-1")
	require.NoError(t, err)
	assert.True(t, requested)

	require.NoError(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_CANCELED, "terminated"))
	run, err := runStore.GetRun("run-1", false)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCanceled, run.State)
	assert.NotZero(t, run.FinishedAtInSec)
	// The UI shows a failed task with this exact message as canceled.
	task, err := taskStore.GetTask(taskID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), task.State)
	assert.Equal(t, "terminated", task.StatusMetadata["message"])
}

// stoppedBetween stops the run right after the worker reads it.
type stoppedBetween struct {
	storage.RunStoreInterface
	stopped bool
}

func (s *stoppedBetween) GetRun(runID string, hydrateTasks bool) (*model.Run, error) {
	run, err := s.RunStoreInterface.GetRun(runID, hydrateTasks)
	if err == nil && !s.stopped {
		s.stopped = true
		if err := s.TerminateRun(runID); err != nil {
			return nil, err
		}
	}
	return run, err
}

func TestRuns_AStopRequestIsNotOverwrittenByAConcurrentStateWrite(t *testing.T) {
	runs, runStore, _, _ := newStoredRun(t, `{}`)
	ctx := context.Background()
	runs.runs = &stoppedBetween{RunStoreInterface: runStore}

	// The stop request commits between the read and the write.
	require.NoError(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_RUNNING, ""))

	stored, err := runStore.GetRun("run-1", false)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCancelling, stored.State, "the stop request was overwritten")
	requested, err := runs.CancelRequested(ctx, "run-1")
	require.NoError(t, err)
	assert.True(t, requested)

	// A final state is still recorded over the request: the run is over.
	runs.runs = &stoppedBetween{RunStoreInterface: runStore, stopped: true}
	require.NoError(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_CANCELED, "terminated"))
	stored, err = runStore.GetRun("run-1", false)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCanceled, stored.State)
}

// A stop request accepted just before the run ends still makes it canceled.
func TestRuns_AnAcceptedStopRequestIsNotAnsweredWithAnotherOutcome(t *testing.T) {
	for _, outcome := range []apiv2.RuntimeState{apiv2.RuntimeState_SUCCEEDED, apiv2.RuntimeState_FAILED} {
		t.Run(outcome.String(), func(t *testing.T) {
			runs, runStore, _, _ := newStoredRun(t, `{}`)
			ctx := context.Background()
			require.NoError(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_RUNNING, ""))

			// The request commits just before the final write.
			runs.runs = &stoppedBetween{RunStoreInterface: runStore}
			require.NoError(t, runs.SetRunState(ctx, "run-1", outcome, ""))

			stored, err := runStore.GetRun("run-1", false)
			require.NoError(t, err)
			assert.Equal(t, model.RuntimeStateCanceled, stored.State, "the accepted stop request was overwritten")
			assert.NotZero(t, stored.FinishedAtInSec)
		})
	}

	// Without a request the outcome is recorded as it is.
	runs, runStore, _, _ := newStoredRun(t, `{}`)
	require.NoError(t, runs.SetRunState(context.Background(), "run-1", apiv2.RuntimeState_RUNNING, ""))
	require.NoError(t, runs.SetRunState(context.Background(), "run-1", apiv2.RuntimeState_SUCCEEDED, ""))
	stored, err := runStore.GetRun("run-1", false)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateSucceeded, stored.State)
}

func TestRuns_SucceededRunKeepsItsTasks(t *testing.T) {
	runs, runStore, taskStore, taskID := newStoredRun(t, `{}`)
	require.NoError(t, runs.SetRunState(context.Background(), "run-1", apiv2.RuntimeState_SUCCEEDED, ""))

	run, err := runStore.GetRun("run-1", false)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateSucceeded, run.State)
	assert.NotZero(t, run.FinishedAtInSec)
	task, err := taskStore.GetTask(taskID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), task.State, "only a failed run fails its tasks")
}

// changedAfterEveryRead moves the run between two states after each read, so that
// no state write succeeds.
type changedAfterEveryRead struct {
	storage.RunStoreInterface
}

func (s *changedAfterEveryRead) GetRun(runID string, hydrateTasks bool) (*model.Run, error) {
	run, err := s.RunStoreInterface.GetRun(runID, hydrateTasks)
	if err != nil {
		return nil, err
	}
	changed := *run
	changed.State = model.RuntimeStateRunning
	if run.State == model.RuntimeStateRunning {
		changed.State = model.RuntimeStatePending
	}
	return run, s.UpdateRun(&changed)
}

// A task's failure must match how its run ended.
func TestRuns_TasksFailOnlyWithTheStateThatIsRecorded(t *testing.T) {
	ctx := context.Background()
	t.Run("a stop request wins", func(t *testing.T) {
		runs, runStore, taskStore, taskID := newStoredRun(t, `{}`)
		require.NoError(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_RUNNING, ""))
		runs.runs = &stoppedBetween{RunStoreInterface: runStore}

		require.NoError(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_FAILED, "the component failed"))

		stored, err := runStore.GetRun("run-1", false)
		require.NoError(t, err)
		require.Equal(t, model.RuntimeStateCanceled, stored.State)
		task, err := taskStore.GetTask(taskID)
		require.NoError(t, err)
		assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), task.State)
		assert.Equal(t, "the run was stopped as its last task ended", task.StatusMetadata["message"])
	})
	t.Run("no write succeeds", func(t *testing.T) {
		runs, runStore, taskStore, taskID := newStoredRun(t, `{}`)
		runs.runs = &changedAfterEveryRead{RunStoreInterface: runStore}

		require.ErrorContains(t, runs.SetRunState(ctx, "run-1", apiv2.RuntimeState_FAILED, "the component failed"), "changed 5 times")

		task, err := taskStore.GetTask(taskID)
		require.NoError(t, err)
		assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), task.State, "a task failed although its run did not")
	})
}
