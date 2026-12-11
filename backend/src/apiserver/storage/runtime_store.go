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
	"errors"
	"fmt"
	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"google.golang.org/protobuf/encoding/protojson"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RuntimeStore persists the coordination state of the KFP-owned runtime
// (KEP-15214): which executor runs a run, and the attempts in flight.
type RuntimeStore struct {
	db *gorm.DB
}

// NewRuntimeStore returns a RuntimeStore over db.
func NewRuntimeStore(db *gorm.DB) *RuntimeStore {
	return &RuntimeStore{db: db}
}

// Owns reports whether the run belongs to the KFP runtime. A run is the
// runtime's from its creation, by a record that is written with the run and
// deleted with it (RunStore.CreateRuntimeRun and DeleteRuntimeRun). A
// database can also hold runs that Argo Workflows executes; they have none.
func (s *RuntimeStore) Owns(runID string) (bool, error) {
	var count int64
	if err := s.db.Model(&model.RuntimeRun{}).Where(map[string]any{"RunUUID": runID}).Count(&count).Error; err != nil {
		return false, fmt.Errorf("look up the runtime of run %s: %w", runID, err)
	}
	return count > 0, nil
}

// ClaimRun records executorType as the executor of the run, unless one is
// already recorded, and returns the recorded executor. A caller configured
// with a different executor must not continue the run. Only a run of the
// runtime can be claimed.
func (s *RuntimeStore) ClaimRun(runID, executorType string) (string, error) {
	if err := s.db.Model(&model.RuntimeRun{}).Where(map[string]any{"RunUUID": runID, "ExecutorType": ""}).
		Updates(map[string]any{"ExecutorType": executorType}).Error; err != nil {
		return "", fmt.Errorf("record the executor of run %s: %w", runID, err)
	}
	var stored model.RuntimeRun
	err := s.db.Where(map[string]any{"RunUUID": runID}).First(&stored).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", fmt.Errorf("run %s was not created on the KFP runtime, or was deleted", runID)
	}
	if err != nil {
		return "", fmt.Errorf("read the executor of run %s: %w", runID, err)
	}
	return stored.ExecutorType, nil
}

// Executor returns the type of the executor the run was claimed for, or ""
// for a run that no worker has claimed. Unlike ClaimRun it records nothing.
func (s *RuntimeStore) Executor(runID string) (string, error) {
	var stored model.RuntimeRun
	err := s.db.Where(map[string]any{"RunUUID": runID}).First(&stored).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", fmt.Errorf("run %s was not created on the KFP runtime, or was deleted", runID)
	}
	if err != nil {
		return "", fmt.Errorf("read the executor of run %s: %w", runID, err)
	}
	return stored.ExecutorType, nil
}

// Workspace returns the provisioner the run requested a workspace from and
// the provisioner's reference to it. Either is "" when there is none: a
// request without a reference is a workspace not provisioned yet, or cleaned
// up already.
func (s *RuntimeStore) Workspace(runID string) (provisioner, reference string, err error) {
	var stored model.RuntimeRun
	err = s.db.Where(map[string]any{"RunUUID": runID}).First(&stored).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read the workspace of run %s: %w", runID, err)
	}
	if stored.WorkspaceProvisioner != nil {
		provisioner = *stored.WorkspaceProvisioner
	}
	if stored.WorkspaceReference != nil {
		reference = string(*stored.WorkspaceReference)
	}
	return provisioner, reference, nil
}

// SetWorkspaceReference records the provisioner's reference to the run's
// workspace. An empty reference removes it, which is done only after the
// workspace was cleaned up.
func (s *RuntimeStore) SetWorkspaceReference(runID, reference string) error {
	var stored any = gorm.Expr("NULL")
	if reference != "" {
		text := model.LargeText(reference)
		stored = &text
	}
	result := s.db.Model(&model.RuntimeRun{}).Where(map[string]any{"RunUUID": runID}).
		Updates(map[string]any{"WorkspaceReference": stored})
	if result.Error != nil {
		return fmt.Errorf("record the workspace reference of run %s: %w", runID, result.Error)
	}
	if result.RowsAffected == 0 && reference != "" {
		return fmt.Errorf("run %s has no runtime record to keep a workspace reference in", runID)
	}
	return nil
}

// ListRunIDsWithWorkspace returns the runs whose workspace has not been
// cleaned up.
func (s *RuntimeStore) ListRunIDsWithWorkspace() ([]string, error) {
	var runIDs []string
	err := s.db.Model(&model.RuntimeRun{}).
		Where(clause.Neq{Column: clause.Column{Name: "WorkspaceReference"}, Value: nil}).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "RunUUID"}}).
		Pluck("RunUUID", &runIDs).Error
	if err != nil {
		return nil, fmt.Errorf("list the runs with a workspace: %w", err)
	}
	return runIDs, nil
}

