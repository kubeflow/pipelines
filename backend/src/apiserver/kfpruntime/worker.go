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
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
)

// DefaultConcurrentRuns bounds the runs in flight. How many workloads run at
// once is bounded separately, by the executor's capacity.
const DefaultConcurrentRuns = 16

// RunExecutor executes one run to completion and records its outcome.
type RunExecutor interface {
	Execute(ctx context.Context, runID string) error
	// Settle releases what a run that is over still holds: attempts whose
	// workload could not be stopped or cleaned up, and its workspace. It
	// returns how many attempts it released.
	Settle(ctx context.Context, runID string) (int, error)
}

// RunQueue is the worker's view of the stored runs.
type RunQueue interface {
	ListRunIDsInState(states ...model.RuntimeState) ([]string, error)
	SetRunState(ctx context.Context, runID string, state apiv2.RuntimeState, message string) error
	// ListRunIDsWithWorkspace returns the runs whose workspace has not been
	// cleaned up.
	ListRunIDsWithWorkspace() ([]string, error)
	// ListRunIDsWithAttempts returns the runs with attempts that were not
	// finished.
	ListRunIDsWithAttempts() ([]string, error)
	// Executor returns the type of the executor the run was started with,
	// or "" for a run that no worker has started.
	Executor(runID string) (string, error)
}

// WorkerExecutor is what a Worker needs of the executor its runs use: its
// type, to tell the runs another executor started, and to start and shut it
// down. Every runtime.WorkloadExecutorPlugin is one.
type WorkerExecutor interface {
	Type() string
	Start(ctx context.Context) error
	Shutdown(ctx context.Context) error
}

// Worker executes the pending runs it finds in the database. Exactly one
// worker may serve an installation: nothing yet stops two from executing the
// same run.
type Worker struct {
	runs     RunQueue
	executor WorkerExecutor
	execute  RunExecutor
	interval time.Duration
	maxRuns  int

	mutex    sync.Mutex
	inFlight map[string]bool
	// continuing holds the interrupted runs that wait to be continued.
	continuing map[string]bool
	// unfinished holds the runs whose execution ended without an outcome,
	// with the time from which each is continued.
	unfinished map[string]time.Time
	// retryAfter is how long such a run waits.
	retryAfter time.Duration
	// lock is the worker's claim to its installation, or nil.
	lock *WorkerLock
	// collecting serializes garbage collection.
	collecting sync.Mutex
}

// unfinishedRun reports whether the run is still one to execute: pending,
// running or being stopped. When that cannot be told, it is taken to be.
func (w *Worker) unfinishedRun(runID string) bool {
	unfinished, err := w.runs.ListRunIDsInState(model.RuntimeStatePending, model.RuntimeStateRunning, model.RuntimeStateCancelling)
	if err != nil {
		return true
	}
	for _, candidate := range unfinished {
		if candidate == runID {
			return true
		}
	}
	return false
}

// Holding makes the worker keep the claim to its installation for as long as
// it runs, and returns the worker.
func (w *Worker) Holding(lock *WorkerLock) *Worker {
	w.lock = lock
	return w
}

// unfinishedRunRetry is how long a run whose execution ended without an
// outcome waits before it is continued.
const unfinishedRunRetry = 30 * time.Second

// dueAgain returns, and forgets, the unfinished runs whose pause is over.
func (w *Worker) dueAgain() []string {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	var due []string
	for runID, from := range w.unfinished {
		if !time.Now().Before(from) {
			due = append(due, runID)
			delete(w.unfinished, runID)
		}
	}
	sort.Strings(due)
	return due
}

// CheckUnfinishedRuns reports why this worker must not start over the runs
// that are unfinished, or nil: see othersRuns. Run checks it as well. A
// server asks before it starts anything else, so that the reason is the
// last thing it prints and nothing of it listens meanwhile.
//
// A pending run counts too: it can have been started by a worker that
// stopped before it recorded the run as running.
func (w *Worker) CheckUnfinishedRuns() error {
	unfinished, err := w.runs.ListRunIDsInState(model.RuntimeStatePending, model.RuntimeStateRunning, model.RuntimeStateCancelling)
	if err != nil {
		return err
	}
	return w.othersRuns(unfinished)
}

