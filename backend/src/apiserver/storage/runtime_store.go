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
	"slices"
	"sync/atomic"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RuntimeStore persists the KFP runtime's state: each run's executor and the
// attempts in flight.
//
// The KFP runtime (Runtime.Engine=kfp) executes pipelines without Argo
// Workflows. Runtime.Executor starts each task: "docker" as a container,
// "subprocess" as a host process.
type RuntimeStore struct {
	db *gorm.DB
	// tablesFound remembers that the tables exist.
	tablesFound atomic.Bool
}

// NewRuntimeStore returns a RuntimeStore over db.
func NewRuntimeStore(db *gorm.DB) *RuntimeStore {
	return &RuntimeStore{db: db}
}

// HasTables reports whether the KFP runtime has used the database. Only a
// server that runs the KFP runtime creates its tables, and it can do so while a
// server on Argo Workflows is running, so missing tables are looked up again on
// each call.
func (s *RuntimeStore) HasTables() (bool, error) {
	if s.tablesFound.Load() {
		return true, nil
	}
	// Unlike HasTable, GetTables reports a failed query.
	tables, err := s.db.Migrator().GetTables()
	if err != nil {
		return false, fmt.Errorf("look up the tables of the KFP runtime: %w", err)
	}
	for _, table := range []string{model.RuntimeRun{}.TableName(), model.RuntimeTask{}.TableName()} {
		if !slices.Contains(tables, table) {
			return false, nil
		}
	}
	s.tablesFound.Store(true)
	return true, nil
}

// Owns reports whether the run belongs to the KFP runtime rather than Argo
// Workflows, which may share the database.
func (s *RuntimeStore) Owns(runID string) (bool, error) {
	if exist, err := s.HasTables(); err != nil || !exist {
		return false, err
	}
	var count int64
	if err := s.db.Model(&model.RuntimeRun{}).Where(map[string]any{"RunUUID": runID}).Count(&count).Error; err != nil {
		return false, fmt.Errorf("look up the runtime of run %s: %w", runID, err)
	}
	return count > 0, nil
}

// ClaimRun records executorType for the run unless one is recorded, and returns
// the recorded one. A caller with another executor must not continue the run.
func (s *RuntimeStore) ClaimRun(runID, executorType string) (string, error) {
	if err := s.db.Model(&model.RuntimeRun{}).Where(map[string]any{"RunUUID": runID, "ExecutorType": ""}).
		Updates(map[string]any{"ExecutorType": executorType}).Error; err != nil {
		return "", fmt.Errorf("record the executor of run %s: %w", runID, err)
	}
	return s.Executor(runID)
}

// Executor returns the run's executor type, or "" if unclaimed.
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

// Workspace returns the run's requested provisioner and workspace reference,
// each "" if absent. A request without a reference is not provisioned yet or
// already cleaned up.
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

// SetWorkspaceReference records the workspace's reference. Pass "" only after
// cleanup.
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

// ListRunIDsWithWorkspace returns runs whose workspace is not cleaned up.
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

// StartAttempt records attemptID as the task's current attempt before launch,
// replacing any earlier one.
//
// retry is the number of retries used. request is what a worker needs to finish
// the attempt after a restart. notBefore is the earliest launch time of a
// retry.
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

// SetFirstSubmission records when the first attempt was submitted, unless
// already recorded: the time limit for retries counts from it. Stale attempts
// are ignored.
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

// eligibleAtInSec rounds up, so that a retry is never launched early.
func eligibleAtInSec(notBefore time.Time) int64 {
	eligibleAt := notBefore.Unix()
	if notBefore.Nanosecond() > 0 {
		eligibleAt++
	}
	return eligibleAt
}

// DecideRetry records that the attempt is over and will be retried, before
// anything is released. The attempt keeps its reference until StartAttempt
// replaces it. A stale attempt is rejected.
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

// SetAttemptReference records the workload's reference and marks the attempt
// running, unless its retry was decided. A stale attempt is rejected.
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

// FinishAttempt deletes the task's row once its result is recorded and its
// resources are released. Missing attempts succeed; a different current attempt
// is untouched.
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

// ListRunIDsWithAttempts returns runs with unfinished attempts.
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

// ListRunIDsInState returns the KFP runtime's runs in the given states, oldest
// first.
//
// The tables are queried separately: MySQL refuses to compare columns of
// different collations, which tables created at different times can have.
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

// runIDsPerQuery stays well under every database's parameter limit.
const runIDsPerQuery = 500
