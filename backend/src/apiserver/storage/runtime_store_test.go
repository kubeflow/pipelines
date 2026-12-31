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

package storage

import (
	"testing"
	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newRuntimeStore(t *testing.T) *RuntimeStore {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(append(model.AllModels(), model.RuntimeModels()...)...))
	return NewRuntimeStore(db)
}

// register records a run as the runtime's, with the requested workspace
// provisioner, if any.
func register(t *testing.T, store *RuntimeStore, runID, workspaceProvisioner string) {
	t.Helper()
	record := &model.RuntimeRun{RunUUID: runID}
	if workspaceProvisioner != "" {
		record.WorkspaceProvisioner = &workspaceProvisioner
	}
	require.NoError(t, store.db.Create(record).Error)
}

func TestRuntimeStore_ListRunIDsInState(t *testing.T) {
	store := newRuntimeStore(t)
	for _, run := range []*model.Run{
		{UUID: "newer-pending", RunDetails: model.RunDetails{State: model.RuntimeStatePending, CreatedAtInSec: 20}},
		{UUID: "older-pending", RunDetails: model.RunDetails{State: model.RuntimeStatePending, CreatedAtInSec: 10}},
		{UUID: "running", RunDetails: model.RunDetails{State: model.RuntimeStateRunning, CreatedAtInSec: 15}},
		{UUID: "done", RunDetails: model.RunDetails{State: model.RuntimeStateSucceeded, CreatedAtInSec: 5}},
	} {
		require.NoError(t, store.db.Create(run).Error)
		register(t, store, run.UUID, "")
	}
	// Argo runs may share the database and must be ignored.
	for _, run := range []*model.Run{
		{UUID: "argo-pending", RunDetails: model.RunDetails{State: model.RuntimeStatePending, CreatedAtInSec: 1}},
		{UUID: "argo-running", RunDetails: model.RunDetails{State: model.RuntimeStateRunning, CreatedAtInSec: 2}},
	} {
		require.NoError(t, store.db.Create(run).Error)
	}
	for runID, want := range map[string]bool{"running": true, "argo-running": false, "unknown": false} {
		owned, err := store.Owns(runID)
		require.NoError(t, err)
		assert.Equal(t, want, owned, runID)
	}
	// A run that is not the runtime's cannot be claimed into being one.
	_, err := store.ClaimRun("argo-running", "docker")
	require.ErrorContains(t, err, "was not created on the KFP runtime")
	owned, err := store.Owns("argo-running")
	require.NoError(t, err)
	assert.False(t, owned)

	pending, err := store.ListRunIDsInState(model.RuntimeStatePending)
	require.NoError(t, err)
	assert.Equal(t, []string{"older-pending", "newer-pending"}, pending)

	unfinished, err := store.ListRunIDsInState(model.RuntimeStatePending, model.RuntimeStateRunning)
	require.NoError(t, err)
	assert.Equal(t, []string{"older-pending", "running", "newer-pending"}, unfinished)
}

func TestRuntimeStore_ClaimRunKeepsTheFirstExecutor(t *testing.T) {
	store := newRuntimeStore(t)
	register(t, store, "run-1", "")
	register(t, store, "run-2", "")

	executor, err := store.ClaimRun("run-1", "docker")
	require.NoError(t, err)
	assert.Equal(t, "docker", executor)

	// A worker with another executor must not continue the run.
	executor, err = store.ClaimRun("run-1", "subprocess")
	require.NoError(t, err)
	assert.Equal(t, "docker", executor)

	// Asking which executor a run belongs to claims nothing.
	executor, err = store.Executor("run-2")
	require.NoError(t, err)
	assert.Empty(t, executor)
	executor, err = store.Executor("run-1")
	require.NoError(t, err)
	assert.Equal(t, "docker", executor)
	_, err = store.Executor("not-a-run")
	require.ErrorContains(t, err, "was not created on the KFP runtime")

	executor, err = store.ClaimRun("run-2", "subprocess")
	require.NoError(t, err)
	assert.Equal(t, "subprocess", executor)
}