// StartAttempt makes attemptID the task's current attempt, in the submitting
// state, before its workload is launched. It replaces the row of an earlier
// attempt of the same task.
//
// retry is the number of retries the task has used, and request what a
// worker needs to finish the attempt after a restart: neither can be derived
// again once the task's inputs were resolved.
//
// notBefore is when a retry may be launched; the zero time means at once.
func (s *RuntimeStore) StartAttempt(runID, taskID, attemptID string, retry int, request string, notBefore time.Time) error {
	stored := model.LargeText(request)
	attempt := &model.RuntimeTask{
		TaskUUID: taskID, RunUUID: runID, AttemptUUID: &attemptID, State: model.RuntimeTaskSubmitting,
		RetryCount: int32(retry), ExecutionRequest: &stored,
	}
	if !notBefore.IsZero() {
		eligibleAt := eligibleAtInSec(notBefore)
		attempt.NextEligibleAtInSec = &eligibleAt
		attempt.State = model.RuntimeTaskBackoff
	}
	err := s.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "TaskUUID"}},
		DoUpdates: clause.AssignmentColumns([]string{"RunUUID", "AttemptUUID", "State", "RetryCount", "NextEligibleAtInSec", "ExecutionRequest", "ExecutionReference"}),
	}).Create(attempt).Error
	if err != nil {
		return fmt.Errorf("record attempt %s of task %s: %w", attemptID, taskID, err)
	}
	return nil
}

// SetFirstSubmission records when the task's first attempt was submitted, to
// the second, rounded down. A time that is recorded already is kept: the
// same attempt can be submitted again by a worker that takes over, and the
// time a retry policy allows for retries is counted from the first
// submission. Nothing is recorded for an attempt that is no longer the
// task's.
func (s *RuntimeStore) SetFirstSubmission(taskID, attemptID string, submittedAt time.Time) error {
	err := s.db.Model(&model.RuntimeTask{}).
		Where(map[string]any{"TaskUUID": taskID, "AttemptUUID": attemptID}).
		Where(clause.Eq{Column: clause.Column{Name: "FirstSubmittedAtInSec"}, Value: nil}).
		Updates(map[string]any{"FirstSubmittedAtInSec": submittedAt.Unix()}).Error
	if err != nil {
		return fmt.Errorf("record when task %s was first submitted: %w", taskID, err)
	}
	return nil
}

// eligibleAtInSec returns the second that is stored for when a retry may be
// launched. It is rounded up: rounded down, a worker that takes over would
// launch the retry up to a second early.
func eligibleAtInSec(notBefore time.Time) int64 {
	eligibleAt := notBefore.Unix()
	if notBefore.Nanosecond() > 0 {
		eligibleAt++
	}
	return eligibleAt
}

