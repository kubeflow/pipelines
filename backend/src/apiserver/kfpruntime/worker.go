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

// DefaultConcurrentRuns bounds runs in flight; the executor's capacity bounds
// workloads.
const DefaultConcurrentRuns = 16

// RunExecutor executes one run to completion and records its outcome.
type RunExecutor interface {
	Execute(ctx context.Context, runID string) error
	// Settle releases what a finished run still holds and returns how many
	// attempts it released.
	Settle(ctx context.Context, runID string) (int, error)
}

// RunQueue is the worker's view of the stored runs.
type RunQueue interface {
	ListRunIDsInState(states ...model.RuntimeState) ([]string, error)
	SetRunState(ctx context.Context, runID string, state apiv2.RuntimeState, message string) error
	// ListRunIDsWithWorkspace returns runs whose workspace is not cleaned up.
	ListRunIDsWithWorkspace() ([]string, error)
	// ListRunIDsWithAttempts returns runs with unfinished attempts.
	ListRunIDsWithAttempts() ([]string, error)
	// Executor returns the run's executor type, or "" if no worker started it.
	Executor(runID string) (string, error)
}

// WorkerExecutor is the part of runtime.WorkloadExecutorPlugin a Worker needs.
type WorkerExecutor interface {
	Type() string
	Start(ctx context.Context) error
	Shutdown(ctx context.Context) error
}

// Worker executes pending runs from the database. An installation may have only
// one: nothing stops two from executing the same run.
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
	// unfinished maps runs that ended without an outcome to when they are
	// continued.
	unfinished map[string]time.Time
	// retryAfter is how long such a run waits.
	retryAfter time.Duration
	// lock is the worker's claim to its installation, or nil.
	lock *WorkerLock
	// collecting serializes garbage collection.
	collecting sync.Mutex
}

// unfinishedRun reports whether the run still needs executing. If unknown, it
// is assumed to.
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

// Holding makes the worker keep its lock while it runs.
func (w *Worker) Holding(lock *WorkerLock) *Worker {
	w.lock = lock
	return w
}

// unfinishedRunRetry is the pause before continuing a run that ended without an
// outcome.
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

// CheckUnfinishedRuns reports why this worker must not start: see othersRuns.
// Servers call it before listening, so that the reason is the last thing
// printed.
func (w *Worker) CheckUnfinishedRuns() error {
	unfinished, err := w.runs.ListRunIDsInState(model.RuntimeStatePending, model.RuntimeStateRunning, model.RuntimeStateCancelling)
	if err != nil {
		return err
	}
	return w.othersRuns(unfinished)
}

// othersRuns returns an error naming unfinished runs that another executor
// started. This worker cannot find or stop their workloads, so it does not
// start. Failing them instead would let a mistyped setting destroy every run in
// flight.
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

// NewWorker returns a Worker that polls every interval and executes at most
// maxRuns at once.
func NewWorker(runs RunQueue, executor WorkerExecutor, execute RunExecutor, interval time.Duration, maxRuns int) *Worker {
	if maxRuns <= 0 {
		maxRuns = DefaultConcurrentRuns
	}
	return &Worker{
		runs: runs, executor: executor, execute: execute, interval: interval, maxRuns: maxRuns,
		inFlight: map[string]bool{}, unfinished: map[string]time.Time{}, retryAfter: unfinishedRunRetry,
	}
}

// Run serves runs until ctx is canceled. It returns an error only if it cannot
// start.
func (w *Worker) Run(ctx context.Context) error {
	// Released only after the worker has let go of its runs.
	defer w.lock.Release()
	// Continue interrupted runs before admitting new ones: their workloads may
	// still use the executor's capacity.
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
	// Nothing is executing yet, so whatever finished runs hold is left over.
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
				// The run may have finished since the list was read.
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
					// Nothing else would continue this run before a restart.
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
		// Interrupted runs first: their workloads may hold capacity.
		if len(interrupted) == 0 {
			for _, runID := range pending {
				// This run failed before it was recorded as running, so it is
				// still pending. It waits like the others.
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
			// Workloads keep running; the next worker continues them.
			running.Wait()
			return w.executor.Shutdown(context.WithoutCancel(ctx))
		case <-ticker.C:
		}
	}
}

// cancelIdleRuns finishes stopped runs that nothing is executing. Runs in
// flight are finished by their coordinator.
func (w *Worker) cancelIdleRuns(ctx context.Context, interrupted []string) {
	canceling, err := w.runs.ListRunIDsInState(model.RuntimeStateCancelling)
	if err != nil {
		glog.Errorf("Failed to list runs being stopped; retrying: %v", err)
		return
	}
	// These may have workloads to stop, so they are continued instead.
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

// admit reserves a slot unless the run is in flight or the worker is full.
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

// CollectGarbage releases the workloads, staged files and workspaces that
// finished runs still hold. Their tasks, logs and outcomes are kept. It is safe
// to call at any time.
func (w *Worker) CollectGarbage(ctx context.Context) GarbageReport {
	// Two collections settling one attempt could replace its log with an empty
	// one.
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