// othersRuns returns an error that names those of the unfinished runs that
// another executor started, or nil when there are none.
//
// Such a run's workloads are that executor's: this one cannot find them,
// wait for them or stop them, so it can neither continue the run nor end
// it. The worker does not start over them, and changes nothing about them.
// Started again with the executor they belong to, the installation
// continues them; a worker that failed them instead would make a mistyped
// executor setting cost every run that was in flight.
func (w *Worker) othersRuns(unfinished []string) error {
	var others []string
	for _, runID := range unfinished {
		started, err := w.runs.Executor(runID)
		if err != nil {
			return err
		}
		if started != "" && started != w.executor.Type() {
			others = append(others, fmt.Sprintf("%s (%s)", runID, started))
		}
	}
	if len(others) == 0 {
		return nil
	}
	return fmt.Errorf("%d unfinished runs were started with another executor than %s, which cannot continue or stop them: %s. Start with the executor they belong to, let them finish or terminate them there, and then start with %s. Nothing about them was changed",
		len(others), w.executor.Type(), strings.Join(others, ", "), w.executor.Type())
}

// NewWorker returns a Worker that polls for pending runs every interval and
// executes at most maxRuns at a time.
func NewWorker(runs RunQueue, executor WorkerExecutor, execute RunExecutor, interval time.Duration, maxRuns int) *Worker {
	if maxRuns <= 0 {
		maxRuns = DefaultConcurrentRuns
	}
	return &Worker{
		runs: runs, executor: executor, execute: execute, interval: interval, maxRuns: maxRuns,
		inFlight: map[string]bool{}, unfinished: map[string]time.Time{}, retryAfter: unfinishedRunRetry,
	}
}

// Run serves runs until ctx is canceled. It returns an error only when the
// worker cannot start, for example because the executor's backend is
// unreachable.
func (w *Worker) Run(ctx context.Context) error {
	// The claim to the installation is given up when the worker has let go
	// of its runs, and not before.
	defer w.lock.Release()
	// The runs a previous worker was executing when it stopped are
	// continued from where they are, before any new run is admitted: their
	// workloads may still be running and already use the executor's capacity.
	interrupted, err := w.runs.ListRunIDsInState(model.RuntimeStateRunning, model.RuntimeStateCancelling)
	if err != nil {
		return err
	}
	// Before anything is started or changed.
	if err := w.CheckUnfinishedRuns(); err != nil {
		return err
	}
	if err := w.executor.Start(ctx); err != nil {
		return fmt.Errorf("the %s executor cannot start: %w", w.executor.Type(), err)
	}
	// With nothing executing yet, what finished runs still hold can only be
	// left over.
	w.mutex.Lock()
	w.continuing = map[string]bool{}
	for _, runID := range interrupted {
		w.continuing[runID] = true
	}
	w.mutex.Unlock()
	if report := w.CollectGarbage(ctx); len(report.Settled)+len(report.Kept) > 0 {
		glog.Infof("Garbage collection at start: %s", report)
	}

	capacity := make(chan struct{}, w.maxRuns)
	var running sync.WaitGroup
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		w.cancelIdleRuns(ctx, interrupted)
		pending, err := w.runs.ListRunIDsInState(model.RuntimeStatePending)
		if err != nil {
			glog.Errorf("Failed to list pending runs; retrying: %v", err)
		}
		start := func(runID string) bool {
			if !w.admit(runID, capacity) {
				return false
			}
			if !w.unfinishedRun(runID) {
				// The list this run came from is older than its slot: an
				// execution that was just ending may have finished it
				// since. A run that is over is not executed again.
				w.release(runID, capacity)
				return true
			}
			running.Add(1)
			go func() {
				defer running.Done()
				defer w.release(runID, capacity)
				err := w.execute.Execute(ctx, runID)
				if err == nil {
					// Whatever pause was pending for it is moot.
					w.mutex.Lock()
					delete(w.unfinished, runID)
					w.mutex.Unlock()
				}
				if err != nil && ctx.Err() == nil {
					// The run is still recorded as running, and nothing
					// else would pick it up before the next start. It is
					// continued from where it is, after a pause.
					glog.Errorf("Run %s is unfinished and will be continued in %s: %v", runID, w.retryAfter, err)
					w.mutex.Lock()
					w.unfinished[runID] = time.Now().Add(w.retryAfter)
					w.mutex.Unlock()
				}
			}()
			return true
		}
		interrupted = append(interrupted, w.dueAgain()...)
		var waiting []string
		for _, runID := range interrupted {
			if !start(runID) {
				waiting = append(waiting, runID)
			}
		}
		interrupted = waiting
		w.mutex.Lock()
		w.continuing = map[string]bool{}
		for _, runID := range interrupted {
			w.continuing[runID] = true
		}
		w.mutex.Unlock()
		// What was already executing comes first: its workloads may be
		// running and hold the executor's capacity.
		if len(interrupted) == 0 {
			for _, runID := range pending {
				// A run whose execution failed before it was recorded as
				// running is still pending. It waits out its pause like any
				// other run that is to be continued.
				w.mutex.Lock()
				_, paused := w.unfinished[runID]
				w.mutex.Unlock()
				if !paused {
					start(runID)
				}
			}
		}
		select {
		case <-ctx.Done():
			// Stop admitting and let in-flight runs observe the cancellation.
			// Their workloads keep running; the next worker continues them.
			running.Wait()
			return w.executor.Shutdown(context.WithoutCancel(ctx))
		case <-ticker.C:
		}
	}
}

