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
	// withWorkspace lists the runs whose workspace was not cleaned up, and
	// withAttempts those with attempts that were not finished.
	withWorkspace []string
	withAttempts  []string
	// staleAsPending lists runs that the list of pending runs still names
	// although they are over.
	staleAsPending []string
	// executors names the executor that each run was started with, for
	// those that were.
	executors map[string]string
}

func (q *fakeQueue) Executor(runID string) (string, error) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	return q.executors[runID], nil
}

func (q *fakeQueue) ListRunIDsWithAttempts() ([]string, error) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	return append([]string{}, q.withAttempts...), nil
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
	if len(states) == 1 && states[0] == model.RuntimeStatePending {
		// A list that was read a moment before these runs finished.
		runIDs = append(runIDs, q.staleAsPending...)
	}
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
	// failures is how many executions of each run end without an outcome
	// before one succeeds.
	failures map[string]int
	// settled lists the runs whose leftovers were released, and settleErr
	// fails the release of the run it is keyed by.
	settled   []string
	settleErr map[string]error
}

// Settle releases two attempts of every run it is asked about.
func (e *fakeRunExecutor) Settle(_ context.Context, runID string) (int, error) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if err := e.settleErr[runID]; err != nil {
		return 1, err
	}
	e.settled = append(e.settled, runID)
	return 2, nil
}

