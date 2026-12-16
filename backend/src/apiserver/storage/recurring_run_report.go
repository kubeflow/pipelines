// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package storage

import (
	"context"
	"database/sql"
	"errors"

	sq "github.com/Masterminds/squirrel"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

// DeletedScheduledWorkflowGeneration permanently fences reports for a deleted
// resource. Kubernetes never reuses its UID, even if its name is recreated.
const DeletedScheduledWorkflowGeneration int64 = -1

// ChangeJobModeAtGeneration persists the generation returned by the Kubernetes
// patch together with the requested mode. Even a mode that already matches must
// advance the fence, and older patch completions must not undo newer changes.
func (s *JobStore) ChangeJobModeAtGeneration(id string, enabled bool, generation int64) error {
	if generation < DeletedScheduledWorkflowGeneration || (generation == DeletedScheduledWorkflowGeneration && enabled) {
		return util.NewInvalidInputError("Invalid ScheduledWorkflow generation %d", generation)
	}
	buildUpdate := func() (sq.UpdateBuilder, error) {
		return jobModeUpdate(s.dbDialect, enabled, s.time.Now().Unix()), nil
	}
	return s.updateJobAtGeneration(context.Background(), id, generation, buildUpdate, nil)
}

func jobModeUpdate(d dialect.DBDialect, enabled bool, updatedAt int64) sq.UpdateBuilder {
	q := d.QuoteIdentifier
	return d.QueryBuilder().Update(q("jobs")).SetMap(sq.Eq{
		q("Enabled"):        enabled,
		q("UpdatedAtInSec"): updatedAt,
	})
}

// updateJobAtGeneration serializes reports and mode changes across API-server
// replicas. Lock the job first, matching scheduling claims and deletion, so lazy
// fence creation is serialized and cannot leave an orphan after job deletion.
// Generation zero preserves legacy reports only until a real generation arrives.
func (s *JobStore) updateJobAtGeneration(ctx context.Context, id string, generation int64, buildUpdate func() (sq.UpdateBuilder, error), guard func(context.Context) (bool, error)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to start recurring-run report transaction")
	}
	defer tx.Rollback()
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	query, args, err := qb.Select(q("UUID")).From(q("jobs")).Where(sq.Eq{q("UUID"): id}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build recurring-run report lock")
	}
	var jobID string
	if err = tx.QueryRowContext(ctx, s.dbDialect.SelectForUpdate(query), args...).Scan(&jobID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return util.NewResourceNotFoundError("Recurring run", id)
		}
		return util.NewInternalServerError(err, "Failed to lock recurring run %s", id)
	}
	if updated, err := updateLockedJobAtGeneration(ctx, tx, s.dbDialect, id, generation, buildUpdate, guard); !updated || err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return util.NewInternalServerError(err, "Failed to commit recurring-run report %s", id)
	}
	return nil
}

// updateLockedJobAtGeneration requires the caller to hold the jobs row lock
// and to read the fence at or after acquiring that lock.
func updateLockedJobAtGeneration(ctx context.Context, tx *sql.Tx, d dialect.DBDialect, id string, generation int64, buildUpdate func() (sq.UpdateBuilder, error), guard func(context.Context) (bool, error)) (bool, error) {
	q := d.QuoteIdentifier
	qb := d.QueryBuilder()
	query, args, err := qb.Select(q("Generation")).From(q("recurring_run_report_states")).Where(sq.Eq{q("JobUUID"): id}).ToSql()
	if err != nil {
		return false, util.NewInternalServerError(err, "Failed to build recurring-run report-state query")
	}
	var current int64
	// A locking read here would gap-lock absent state rows across different jobs.
	err = tx.QueryRowContext(ctx, query, args...).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, util.NewInternalServerError(err, "Failed to read recurring-run report state %s", id)
	}
	if current == DeletedScheduledWorkflowGeneration || (generation != DeletedScheduledWorkflowGeneration && generation < current) {
		return false, nil
	}
	if guard != nil {
		matches, err := guard(ctx)
		if err != nil || !matches {
			return false, err
		}
	}
	update, err := buildUpdate()
	if err != nil {
		return false, err
	}
	query, args, err = d.Upsert("recurring_run_report_states", []string{"JobUUID"}, true, []string{"Generation"}).
		Columns(q("JobUUID"), q("Generation")).Values(id, generation).ToSql()
	if err != nil {
		return false, util.NewInternalServerError(err, "Failed to build recurring-run report-state update")
	}
	if _, err = tx.ExecContext(ctx, query, args...); err != nil {
		return false, util.NewInternalServerError(err, "Failed to save recurring-run report state %s", id)
	}
	query, args, err = update.Where(sq.Eq{q("UUID"): id}).ToSql()
	if err != nil {
		return false, util.NewInternalServerError(err, "Failed to build recurring-run update")
	}
	if _, err = tx.ExecContext(ctx, query, args...); err != nil {
		return false, util.NewInternalServerError(err, "Failed to update recurring run %s", id)
	}
	return true, nil
}