// cancelIdleRuns finishes the runs that were stopped while nothing was
// executing them, typically before they started. A run in flight is finished
// by its coordinator instead.
func (w *Worker) cancelIdleRuns(ctx context.Context, interrupted []string) {
	canceling, err := w.runs.ListRunIDsInState(model.RuntimeStateCancelling)
	if err != nil {
		glog.Errorf("Failed to list runs being stopped; retrying: %v", err)
		return
	}
	// A run that was being executed may have workloads to stop: it is
	// finished by continuing it, not here.
	toContinue := map[string]bool{}
	for _, runID := range interrupted {
		toContinue[runID] = true
	}
	for _, runID := range canceling {
		w.mutex.Lock()
		_, unfinished := w.unfinished[runID]
		executing := w.inFlight[runID] || unfinished
		w.mutex.Unlock()
		if executing || toContinue[runID] {
			continue
		}
		if err := w.runs.SetRunState(ctx, runID, apiv2.RuntimeState_CANCELED, "terminated"); err != nil {
			glog.Errorf("Failed to record run %s as canceled; retrying: %v", runID, err)
		}
	}
}

// admit reserves a slot for the run unless it is already in flight or the
// worker is at capacity.
func (w *Worker) admit(runID string, capacity chan struct{}) bool {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	if w.inFlight[runID] {
		return false
	}
	select {
	case capacity <- struct{}{}:
		w.inFlight[runID] = true
		return true
	default:
		return false
	}
}

func (w *Worker) release(runID string, capacity chan struct{}) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	delete(w.inFlight, runID)
	<-capacity
}

// GarbageReport is what a garbage collection did.
type GarbageReport struct {
	// Settled lists the runs whose leftovers were all released.
	Settled []string `json:"settled"`
	// Kept maps each run that still holds something to the reason.
	Kept map[string]string `json:"kept"`
	// Attempts is the number of attempts released.
	Attempts int `json:"attempts"`
}

func (r GarbageReport) String() string {
	return fmt.Sprintf("%d runs settled, %d attempts released, %d runs still hold resources", len(r.Settled), r.Attempts, len(r.Kept))
}

// CollectGarbage releases what runs that are over still hold: workloads and
// staged files of attempts that could not be stopped or cleaned up when the
// run ended, and workspaces whose cleanup failed. A run keeps its tasks, logs
// and outcome; only resources are released.
//
// Runs that are pending, being executed, or waiting to be continued are left
// alone. It is safe to call at any time and as often as wanted.
func (w *Worker) CollectGarbage(ctx context.Context) GarbageReport {
	// One collection at a time. Two that settle the same attempt would both
	// fetch its log, and the one that comes second, after the workload's
	// files are gone, would replace the retained log with an empty one.
	w.collecting.Lock()
	defer w.collecting.Unlock()
	report := GarbageReport{Settled: []string{}, Kept: map[string]string{}}
	withAttempts, err := w.runs.ListRunIDsWithAttempts()
	if err != nil {
		report.Kept["(all runs)"] = err.Error()
		return report
	}
	withWorkspace, err := w.runs.ListRunIDsWithWorkspace()
	if err != nil {
		report.Kept["(all runs)"] = err.Error()
		return report
	}
	unfinished, err := w.runs.ListRunIDsInState(model.RuntimeStatePending, model.RuntimeStateRunning, model.RuntimeStateCancelling)
	if err != nil {
		report.Kept["(all runs)"] = err.Error()
		return report
	}
	skip := map[string]bool{}
	for _, runID := range unfinished {
		skip[runID] = true
	}
	w.mutex.Lock()
	for runID := range w.inFlight {
		skip[runID] = true
	}
	for runID := range w.continuing {
		skip[runID] = true
	}
	for runID := range w.unfinished {
		skip[runID] = true
	}
	w.mutex.Unlock()

	for _, runID := range append(withAttempts, withWorkspace...) {
		if skip[runID] {
			continue
		}
		// Listed for both its attempts and its workspace: once is enough.
		skip[runID] = true
		released, err := w.execute.Settle(ctx, runID)
		report.Attempts += released
		if err != nil {
			report.Kept[runID] = err.Error()
			continue
		}
		report.Settled = append(report.Settled, runID)
	}
	return report
}