func (e *fakeRunExecutor) settledRuns() []string {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return append([]string{}, e.settled...)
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
	e.mutex.Lock()
	failing := e.failures[runID] > 0
	if failing {
		e.failures[runID]--
		e.active--
	}
	e.mutex.Unlock()
	if failing {
		// As when the API or the database could not be reached: the run is
		// left as it is.
		e.finished <- runID
		return errors.New("the run's outcome could not be recorded")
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
	// kind is the executor's type, "fake" when empty.
	kind string
}

func (p *fakePlugin) Type() string {
	if p.kind != "" {
		return p.kind
	}
	return "fake"
}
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

// A run that was interrupted belongs to the executor that started it: its
// containers are not something a worker that runs host processes can find,
// wait for or stop. A worker configured with another executor does not
// start over such runs, and leaves them as they are: started again with the
// executor they belong to, the installation continues them. Failing them
// would be final, and a mistyped --executor would have cost every run that
// was in flight.
func TestWorker_DoesNotStartOverTheInterruptedRunsOfAnotherExecutor(t *testing.T) {
	queue := newFakeQueue()
	queue.add("interrupted", model.RuntimeStateRunning)
	queue.add("stopping", model.RuntimeStateCancelling)
	queue.add("mine", model.RuntimeStateRunning)
	queue.add("new", model.RuntimeStatePending)
	queue.add("done", model.RuntimeStateSucceeded)
	queue.executors = map[string]string{"interrupted": "docker", "stopping": "docker", "mine": "fake", "done": "docker"}
	executor := newFakeRunExecutor(queue)
	plugin := &fakePlugin{}

	// What a server asks before it starts anything else, and what the
	// worker answers again when it is run all the same.
	worker := NewWorker(queue, plugin, executor, time.Millisecond, 0)
	require.ErrorContains(t, worker.CheckUnfinishedRuns(), "2 unfinished runs were started with another executor")
	err := worker.Run(context.Background())

	require.ErrorContains(t, err, "2 unfinished runs were started with another executor")
	require.ErrorContains(t, err, "interrupted (docker)")
	require.ErrorContains(t, err, "stopping (docker)")
	assert.NotContains(t, err.Error(), "mine")
	assert.NotContains(t, err.Error(), "done", "a run that is over holds nobody back")
	require.ErrorContains(t, err, "Start with the executor they belong to")
	assert.Empty(t, executor.startedRuns())
	for runID, state := range map[string]model.RuntimeState{
		"interrupted": model.RuntimeStateRunning, "stopping": model.RuntimeStateCancelling,
		"mine": model.RuntimeStateRunning, "new": model.RuntimeStatePending,
	} {
		assert.Equal(t, state, queue.state(runID), "run %s was changed by a worker that cannot execute it", runID)
		assert.Empty(t, queue.messages[runID])
	}

	// With the executor they belong to, they are continued.
	queue.executors["mine"] = "docker"
	started := newFakeRunExecutor(queue)
	startWorker(t, queue, &fakePlugin{kind: "docker"}, started, 1)
	for range 4 {
		started.release <- struct{}{}
		<-started.finished
	}
	assert.Equal(t, []string{"interrupted", "stopping", "mine", "new"}, started.startedRuns())
}

func TestWorker_ContinuesInterruptedRunsBeforeNewOnes(t *testing.T) {
	queue := newFakeQueue()
	// Pending runs sort first in the queue; the runs a previous worker left
	// must still be taken up before them.
	queue.add("new", model.RuntimeStatePending)
	queue.add("interrupted", model.RuntimeStateRunning)
	queue.add("stopped-while-down", model.RuntimeStateCancelling)
	queue.add("done", model.RuntimeStateSucceeded)
	executor := newFakeRunExecutor(queue)
	// One at a time, so the order of admission is the order of execution.
	startWorker(t, queue, &fakePlugin{}, executor, 1)

	for range 3 {
		executor.release <- struct{}{}
		<-executor.finished
	}
	assert.Equal(t, []string{"interrupted", "stopped-while-down", "new"}, executor.startedRuns(),
		"an interrupted run is continued, not failed, and a finished one is left alone")
	assert.Empty(t, queue.messages["interrupted"], "the worker itself does not fail the run")
}

func TestWorker_CollectsGarbageOfFinishedRunsOnly(t *testing.T) {
	queue := newFakeQueue()
	// Finished runs that still hold something: an attempt that could not be
	// cleaned up, a workspace, or both.
	queue.add("attempt-left", model.RuntimeStateFailed)
	queue.add("workspace-left", model.RuntimeStateSucceeded)
	queue.add("both-left", model.RuntimeStateCanceled)
	queue.add("stuck", model.RuntimeStateFailed)
	// Runs whose attempts and workspace are in use.
	queue.add("interrupted", model.RuntimeStateRunning)
	queue.add("waiting", model.RuntimeStatePending)
	queue.withAttempts = []string{"attempt-left", "both-left", "interrupted", "stuck"}
	queue.withWorkspace = []string{"both-left", "interrupted", "waiting", "workspace-left"}
	executor := newFakeRunExecutor(queue)
	executor.settleErr = map[string]error{"stuck": errors.New("its workload has not stopped yet")}
	worker := NewWorker(queue, &fakePlugin{}, executor, time.Millisecond, 0)

	report := worker.CollectGarbage(context.Background())
	assert.Equal(t, []string{"attempt-left", "both-left", "workspace-left"}, report.Settled, "each run once")
	assert.Equal(t, map[string]string{"stuck": "its workload has not stopped yet"}, report.Kept)
	assert.Equal(t, 7, report.Attempts)
	assert.Equal(t, "3 runs settled, 7 attempts released, 1 runs still hold resources", report.String())
	assert.Equal(t, []string{"attempt-left", "both-left", "workspace-left"}, executor.settledRuns(),
		"a run that is pending or being executed is not touched")

	// Collecting again retries what was kept and finds nothing else.
	queue.withAttempts, queue.withWorkspace = []string{"stuck"}, nil
	executor.settleErr = nil
	again := worker.CollectGarbage(context.Background())
	assert.Equal(t, []string{"stuck"}, again.Settled)
	assert.Empty(t, again.Kept)
}

func TestWorker_CollectsGarbageAtStartButNotOfRunsItContinues(t *testing.T) {
	queue := newFakeQueue()
	queue.add("finished", model.RuntimeStateSucceeded)
	queue.add("interrupted", model.RuntimeStateRunning)
	queue.withWorkspace = []string{"finished", "interrupted"}
	queue.withAttempts = []string{"interrupted"}
	executor := newFakeRunExecutor(queue)
	startWorker(t, queue, &fakePlugin{}, executor, 0)

	require.Eventually(t, func() bool { return len(executor.startedRuns()) == 1 }, time.Second, time.Millisecond)
	// The interrupted run's attempts and workspace are not taken from under it.
	assert.Equal(t, []string{"finished"}, executor.settledRuns())
	executor.release <- struct{}{}
	<-executor.finished
}

// An execution can end without an outcome, when the API or the database was
// unreachable for example. The run is then still recorded as running, and
// must not wait for the next restart to be continued.
func TestWorker_ContinuesARunWhoseExecutionEndedWithoutAnOutcome(t *testing.T) {
	queue := newFakeQueue()
	queue.add("unlucky", model.RuntimeStatePending)
	executor := newFakeRunExecutor(queue)
	executor.failures = map[string]int{"unlucky": 1}
	worker := NewWorker(queue, &fakePlugin{}, executor, 5*time.Millisecond, 0)
	worker.retryAfter = 20 * time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		require.NoError(t, <-done)
	})

	executor.release <- struct{}{}
	<-executor.finished
	assert.Equal(t, model.RuntimeStateRunning, queue.state("unlucky"), "the failed execution leaves the run as it is")
	// Garbage collection must not take the run's attempts meanwhile.
	queue.mutex.Lock()
	queue.withAttempts = []string{"unlucky"}
	queue.mutex.Unlock()
	assert.Empty(t, worker.CollectGarbage(ctx).Settled)

	executor.release <- struct{}{}
	<-executor.finished
	assert.Equal(t, []string{"unlucky", "unlucky"}, executor.startedRuns(), "the run is continued, by the same worker")
	require.Eventually(t, func() bool { return queue.state("unlucky") == model.RuntimeStateSucceeded }, time.Second, time.Millisecond)
}

