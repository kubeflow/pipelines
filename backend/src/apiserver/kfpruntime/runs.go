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

// Package kfpruntime runs the KFP-owned runtime (KEP-15214) inside the API
// server: a worker that executes the runs stored in the database.
package kfpruntime

import (
	"context"
	"fmt"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/coordinator"
	"google.golang.org/protobuf/encoding/protojson"
)

// Runs is the coordinator's durable state, kept in the API server's database.
type Runs struct {
	*storage.RuntimeStore
	runs storage.RunStoreInterface
	time util.TimeInterface
}

// NewRuns returns the run state backed by the given stores.
func NewRuns(runs storage.RunStoreInterface, runtime *storage.RuntimeStore, time util.TimeInterface) *Runs {
	return &Runs{RuntimeStore: runtime, runs: runs, time: time}
}

// PipelineJob returns the validated job that CreateRun stored with the run.
func (r *Runs) PipelineJob(_ context.Context, runID string) (*pipelinespec.PipelineJob, error) {
	run, err := r.runs.GetRun(runID, false)
	if err != nil {
		return nil, err
	}
	job := &pipelinespec.PipelineJob{}
	if err := protojson.Unmarshal([]byte(run.PipelineRuntimeManifest), job); err != nil {
		return nil, fmt.Errorf("run %s has no readable pipeline job; it was not created for the KFP runtime: %w", runID, err)
	}
	return job, nil
}

// Attempts returns the run's attempts in flight, as the coordinator reads
// them when it continues a run.
func (r *Runs) Attempts(runID string) ([]coordinator.Attempt, error) {
	stored, err := r.ListAttempts(runID)
	if err != nil {
		return nil, err
	}
	attempts := make([]coordinator.Attempt, 0, len(stored))
	for _, row := range stored {
		if row.AttemptUUID == nil {
			continue
		}
		attempt := coordinator.Attempt{
			TaskID: row.TaskUUID, AttemptID: *row.AttemptUUID, Retry: int(row.RetryCount),
			RetryDecided: row.State == model.RuntimeTaskRetryDecided,
		}
		if row.ExecutionRequest != nil {
			attempt.Request = string(*row.ExecutionRequest)
		}
		if row.ExecutionReference != nil {
			attempt.Reference = string(*row.ExecutionReference)
		}
		if row.NextEligibleAtInSec != nil {
			attempt.NotBefore = time.Unix(*row.NextEligibleAtInSec, 0)
		}
		if row.FirstSubmittedAtInSec != nil {
			attempt.FirstSubmitted = time.Unix(*row.FirstSubmittedAtInSec, 0)
		}
		attempts = append(attempts, attempt)
	}
	return attempts, nil
}

// stateWriteAttempts bounds how often a state is written again because the
// run changed between reading and writing it.
const stateWriteAttempts = 5

// runStates maps the states the coordinator reports to stored run states.
var runStates = map[apiv2.RuntimeState]model.RuntimeState{
	apiv2.RuntimeState_RUNNING:   model.RuntimeStateRunning,
	apiv2.RuntimeState_SUCCEEDED: model.RuntimeStateSucceeded,
	apiv2.RuntimeState_FAILED:    model.RuntimeStateFailed,
	apiv2.RuntimeState_CANCELED:  model.RuntimeStateCanceled,
}

// CancelRequested reports whether the user asked to stop the run, which the
// API records as the canceling state.
func (r *Runs) CancelRequested(_ context.Context, runID string) (bool, error) {
	run, err := r.runs.GetRun(runID, false)
	if err != nil {
		return false, err
	}
	return run.State == model.RuntimeStateCancelling, nil
}

// SetRunState records a state transition. A final state records the finish
// time, which retention and the run list rely on.
func (r *Runs) SetRunState(_ context.Context, runID string, state apiv2.RuntimeState, message string) error {
	stored, ok := runStates[state]
	if !ok {
		return fmt.Errorf("the KFP runtime does not record run state %s", state)
	}
	// The API can change the run at any moment, to record a stop request for
	// example. The write therefore only applies to the run as it was read,
	// and the decision is made again when the run changed in between.
	for range stateWriteAttempts {
		run, err := r.runs.GetRun(runID, false)
		if err != nil {
			return err
		}
		if stored == model.RuntimeStateRunning && (run.State == model.RuntimeStateSucceeded || run.State == model.RuntimeStateFailed || run.State == model.RuntimeStateCanceled) {
			// A run that is over is not made a running one again, by
			// whoever picked it up from a list that was out of date.
			return fmt.Errorf("run %s is already %s and is not executed again", runID, run.State)
		}
		if stored == model.RuntimeStateRunning && run.State == model.RuntimeStateCancelling {
			// A stop request that arrived before the run started must survive
			// until the coordinator sees it.
			return nil
		}
		// Decided again for each read: the run may have changed.
		target, reason := stored, message
		if run.State == model.RuntimeStateCancelling && (target == model.RuntimeStateSucceeded || target == model.RuntimeStateFailed) {
			// The stop request was accepted, and the user was told so. The
			// coordinator did not see it in time to act on it, but an
			// accepted request is not answered with another outcome.
			target, reason = model.RuntimeStateCanceled, "the run was stopped as its last task ended"
		}
		asRead := run.State
		run.State = target
		run.Conditions = string(target.ToExecutionPhase())
		if target != model.RuntimeStateRunning {
			run.FinishedAtInSec = r.time.Now().Unix()
		}
		if target == model.RuntimeStateFailed || target == model.RuntimeStateCanceled {
			// A task the coordinator finished is already recorded. Whatever
			// is still running has nothing left to finish it.
			if err := r.FailRunningTasks(runID, run.FinishedAtInSec, reason); err != nil {
				return err
			}
		}
		written, err := r.runs.UpdateRunFromWorkflow(run, asRead, run.WorkflowRuntimeManifest, run.PipelineRuntimeManifest)
		if err != nil {
			return err
		}
		if written {
			if reason != "" {
				// Runs have no stored failure message. Task failures are
				// recorded on the task; this keeps the rest in the server log.
				glog.Warningf("Run %s is %s: %s", runID, target, reason)
			}
			return nil
		}
	}
	return fmt.Errorf("run %s changed %d times while its state %s was being recorded", runID, stateWriteAttempts, stored)
}