func TestRuntimeStore_WorkspaceOfARun(t *testing.T) {
	store := newRuntimeStore(t)

	// A run that asked for nothing has nothing.
	provisioner, reference, err := store.Workspace("plain")
	require.NoError(t, err)
	assert.Empty(t, provisioner)
	assert.Empty(t, reference)
	require.ErrorContains(t, store.SetWorkspaceReference("plain", `{"path":"/w"}`), "no runtime record")

	// The workspace request is recorded at creation and survives claiming.
	register(t, store, "run-1", "host-directory")
	executor, err := store.ClaimRun("run-1", "docker")
	require.NoError(t, err)
	assert.Equal(t, "docker", executor)
	executor, err = store.ClaimRun("run-1", "subprocess")
	require.NoError(t, err)
	assert.Equal(t, "docker", executor, "the first executor is kept")
	provisioner, reference, err = store.Workspace("run-1")
	require.NoError(t, err)
	assert.Equal(t, "host-directory", provisioner)
	assert.Empty(t, reference)

	withWorkspace, err := store.ListRunIDsWithWorkspace()
	require.NoError(t, err)
	assert.Empty(t, withWorkspace)

	require.NoError(t, store.SetWorkspaceReference("run-1", `{"path":"/workspaces/run-1"}`))
	_, reference, err = store.Workspace("run-1")
	require.NoError(t, err)
	assert.Equal(t, `{"path":"/workspaces/run-1"}`, reference)
	withWorkspace, err = store.ListRunIDsWithWorkspace()
	require.NoError(t, err)
	assert.Equal(t, []string{"run-1"}, withWorkspace)

	// Cleaned up: the reference goes, the record of the request stays.
	require.NoError(t, store.SetWorkspaceReference("run-1", ""))
	provisioner, reference, err = store.Workspace("run-1")
	require.NoError(t, err)
	assert.Equal(t, "host-directory", provisioner)
	assert.Empty(t, reference)
	withWorkspace, err = store.ListRunIDsWithWorkspace()
	require.NoError(t, err)
	assert.Empty(t, withWorkspace)
	// Clearing what is already clear, or of a deleted run, is not an error.
	require.NoError(t, store.SetWorkspaceReference("run-1", ""))
	require.NoError(t, store.db.Where(map[string]any{"RunUUID": "run-1"}).Delete(&model.RuntimeRun{}).Error)
	require.NoError(t, store.SetWorkspaceReference("run-1", ""))
}

func TestRuntimeStore_AttemptLifecycle(t *testing.T) {
	store := newRuntimeStore(t)

	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-1", 2, `{"executorInput":{}}`, time.Time{}))
	attempts, err := store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, model.RuntimeTaskSubmitting, attempts[0].State)
	assert.Equal(t, "attempt-1", *attempts[0].AttemptUUID)
	assert.Nil(t, attempts[0].ExecutionReference, "no workload is known before submission returns")
	// The request must be durable before launch.
	assert.Equal(t, int32(2), attempts[0].RetryCount)
	assert.Equal(t, `{"executorInput":{}}`, string(*attempts[0].ExecutionRequest))

	require.NoError(t, store.SetAttemptReference("task-1", "attempt-1", `{"containerId":"abc"}`))
	attempts, err = store.ListAttempts("run-1")
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeTaskRunning, attempts[0].State)
	assert.Equal(t, `{"containerId":"abc"}`, string(*attempts[0].ExecutionReference))

	// A retry records its earliest launch time, rounded up to the second.
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-early", 3, "{}", time.Unix(1_799_999_999, 500_000_000)))
	attempts, err = store.ListAttempts("run-1")
	require.NoError(t, err)
	require.NotNil(t, attempts[0].NextEligibleAtInSec)
	assert.Equal(t, int64(1_800_000_000), *attempts[0].NextEligibleAtInSec, "the retry could be launched before its wait is over")

	notBefore := time.Unix(1_800_000_000, 0)
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-2", 3, "{}", notBefore))
	attempts, err = store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, "attempt-2", *attempts[0].AttemptUUID)
	assert.Equal(t, model.RuntimeTaskBackoff, attempts[0].State)
	require.NotNil(t, attempts[0].NextEligibleAtInSec)
	assert.Equal(t, notBefore.Unix(), *attempts[0].NextEligibleAtInSec)
	assert.Nil(t, attempts[0].ExecutionReference, "the earlier attempt's workload is not the retry's")
	require.NoError(t, store.SetAttemptReference("task-1", "attempt-2", `{"containerId":"def"}`))

	require.NoError(t, store.FinishAttempt("task-1", "attempt-2"))
	require.NoError(t, store.FinishAttempt("task-1", "attempt-2"), "finishing twice succeeds")
	attempts, err = store.ListAttempts("run-1")
	require.NoError(t, err)
	assert.Empty(t, attempts)
}