// The list of pending runs is read before a slot is taken. A run on it can
// have been finished meanwhile by an execution that was just ending. It is
// not executed again, and not queued to be continued over and over.
func TestWorker_DoesNotExecuteARunThatIsOverByTheTimeItHasASlot(t *testing.T) {
	queue := newFakeQueue()
	queue.add("finished-meanwhile", model.RuntimeStateSucceeded)
	queue.add("pending", model.RuntimeStatePending)
	queue.staleAsPending = []string{"finished-meanwhile"}
	executor := newFakeRunExecutor(queue)
	worker := NewWorker(queue, &fakePlugin{}, executor, 5*time.Millisecond, 0)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		require.NoError(t, <-done)
	})

	executor.release <- struct{}{}
	<-executor.finished
	require.Eventually(t, func() bool { return queue.state("pending") == model.RuntimeStateSucceeded }, time.Second, time.Millisecond)
	// Several more polls see the stale entry.
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, []string{"pending"}, executor.startedRuns(), "a run that was over was executed again")
	worker.mutex.Lock()
	defer worker.mutex.Unlock()
	assert.Empty(t, worker.unfinished)
}

func TestWorker_FinishesARunStoppedBeforeItStarted(t *testing.T) {
	queue := newFakeQueue()
	executor := newFakeRunExecutor(queue)
	startWorker(t, queue, &fakePlugin{}, executor, 0)
	// Stopped while still pending, with the worker running: nothing is
	// executing it and nothing of it was ever started.
	time.Sleep(20 * time.Millisecond)
	queue.add("stopped-early", model.RuntimeStateCancelling)

	require.Eventually(t, func() bool { return queue.state("stopped-early") == model.RuntimeStateCanceled }, time.Second, time.Millisecond)
	assert.Empty(t, executor.startedRuns())
}
