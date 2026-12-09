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
	"errors"
	"sync"
	"testing"
	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeQueue is an in-memory RunQueue.
type fakeQueue struct {
	mutex    sync.Mutex
	states   map[string]model.RuntimeState
	order    []string
	attempts map[string][]*model.RuntimeTask
	finished []string
	messages map[string]string
	// withWorkspace lists the runs whose workspace was not cleaned up.
	withWorkspace []string
}

func (q *fakeQueue) ListRunIDsWithWorkspace() ([]string, error) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	return append([]string{}, q.withWorkspace...), nil
}

func newFakeQueue() *fakeQueue {
	return &fakeQueue{states: map[string]model.RuntimeState{}, attempts: map[string][]*model.RuntimeTask{}, messages: map[string]string{}}
}

func (q *fakeQueue) add(runID string, state model.RuntimeState) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.states[runID] = state
	q.order = append(q.order, runID)
}

func (q *fakeQueue) state(runID string) model.RuntimeState {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	return q.states[runID]
}

func (q *fakeQueue) ListRunIDsInState(states ...model.RuntimeState) ([]string, error) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	var runIDs []string
	for _, runID := range q.order {
		for _, state := range states {
			if q.states[runID] == state {
				runIDs = append(runIDs, runID)
			}
		}
	}
	return runIDs, nil
}

func (q *fakeQueue) ListAttempts(runID string) ([]*model.RuntimeTask, error) {
	return q.attempts[runID], nil
}

func (q *fakeQueue) FinishAttempt(_, attemptID string) error {
	q.finished = append(q.finished, attemptID)
	return nil
}

func (q *fakeQueue) SetRunState(_ context.Context, runID string, state apiv2.RuntimeState, message string) error {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.states[runID] = runStates[state]
	q.messages[runID] = message
	return nil
}

// fakeRunExecutor completes a run when the test releases it.
type fakeRunExecutor struct {
	queue    *fakeQueue
	mutex    sync.Mutex
	started  []string
	active   int
	maxSeen  int
	release  chan struct{}
	finished chan string
	// releasedWorkspaces lists the runs whose workspace was cleaned up, and
	// workspaceErr fails the cleanup of the run it is keyed by.
	releasedWorkspaces []string
	workspaceErr       map[string]error
}

func (e *fakeRunExecutor) ReleaseWorkspace(_ context.Context, runID string) error {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if err := e.workspaceErr[runID]; err != nil {
		return err
	}
	e.releasedWorkspaces = append(e.releasedWorkspaces, runID)
	return nil
}

func (e *fakeRunExecutor) released() []string {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return append([]string{}, e.releasedWorkspaces...)
}

func (e *fakeRunExecutor) Execute(ctx context.Context, runID string) error {
	e.mutex.Lock()
	e.started = append(e.started, runID)
	e.active++
	if e.active > e.maxSeen {
		e.maxSeen = e.active
	}
	e.mutex.Unlock()
	e.queue.SetRunState(ctx, runID, apiv2.RuntimeState_RUNNING, "")
	select {
	case <-e.release:
	case <-ctx.Done():
	}
	e.queue.SetRunState(ctx, runID, apiv2.RuntimeState_SUCCEEDED, "")
	e.mutex.Lock()
	e.active--
	e.mutex.Unlock()
	e.finished <- runID
	return nil
}

func (e *fakeRunExecutor) activeRuns() (active, maxSeen int) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return e.active, e.maxSeen
}

func (e *fakeRunExecutor) startedRuns() []string {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return append([]string{}, e.started...)
}

// fakePlugin is a workload executor whose attempts are recovered as
// programmed.
type fakePlugin struct {
	startErr  error
	limit     *int
	recovered map[string]runtime.RecoveryState
	canceled  []string
	cleaned   []string
	shutDown  bool
}

