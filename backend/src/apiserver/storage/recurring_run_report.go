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
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

// DeletedScheduledWorkflowGeneration permanently fences reports for a deleted
// resource. Kubernetes never reuses its UID, even if its name is recreated.
const DeletedScheduledWorkflowGeneration int64 = -1

type observedReportState struct {
	generation int64
	enabled    bool
}

func observedFromScheduledWorkflow(swf *util.ScheduledWorkflow) *observedReportState {
	if swf == nil || swf.Status.ObservedGeneration <= 0 || swf.Status.ObservedGeneration != swf.Generation {
		return nil
	}
	return &observedReportState{
		generation: swf.Status.ObservedGeneration,
		enabled:    swf.Spec.Enabled,
	}
}

// ChangeJobModeAtGeneration persists the generation returned by the Kubernetes
// patch together with the requested mode. Even a mode that already matches must
// advance the fence, and older patch completions must not undo newer changes.
func (s *JobStore) ChangeJobModeAtGeneration(id string, enabled bool, generation int64) error {
	if generation < DeletedScheduledWorkflowGeneration || (generation == DeletedScheduledWorkflowGeneration && enabled) {
		return util.NewInvalidInputError("Invalid ScheduledWorkflow generation %d", generation)
	}
	var observed *observedReportState
	if generation == DeletedScheduledWorkflowGeneration {
		observed = &observedReportState{
			generation: DeletedScheduledWorkflowGeneration,
			enabled:    false,
		}
	}
	buildUpdate := func() (sq.UpdateBuilder, error) {
		return jobModeUpdate(s.dbDialect, enabled, s.time.Now().Unix()), nil
	}
	return s.updateReportedJobState(context.Background(), id, generation, observed, buildUpdate, nil)
}

func jobModeUpdate(d dialect.DBDialect, enabled bool, updatedAt int64) sq.UpdateBuilder {
	q := d.QuoteIdentifier
	return d.QueryBuilder().Update(q("jobs")).SetMap(sq.Eq{
		q("Enabled"):        enabled,
		q("UpdatedAtInSec"): updatedAt,
	})
}