// The attempt keeps its reference after the retry is decided, until its
// resources are released.
func TestRuntimeStore_ARetryIsDecidedBeforeItsAttemptReplacesTheOneThatFailed(t *testing.T) {
	store := newRuntimeStore(t)
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-1", 0, `{"executorInput":{}}`, time.Time{}))
	require.NoError(t, store.SetAttemptReference("task-1", "attempt-1", `{"containerId":"abc"}`))

	require.NoError(t, store.DecideRetry("task-1", "attempt-1", 1, time.Unix(1_799_999_999, 500_000_000)))
	attempts, err := store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, model.RuntimeTaskRetryDecided, attempts[0].State)
	assert.Equal(t, "attempt-1", *attempts[0].AttemptUUID)
	assert.Equal(t, `{"containerId":"abc"}`, string(*attempts[0].ExecutionReference), "what the attempt holds can no longer be released")
	assert.Equal(t, `{"executorInput":{}}`, string(*attempts[0].ExecutionRequest))
	assert.Equal(t, int32(1), attempts[0].RetryCount)
	require.NotNil(t, attempts[0].NextEligibleAtInSec)
	assert.Equal(t, int64(1_800_000_000), *attempts[0].NextEligibleAtInSec)

	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-2", 1, "{}", time.Unix(1_800_000_000, 0)))
	err = store.DecideRetry("task-1", "attempt-1", 2, time.Unix(1_800_000_000, 0))
	require.Error(t, err)
	assert.ErrorIs(t, err, errStaleAttempt)
	attempts, err = store.ListAttempts("run-1")
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeTaskBackoff, attempts[0].State)
	assert.Equal(t, int32(1), attempts[0].RetryCount)
}

// A reference found after the retry was decided is recorded without undoing the
// decision.
func TestRuntimeStore_AReferenceRecordedAfterARetryWasDecidedKeepsTheDecision(t *testing.T) {
	store := newRuntimeStore(t)
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-1", 0, "{}", time.Time{}))
	require.NoError(t, store.DecideRetry("task-1", "attempt-1", 1, time.Unix(1_800_000_000, 0)))

	require.NoError(t, store.SetAttemptReference("task-1", "attempt-1", `{"containerId":"abc"}`))
	attempts, err := store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, model.RuntimeTaskRetryDecided, attempts[0].State, "the retry that was decided is no longer recorded")
	assert.Equal(t, `{"containerId":"abc"}`, string(*attempts[0].ExecutionReference))
	assert.Equal(t, int32(1), attempts[0].RetryCount)
}

// The first submission time survives retries and resubmissions, because the
// time limit for retries counts from it.
func TestRuntimeStore_KeepsWhenATaskWasFirstSubmitted(t *testing.T) {
	store := newRuntimeStore(t)
	firstSubmitted := func() *int64 {
		t.Helper()
		attempts, err := store.ListAttempts("run-1")
		require.NoError(t, err)
		require.Len(t, attempts, 1)
		return attempts[0].FirstSubmittedAtInSec
	}
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-1", 0, "{}", time.Time{}))
	assert.Nil(t, firstSubmitted(), "an attempt that waits for capacity has not been submitted")

	require.NoError(t, store.SetFirstSubmission("task-1", "attempt-1", time.Unix(1_800_000_000, 900_000_000)))
	require.NotNil(t, firstSubmitted())
	assert.Equal(t, int64(1_800_000_000), *firstSubmitted(), "a second that the submission had not reached")
	require.NoError(t, store.SetFirstSubmission("task-1", "attempt-1", time.Unix(1_800_000_100, 0)))
	assert.Equal(t, int64(1_800_000_000), *firstSubmitted(), "a submission after a restart moved the first one")

	require.NoError(t, store.SetAttemptReference("task-1", "attempt-1", `{"containerId":"abc"}`))
	require.NoError(t, store.DecideRetry("task-1", "attempt-1", 1, time.Unix(1_800_000_010, 0)))
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-2", 1, "{}", time.Unix(1_800_000_010, 0)))
	require.NoError(t, store.SetFirstSubmission("task-1", "attempt-2", time.Unix(1_800_000_020, 0)))
	require.NotNil(t, firstSubmitted())
	assert.Equal(t, int64(1_800_000_000), *firstSubmitted(), "the retry's attempt replaced when the task was first submitted")
}

func TestRuntimeStore_RejectsWritesFromASupersededAttempt(t *testing.T) {
	store := newRuntimeStore(t)
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-1", 0, "{}", time.Time{}))
	require.NoError(t, store.SetAttemptReference("task-1", "attempt-1", `{"containerId":"first"}`))

	// A retry replaces the task's attempt and clears the previous reference.
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-2", 0, "{}", time.Time{}))
	attempts, err := store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, "attempt-2", *attempts[0].AttemptUUID)
	assert.Equal(t, model.RuntimeTaskSubmitting, attempts[0].State)
	assert.Nil(t, attempts[0].ExecutionReference)

	err = store.SetAttemptReference("task-1", "attempt-1", `{"containerId":"late"}`)
	require.Error(t, err)
	assert.ErrorIs(t, err, errStaleAttempt)

	// A late finish of the old attempt must not delete the new one.
	require.NoError(t, store.FinishAttempt("task-1", "attempt-1"))
	attempts, err = store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, "attempt-2", *attempts[0].AttemptUUID)
}