// DecideRetry records that the attempt is over and that the task is retried,
// before anything of the attempt is released: retry is the number of retries
// the task will then have used, notBefore when the retry may be launched.
// The attempt keeps its reference, by which what it holds is released, until
// StartAttempt replaces it with the retry's. A stale attempt is rejected.
func (s *RuntimeStore) DecideRetry(taskID, attemptID string, retry int, notBefore time.Time) error {
	result := s.db.Model(&model.RuntimeTask{}).
		Where(map[string]any{"TaskUUID": taskID, "AttemptUUID": attemptID}).
		Updates(map[string]any{"State": model.RuntimeTaskRetryDecided, "RetryCount": int32(retry), "NextEligibleAtInSec": eligibleAtInSec(notBefore)})
	if result.Error != nil {
		return fmt.Errorf("record the retry that follows attempt %s: %w", attemptID, result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("attempt %s of task %s: %w", attemptID, taskID, errStaleAttempt)
	}
	return nil
}

// errStaleAttempt reports a write for an attempt that is no longer current.
var errStaleAttempt = errors.New("the attempt is no longer the task's current attempt")

// IsStaleAttempt reports whether err rejected a write from a superseded
// attempt.
func IsStaleAttempt(err error) bool {
	return errors.Is(err, errStaleAttempt)
}

// SetAttemptReference records the executor's reference to the launched
// workload and marks the attempt running. An attempt whose retry was decided
// stays so: it is over, and the reference, found only after the decision,
// leads to what it holds. A stale attempt is rejected.
func (s *RuntimeStore) SetAttemptReference(taskID, attemptID, reference string) error {
	stored := model.LargeText(reference)
	state := clause.Column{Name: "State"}
	result := s.db.Model(&model.RuntimeTask{}).
		Where(map[string]any{"TaskUUID": taskID, "AttemptUUID": attemptID}).
		Updates(map[string]any{
			"ExecutionReference": &stored,
			"State": gorm.Expr("CASE WHEN ? = ? THEN ? ELSE ? END",
				state, string(model.RuntimeTaskRetryDecided), state, string(model.RuntimeTaskRunning)),
		})
	if result.Error != nil {
		return fmt.Errorf("record the execution reference of attempt %s: %w", attemptID, result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("attempt %s of task %s: %w", attemptID, taskID, errStaleAttempt)
	}
	return nil
}

// FinishAttempt deletes the task's runtime row once the attempt's result is
// recorded and its backend resources are released. Finishing an attempt that
// is already gone succeeds; a different current attempt is left untouched.
func (s *RuntimeStore) FinishAttempt(taskID, attemptID string) error {
	err := s.db.Where(map[string]any{"TaskUUID": taskID, "AttemptUUID": attemptID}).Delete(&model.RuntimeTask{}).Error
	if err != nil {
		return fmt.Errorf("delete the runtime row of attempt %s: %w", attemptID, err)
	}
	return nil
}

// ListAttempts returns the attempts of the run that have not been finished.
func (s *RuntimeStore) ListAttempts(runID string) ([]*model.RuntimeTask, error) {
	var attempts []*model.RuntimeTask
	if err := s.db.Where(map[string]any{"RunUUID": runID}).Order(clause.OrderByColumn{Column: clause.Column{Name: "TaskUUID"}}).Find(&attempts).Error; err != nil {
		return nil, fmt.Errorf("list the unfinished attempts of run %s: %w", runID, err)
	}
	return attempts, nil
}

// ListRunIDsWithAttempts returns the runs that have attempts that were not
// finished.
func (s *RuntimeStore) ListRunIDsWithAttempts() ([]string, error) {
	var runIDs []string
	err := s.db.Model(&model.RuntimeTask{}).Distinct().
		Order(clause.OrderByColumn{Column: clause.Column{Name: "RunUUID"}}).
		Pluck("RunUUID", &runIDs).Error
	if err != nil {
		return nil, fmt.Errorf("list the runs with unfinished attempts: %w", err)
	}
	return runIDs, nil
}

// ListRunIDsInState returns the runs of the KFP runtime in any of the given
// states, oldest first. Runs that were not registered with it, such as those
// Argo Workflows executes in the same database, are not its to touch.
//
// The two tables are asked one after the other, and the IDs compared here. A
// query that compared run_details.UUID with runtime_runs.RunUUID would be
// refused by MySQL wherever the two tables were created with different
// collations, as they are in a database that is older than the runtime's
// tables and whose default has changed since.
func (s *RuntimeStore) ListRunIDsInState(states ...model.RuntimeState) ([]string, error) {
	var inState []string
	err := s.db.Model(&model.Run{}).
		Where(map[string]any{"State": states}).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "CreatedAtInSec"}}).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "UUID"}}).
		Pluck("UUID", &inState).Error
	if err != nil {
		return nil, fmt.Errorf("list runs in states %v: %w", states, err)
	}
	owned := map[string]bool{}
	err = inChunksOfRunIDs(inState, func(chunk []string) error {
		var registered []string
		err := s.db.Model(&model.RuntimeRun{}).Where(map[string]any{"RunUUID": chunk}).Pluck("RunUUID", &registered).Error
		for _, runID := range registered {
			owned[runID] = true
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list runs in states %v: %w", states, err)
	}
	var runIDs []string
	for _, runID := range inState {
		if owned[runID] {
			runIDs = append(runIDs, runID)
		}
	}
	return runIDs, nil
}

// runIDsPerQuery is how many run IDs one query names, well under what any
// of the supported databases accepts as parameters of a statement.
const runIDsPerQuery = 500

// FailRunningTasks marks the run's tasks that are still running as failed
// with message. It is for a run that stopped being executed: the tasks have
// no executor left to finish them.
func (s *RuntimeStore) FailRunningTasks(runID string, finishedAtInSec int64, message string) error {
	// Encoded the way the task store writes the column.
	statusMetadata, err := protojson.Marshal(&apiv2.PipelineTask_StatusMetadata{Message: message})
	if err != nil {
		return err
	}
	err = s.db.Model(&model.Task{}).
		Where(map[string]any{"RunUUID": runID, "State": model.TaskStatus(apiv2.PipelineTask_RUNNING)}).
		Updates(map[string]any{
			"State":          model.TaskStatus(apiv2.PipelineTask_FAILED),
			"FinishedInSec":  finishedAtInSec,
			"StatusMetadata": string(statusMetadata),
		}).Error
	if err != nil {
		return fmt.Errorf("fail the running tasks of run %s: %w", runID, err)
	}
	return nil
}