// updateReportedJobState serializes reports and mode changes across API-server
// replicas. Lock the job first, matching scheduling claims and deletion, so lazy
// fence creation is serialized and cannot leave an orphan after job deletion.
// Generation zero preserves legacy reports only until a real generation arrives.
func (s *JobStore) updateReportedJobState(ctx context.Context, id string, generation int64, observed *observedReportState, buildUpdate func() (sq.UpdateBuilder, error), guard func(context.Context) (bool, error)) error {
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
	if updated, err := updateLockedJobWithObservedState(ctx, tx, s.dbDialect, id, generation, observed, buildUpdate, guard); !updated || err != nil {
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
	var observed *observedReportState
	if generation == DeletedScheduledWorkflowGeneration {
		observed = &observedReportState{
			generation: DeletedScheduledWorkflowGeneration,
			enabled:    false,
		}
	}
	return updateLockedJobWithObservedState(ctx, tx, d, id, generation, observed, buildUpdate, guard)
}

func updateLockedJobWithObservedState(ctx context.Context, tx *sql.Tx, d dialect.DBDialect, id string, generation int64, observed *observedReportState, buildUpdate func() (sq.UpdateBuilder, error), guard func(context.Context) (bool, error)) (bool, error) {
	q := d.QuoteIdentifier
	qb := d.QueryBuilder()
	query, args, err := qb.Select(q("Generation"), q("ObservedGeneration"), q("ObservedEnabled")).From(q("recurring_run_report_states")).Where(sq.Eq{q("JobUUID"): id}).ToSql()
	if err != nil {
		return false, util.NewInternalServerError(err, "Failed to build recurring-run report-state query")
	}
	var current, curObsGen int64
	var curObsEnabled sql.NullBool
	// A locking read here would gap-lock absent state rows across different jobs.
	err = tx.QueryRowContext(ctx, query, args...).Scan(&current, &curObsGen, &curObsEnabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, util.NewInternalServerError(err, "Failed to read recurring-run report state %s", id)
	}
	if current == DeletedScheduledWorkflowGeneration {
		// Allow an explicit missing-CR disable to populate missing observation state on a pre-upgrade fence.
		if generation != DeletedScheduledWorkflowGeneration || observed == nil || curObsEnabled.Valid {
			return false, nil
		}
	} else if generation != DeletedScheduledWorkflowGeneration && generation < current {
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
	nextObsGen := curObsGen
	nextObsEnabled := curObsEnabled
	if observed != nil {
		if generation == DeletedScheduledWorkflowGeneration || observed.generation > curObsGen || (observed.generation == curObsGen && !curObsEnabled.Valid) {
			nextObsGen = observed.generation
			nextObsEnabled = sql.NullBool{Bool: observed.enabled, Valid: true}
		}
	}
	query, args, err = d.Upsert("recurring_run_report_states", []string{"JobUUID"}, true, []string{"Generation", "ObservedGeneration", "ObservedEnabled"}).
		Columns(q("JobUUID"), q("Generation"), q("ObservedGeneration"), q("ObservedEnabled")).
		Values(id, generation, nextObsGen, nextObsEnabled).ToSql()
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

func (s *JobStore) recordObservedReportState(ctx context.Context, swf *util.ScheduledWorkflow) error {
	observed := observedFromScheduledWorkflow(swf)
	if observed == nil {
		return nil
	}
	id := string(swf.UID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to start recurring-run observed-state transaction")
	}
	defer tx.Rollback()
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	var jobID string
	lockQuery, lockArgs, err := qb.Select(q("UUID")).From(q("jobs")).Where(sq.Eq{q("UUID"): id}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build recurring-run lock")
	}
	if err = tx.QueryRowContext(ctx, s.dbDialect.SelectForUpdate(lockQuery), lockArgs...).Scan(&jobID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return util.NewInternalServerError(err, "Failed to lock recurring run %s", id)
	}
	var current, curObsGen int64
	var curObsEnabled sql.NullBool
	stateQuery, stateArgs, err := qb.Select(q("Generation"), q("ObservedGeneration"), q("ObservedEnabled")).From(q("recurring_run_report_states")).Where(sq.Eq{q("JobUUID"): id}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build recurring-run report-state query")
	}
	err = tx.QueryRowContext(ctx, stateQuery, stateArgs...).Scan(&current, &curObsGen, &curObsEnabled)
	hasRow := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return util.NewInternalServerError(err, "Failed to read recurring-run report state %s", id)
	}
	if hasRow && (current == DeletedScheduledWorkflowGeneration || observed.generation < curObsGen || (observed.generation == curObsGen && curObsEnabled.Valid)) {
		return nil
	}
	// Preserve the API mode fence on observation-only status reports; only persist
	// ObservedGeneration/ObservedEnabled without advancing Generation.
	nextGen := current
	if !hasRow {
		nextGen = 0
	}
	upsertQuery, upsertArgs, err := s.dbDialect.Upsert("recurring_run_report_states", []string{"JobUUID"}, true, []string{"Generation", "ObservedGeneration", "ObservedEnabled"}).
		Columns(q("JobUUID"), q("Generation"), q("ObservedGeneration"), q("ObservedEnabled")).
		Values(id, nextGen, observed.generation, sql.NullBool{Bool: observed.enabled, Valid: true}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build recurring-run observed-state update")
	}
	if _, err = tx.ExecContext(ctx, upsertQuery, upsertArgs...); err != nil {
		return util.NewInternalServerError(err, "Failed to save recurring-run observed state %s", id)
	}
	if err = tx.Commit(); err != nil {
		return util.NewInternalServerError(err, "Failed to commit recurring-run observed state %s", id)
	}
	return nil
}

func isMissingReportStateTableError(err error) bool {
	if err == nil {
		return false
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1146 {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		return true
	}
	return strings.Contains(err.Error(), "no such table: recurring_run_report_states")
}
