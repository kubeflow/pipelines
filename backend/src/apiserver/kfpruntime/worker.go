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
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/golang/glog"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
)

// DefaultConcurrentRuns bounds the runs in flight. How many workloads run at
// once is bounded separately, by the executor's capacity.
const DefaultConcurrentRuns = 16

// RunExecutor executes one run to completion and records its outcome.
type RunExecutor interface {
	Execute(ctx context.Context, runID string) error
	// ReleaseWorkspace cleans up the workspace of a run that is over, if it
	// still has one.
	ReleaseWorkspace(ctx context.Context, runID string) error
}

// RunQueue is the worker's view of the stored runs.
type RunQueue interface {
	ListRunIDsInState(states ...model.RuntimeState) ([]string, error)
	ListAttempts(runID string) ([]*model.RuntimeTask, error)
	FinishAttempt(taskID, attemptID string) error
	SetRunState(ctx context.Context, runID string, state apiv2.RuntimeState, message string) error
	// ListRunIDsWithWorkspace returns the runs whose workspace has not been
	// cleaned up.
	ListRunIDsWithWorkspace() ([]string, error)
}

// Worker executes the pending runs it finds in the database. Exactly one
// worker may serve an installation: nothing yet stops two from executing the
// same run.
type Worker struct {
	runs     RunQueue
	executor runtime.WorkloadExecutorPlugin
	execute  RunExecutor
	interval time.Duration
	maxRuns  int

	mutex    sync.Mutex
	inFlight map[string]bool
}

// NewWorker returns a Worker that polls for pending runs every interval and
// executes at most maxRuns at a time.
func NewWorker(runs RunQueue, executor runtime.WorkloadExecutorPlugin, execute RunExecutor, interval time.Duration, maxRuns int) *Worker {
	if maxRuns <= 0 {
		maxRuns = DefaultConcurrentRuns
	}
	return &Worker{runs: runs, executor: executor, execute: execute, interval: interval, maxRuns: maxRuns, inFlight: map[string]bool{}}
}

// Run serves runs until ctx is canceled. It returns an error only when the
// worker cannot start, for example because the executor's backend is
// unreachable.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.executor.Start(ctx); err != nil {
		return fmt.Errorf("the %s executor cannot start: %w", w.executor.Type(), err)
	}
	if err := w.failInterruptedRuns(ctx); err != nil {
		return err
	}
	w.releaseWorkspaces(ctx)

	capacity := make(chan struct{}, w.maxRuns)
	var running sync.WaitGroup
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		w.cancelIdleRuns(ctx)
		pending, err := w.runs.ListRunIDsInState(model.RuntimeStatePending)
		if err != nil {
			glog.Errorf("Failed to list pending runs; retrying: %v", err)
		}
		for _, runID := range pending {
			if !w.admit(runID, capacity) {
				continue
			}
			running.Add(1)
			go func() {
				defer running.Done()
				defer w.release(runID, capacity)
				if err := w.execute.Execute(ctx, runID); err != nil && ctx.Err() == nil {
					glog.Errorf("Run %s is unfinished because its outcome could not be recorded: %v", runID, err)
				}
			}()
		}
		select {
		case <-ctx.Done():
			// Stop admitting and let in-flight runs observe the cancellation.
			// Their workloads keep running; the next start handles them.
			running.Wait()
			return w.executor.Shutdown(context.WithoutCancel(ctx))
		case <-ticker.C:
		}
	}
}

// cancelIdleRuns finishes the runs that were stopped while nothing was
// executing them, typically before they started. A run in flight is finished
// by its coordinator instead.
func (w *Worker) cancelIdleRuns(ctx context.Context) {
	canceling, err := w.runs.ListRunIDsInState(model.RuntimeStateCancelling)
	if err != nil {
		glog.Errorf("Failed to list runs being stopped; retrying: %v", err)
		return
	}
	for _, runID := range canceling {
		w.mutex.Lock()
		executing := w.inFlight[runID]
		w.mutex.Unlock()
		if executing {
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

// failInterruptedRuns settles the runs a previous worker left running.
//
// Resuming a run mid-pipeline is not implemented, so the run is failed rather
// than replayed. Each attempt it left behind is located through the executor
// and stopped, so that no workload keeps running for a failed run; an attempt
// that cannot be settled keeps its row for a later start.
func (w *Worker) failInterruptedRuns(ctx context.Context) error {
	interrupted, err := w.runs.ListRunIDsInState(model.RuntimeStateRunning)
	if err != nil {
		return err
	}
	for _, runID := range interrupted {
		attempts, err := w.runs.ListAttempts(runID)
		if err != nil {
			return err
		}
		for _, attempt := range attempts {
			if err := w.settle(ctx, attempt); err != nil {
				glog.Warningf("Attempt of task %s in interrupted run %s is kept for a later start: %v", attempt.TaskUUID, runID, err)
			}
		}
		message := "the worker stopped while the run was executing; the run was not resumed. Create a new run"
		if err := w.runs.SetRunState(ctx, runID, apiv2.RuntimeState_FAILED, message); err != nil {
			return err
		}
	}
	return nil
}

// releaseWorkspaces cleans up the workspaces that outlived their runs: of a
// run that was interrupted, or whose cleanup failed when it finished. It runs
// at start, when no run is executing, so every workspace found is unused.
func (w *Worker) releaseWorkspaces(ctx context.Context) {
	runIDs, err := w.runs.ListRunIDsWithWorkspace()
	if err != nil {
		glog.Errorf("Failed to list the workspaces to clean up; they are kept until the next start: %v", err)
		return
	}
	for _, runID := range runIDs {
		if err := w.execute.ReleaseWorkspace(ctx, runID); err != nil {
			glog.Warningf("The workspace of run %s is kept until the next start: %v", runID, err)
		}
	}
}

// settle stops and releases whatever workload an attempt left behind, then
// removes its row.
func (w *Worker) settle(ctx context.Context, attempt *model.RuntimeTask) error {
	if attempt.AttemptUUID == nil {
		return fmt.Errorf("it has no attempt identity to locate a workload by")
	}
	identity := runtime.TaskAttemptIdentity{RunID: attempt.RunUUID, TaskID: attempt.TaskUUID, AttemptID: *attempt.AttemptUUID}
	var reference *runtime.ExecutionReference
	if attempt.ExecutionReference != nil {
		reference = &runtime.ExecutionReference{}
		if err := json.Unmarshal([]byte(*attempt.ExecutionReference), reference); err != nil {
			return fmt.Errorf("its execution reference is unreadable: %w", err)
		}
	}
	if recoverer, ok := w.executor.(runtime.LostTaskRecoverer); ok {
		recovered, err := recoverer.Recover(ctx, identity, reference)
		if err != nil {
			return err
		}
		switch recovered.State {
		case runtime.RecoveryStopped:
			reference = nil
		case runtime.RecoveryUnknown:
			return fmt.Errorf("the executor cannot tell whether its workload still exists")
		default:
			if recovered.Reference != nil {
				reference = recovered.Reference
			}
		}
	}
	if reference != nil {
		cancellation, err := w.executor.Cancel(ctx, *reference)
		if err != nil {
			return err
		}
		if cancellation.State != runtime.TerminationConfirmed {
			return fmt.Errorf("its workload has not stopped yet (%s)", cancellation.State)
		}
		if err := w.executor.Cleanup(ctx, *reference); err != nil {
			return err
		}
	}
	return w.runs.FinishAttempt(identity.TaskID, identity.AttemptID)
}