func (p *fakePlugin) Type() string { return "fake" }
func (p *fakePlugin) Capabilities() runtime.ExecutorCapabilities {
	return runtime.ExecutorCapabilities{RecoverLostTasks: true}
}
func (p *fakePlugin) Capacity() runtime.ExecutorCapacity {
	return runtime.ExecutorCapacity{MaxActiveTasks: p.limit}
}
func (p *fakePlugin) CheckRequirements(context.Context) error { return nil }
func (p *fakePlugin) Start(context.Context) error             { return p.startErr }
func (p *fakePlugin) Shutdown(context.Context) error {
	p.shutDown = true
	return nil
}
func (p *fakePlugin) Submit(context.Context, runtime.TaskExecutionRequest) (runtime.ExecutionReference, error) {
	return runtime.ExecutionReference{}, errors.New("unused")
}
func (p *fakePlugin) Wait(context.Context, runtime.ExecutionReference) (runtime.TaskExecutionResult, error) {
	return runtime.TaskExecutionResult{}, errors.New("unused")
}
func (p *fakePlugin) Logs(context.Context, runtime.ExecutionReference) (runtime.ExecutionLogSource, error) {
	return nil, errors.New("unused")
}
func (p *fakePlugin) Cancel(_ context.Context, reference runtime.ExecutionReference) (runtime.CancellationResult, error) {
	p.canceled = append(p.canceled, reference.Identity.AttemptID)
	return runtime.CancellationResult{State: runtime.TerminationConfirmed}, nil
}
func (p *fakePlugin) Cleanup(_ context.Context, reference runtime.ExecutionReference) error {
	p.cleaned = append(p.cleaned, reference.Identity.AttemptID)
	return nil
}
func (p *fakePlugin) Recover(_ context.Context, identity runtime.TaskAttemptIdentity, _ *runtime.ExecutionReference) (runtime.RecoveryResult, error) {
	state := p.recovered[identity.AttemptID]
	result := runtime.RecoveryResult{State: state}
	if state == runtime.RecoveryRunning {
		result.Reference = &runtime.ExecutionReference{Executor: "fake", Version: 1, Identity: identity}
	}
	return result, nil
}

// startWorker runs a worker until the test ends.
func startWorker(t *testing.T, queue *fakeQueue, plugin *fakePlugin, executor *fakeRunExecutor, maxRuns int) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- NewWorker(queue, plugin, executor, 5*time.Millisecond, maxRuns).Run(ctx) }()
	t.Cleanup(func() {
		stop()
		require.NoError(t, <-done)
		assert.True(t, plugin.shutDown)
	})
}

func newFakeRunExecutor(queue *fakeQueue) *fakeRunExecutor {
	return &fakeRunExecutor{queue: queue, release: make(chan struct{}), finished: make(chan string, 16)}
}

func TestWorker_ExecutesEachPendingRunOnce(t *testing.T) {
	queue := newFakeQueue()
	queue.add("run-1", model.RuntimeStatePending)
	executor := newFakeRunExecutor(queue)
	startWorker(t, queue, &fakePlugin{}, executor, 0)

	// Several polls pass while the run is in flight.
	require.Eventually(t, func() bool { return len(executor.startedRuns()) == 1 }, time.Second, time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, []string{"run-1"}, executor.startedRuns())

	// A run created later is picked up without a restart.
	queue.add("run-2", model.RuntimeStatePending)
	require.Eventually(t, func() bool { return len(executor.startedRuns()) == 2 }, time.Second, time.Millisecond)

	close(executor.release)
	assert.ElementsMatch(t, []string{"run-1", "run-2"}, []string{<-executor.finished, <-executor.finished})
	assert.Equal(t, model.RuntimeStateSucceeded, queue.state("run-1"))
}

func TestWorker_LimitsRunsInFlight(t *testing.T) {
	queue := newFakeQueue()
	for _, runID := range []string{"run-1", "run-2", "run-3"} {
		queue.add(runID, model.RuntimeStatePending)
	}
	executor := newFakeRunExecutor(queue)
	startWorker(t, queue, &fakePlugin{}, executor, 1)

	for range 3 {
		require.Eventually(t, func() bool { active, _ := executor.activeRuns(); return active == 1 }, time.Second, time.Millisecond)
		time.Sleep(20 * time.Millisecond)
		executor.release <- struct{}{}
		<-executor.finished
	}
	_, maxSeen := executor.activeRuns()
	assert.Equal(t, 1, maxSeen, "runs in flight must not exceed the limit")
	assert.Equal(t, []string{"run-1", "run-2", "run-3"}, executor.startedRuns(), "oldest first")
}