func TestRuntimeStore_ListAttemptsIsPerRun(t *testing.T) {
	store := newRuntimeStore(t)
	require.NoError(t, store.StartAttempt("run-1", "task-b", "attempt-b", 0, "{}", time.Time{}))
	require.NoError(t, store.StartAttempt("run-1", "task-a", "attempt-a", 0, "{}", time.Time{}))
	require.NoError(t, store.StartAttempt("run-2", "task-c", "attempt-c", 0, "{}", time.Time{}))

	attempts, err := store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 2)
	assert.Equal(t, "task-a", attempts[0].TaskUUID)
	assert.Equal(t, "task-b", attempts[1].TaskUUID)
}

func TestRuntimeStore_ListRunIDsWithAttempts(t *testing.T) {
	store := newRuntimeStore(t)
	withAttempts, err := store.ListRunIDsWithAttempts()
	require.NoError(t, err)
	assert.Empty(t, withAttempts)

	require.NoError(t, store.StartAttempt("run-2", "task-a", "attempt-a", 0, "{}", time.Time{}))
	require.NoError(t, store.StartAttempt("run-1", "task-b", "attempt-b", 0, "{}", time.Time{}))
	require.NoError(t, store.StartAttempt("run-1", "task-c", "attempt-c", 0, "{}", time.Time{}))
	withAttempts, err = store.ListRunIDsWithAttempts()
	require.NoError(t, err)
	assert.Equal(t, []string{"run-1", "run-2"}, withAttempts, "each run once")

	require.NoError(t, store.FinishAttempt("task-a", "attempt-a"))
	withAttempts, err = store.ListRunIDsWithAttempts()
	require.NoError(t, err)
	assert.Equal(t, []string{"run-1"}, withAttempts)
}

func TestUpdateRuntimeRun_FailsTheRunningTasksOfThatRunOnly(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	clock := util.NewFakeTimeForEpoch()
	runs, tasks := NewRunStore(db, clock, testDialect), NewTaskStore(db, clock, util.NewUUIDGenerator(), testDialect)
	for _, id := range []string{"run-1", "run-2"} {
		_, err := runs.CreateRun(&model.Run{UUID: id, K8SName: id, DisplayName: id, Namespace: "ns1", RunDetails: model.RunDetails{State: model.RuntimeStateRunning}})
		require.NoError(t, err)
	}
	running, succeeded := model.TaskStatus(apiv2.PipelineTask_RUNNING), model.TaskStatus(apiv2.PipelineTask_SUCCEEDED)
	// The task store assigns the IDs.
	ids := map[string]string{}
	for label, task := range map[string]*model.Task{
		"running":   {RunUUID: "run-1", Name: "train", State: running},
		"done":      {RunUUID: "run-1", Name: "ingest", State: succeeded, FinishedInSec: 5},
		"other-run": {RunUUID: "run-2", Name: "train", State: running},
	} {
		created, err := tasks.CreateTask(task)
		require.NoError(t, err)
		ids[label] = created.UUID
	}
	stored := func(label string) *model.Task {
		task, err := tasks.GetTask(ids[label])
		require.NoError(t, err)
		return task
	}
	run, err := runs.GetRun("run-1", false)
	require.NoError(t, err)
	run.State, run.FinishedAtInSec = model.RuntimeStateFailed, 42

	written, err := runs.UpdateRuntimeRun(run, model.RuntimeStateCancelling, "the worker stopped")
	require.NoError(t, err)
	assert.False(t, written)
	assert.Equal(t, running, stored("running").State, "a task failed although the run was not written")

	written, err = runs.UpdateRuntimeRun(run, model.RuntimeStateRunning, "the worker stopped")
	require.NoError(t, err)
	require.True(t, written)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), stored("running").State)
	assert.Equal(t, int64(42), stored("running").FinishedInSec)
	assert.Equal(t, "the worker stopped", stored("running").StatusMetadata["message"])
	// Finished tasks and other runs are untouched.
	assert.Equal(t, succeeded, stored("done").State)
	assert.Equal(t, int64(5), stored("done").FinishedInSec)
	assert.Equal(t, running, stored("other-run").State)
}

// Taking a failed lookup for "no tables" would drop the runtime's safeguards.
func TestRuntimeStore_HasTablesReportsAFailedLookup(t *testing.T) {
	store := newRuntimeStore(t)
	pool, err := store.db.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())
	_, err = store.HasTables()
	require.Error(t, err)
}