func TestWorker_DoesNotStartWithoutItsExecutor(t *testing.T) {
	queue := newFakeQueue()
	queue.add("run-1", model.RuntimeStatePending)
	executor := newFakeRunExecutor(queue)

	err := NewWorker(queue, &fakePlugin{startErr: errors.New("the Docker daemon is not reachable")}, executor, time.Millisecond, 0).Run(context.Background())
	require.ErrorContains(t, err, "the fake executor cannot start")
	require.ErrorContains(t, err, "Docker daemon is not reachable")
	assert.Empty(t, executor.startedRuns())
	assert.Equal(t, model.RuntimeStatePending, queue.state("run-1"))
}

func TestWorker_FailsInterruptedRunsAndStopsTheirWorkloads(t *testing.T) {
	queue := newFakeQueue()
	queue.add("interrupted", model.RuntimeStateRunning)
	live, gone, unknown := "attempt-live", "attempt-gone", "attempt-unknown"
	reference := model.LargeText(`{"Executor":"fake","Version":1,"Identity":{"RunID":"interrupted","TaskID":"task-live","AttemptID":"attempt-live"}}`)
	queue.attempts["interrupted"] = []*model.RuntimeTask{
		{TaskUUID: "task-live", RunUUID: "interrupted", AttemptUUID: &live, ExecutionReference: &reference},
		// Submitted, but the worker stopped before recording a reference.
		{TaskUUID: "task-gone", RunUUID: "interrupted", AttemptUUID: &gone},
		{TaskUUID: "task-unknown", RunUUID: "interrupted", AttemptUUID: &unknown},
	}
	plugin := &fakePlugin{recovered: map[string]runtime.RecoveryState{
		live: runtime.RecoveryRunning, gone: runtime.RecoveryStopped, unknown: runtime.RecoveryUnknown,
	}}
	executor := newFakeRunExecutor(queue)
	startWorker(t, queue, plugin, executor, 0)

	require.Eventually(t, func() bool { return queue.state("interrupted") == model.RuntimeStateFailed }, time.Second, time.Millisecond)
	assert.Contains(t, queue.messages["interrupted"], "was not resumed")
	// The live workload is stopped and released; the absent one only loses
	// its row; the unknown one keeps everything.
	assert.Equal(t, []string{live}, plugin.canceled)
	assert.Equal(t, []string{live}, plugin.cleaned)
	assert.ElementsMatch(t, []string{live, gone}, queue.finished)

	time.Sleep(20 * time.Millisecond)
	assert.Empty(t, executor.startedRuns(), "an interrupted run is never replayed")
}

func TestWorker_CleansUpWorkspacesThatOutlivedTheirRuns(t *testing.T) {
	queue := newFakeQueue()
	// One run was interrupted with its workspace in use; the cleanup of
	// another failed when it finished; a third still cannot be cleaned up.
	queue.add("interrupted", model.RuntimeStateRunning)
	queue.add("finished", model.RuntimeStateSucceeded)
	queue.add("stuck", model.RuntimeStateFailed)
	queue.withWorkspace = []string{"finished", "interrupted", "stuck"}
	executor := newFakeRunExecutor(queue)
	executor.workspaceErr = map[string]error{"stuck": errors.New("device busy")}
	startWorker(t, queue, &fakePlugin{}, executor, 0)

	require.Eventually(t, func() bool { return len(executor.released()) == 2 }, time.Second, time.Millisecond)
	assert.Equal(t, []string{"finished", "interrupted"}, executor.released())
	// The interrupted run was failed first: its workspace is not taken from
	// under a run that is still being executed.
	assert.Equal(t, model.RuntimeStateFailed, queue.state("interrupted"))
}

func TestWorker_FinishesARunStoppedBeforeItStarted(t *testing.T) {
	queue := newFakeQueue()
	// Stopped while still pending: nothing is executing it.
	queue.add("stopped-early", model.RuntimeStateCancelling)
	executor := newFakeRunExecutor(queue)
	startWorker(t, queue, &fakePlugin{}, executor, 0)

	require.Eventually(t, func() bool { return queue.state("stopped-early") == model.RuntimeStateCanceled }, time.Second, time.Millisecond)
	assert.Empty(t, executor.startedRuns())
}
