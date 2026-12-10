// Copyright 2018 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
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
	"fmt"
	"maps"
	"slices"

	sq "github.com/Masterminds/squirrel"
	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

type ExperimentStoreInterface interface {
	CreateExperiment(*model.Experiment) (*model.Experiment, error)
	GetExperiment(uuid string) (*model.Experiment, error)
	GetExperimentContext(ctx context.Context, uuid string) (*model.Experiment, error)
	GetExperimentByNameNamespace(name string, namespace string) (*model.Experiment, error)
	ListExperiments(filterContext *model.FilterContext, opts *list.Options) ([]*model.Experiment, int, string, error)
	ArchiveExperiment(expID string, jobGenerations map[string]int64) error
	UnarchiveExperiment(expId string) error
	DeleteExperiment(uuid string) error
	// DeleteExperimentUnless deletes like DeleteExperiment, unless refuse
	// returns an error; see ExperimentStore.DeleteExperimentUnless.
	DeleteExperimentUnless(uuid string, refuse func(tx *sql.Tx) error) error
	SetLastRunTimestamp(run *model.Run) error
}

type ExperimentStore struct {
	db                     *sql.DB
	time                   util.TimeInterface
	uuid                   util.UUIDGeneratorInterface
	resourceReferenceStore *ResourceReferenceStore
	defaultExperimentStore *DefaultExperimentStore
	dbDialect              dialect.DBDialect
}

var experimentColumns = []string{
	"UUID",
	"Name",
	"Description",
	"CreatedAtInSec",
	"LastRunCreatedAtInSec",
	"Namespace",
	"StorageState",
}

// Runs two SQL queries in a transaction to return a list of matching experiments, as well as their
// total_size. The total_size does not reflect the page size.
func (s *ExperimentStore) ListExperiments(filterContext *model.FilterContext, opts *list.Options) ([]*model.Experiment, int, string, error) {
	errorF := func(err error) ([]*model.Experiment, int, string, error) {
		return nil, 0, "", util.NewInternalServerError(err, "Failed to list experiments: %v", err)
	}
	q := s.dbDialect.QuoteIdentifier

	// SQL for getting the filtered and paginated rows
	qb := s.dbDialect.QueryBuilder()
	cols := make([]string, len(experimentColumns))
	for i, c := range experimentColumns {
		cols[i] = q(c)
	}
	sqlBuilder := qb.Select(cols...).From(q("experiments"))
	if filterContext.ReferenceKey != nil && filterContext.ReferenceKey.Type == model.NamespaceResourceType {
		sqlBuilder = sqlBuilder.Where(sq.Eq{q("Namespace"): filterContext.ID})
	}
	sqlBuilder = opts.AddFilterToSelect(sqlBuilder, q)

	rowsSQL, rowsArgs, err := opts.AddPaginationToSelect(sqlBuilder, q, s.dbDialect.StringCollation()).ToSql()
	if err != nil {
		return errorF(err)
	}

	// SQL for getting total size. This matches the query to get all the rows above, in order
	// to do the same filter, but counts instead of scanning the rows.
	sqlBuilder = qb.Select("count(*)").From(q("experiments"))
	if filterContext.ReferenceKey != nil && filterContext.ReferenceKey.Type == model.NamespaceResourceType {
		sqlBuilder = sqlBuilder.Where(sq.Eq{q("Namespace"): filterContext.ID})
	}
	sizeSQL, sizeArgs, err := opts.AddFilterToSelect(sqlBuilder, q).ToSql()
	if err != nil {
		return errorF(err)
	}

	// Use a transaction to make sure we're returning the total_size of the same rows queried
	tx, err := s.db.Begin()
	if err != nil {
		glog.Errorf("Failed to start transaction to list jobs")
		return errorF(err)
	}
	defer tx.Rollback()

	rows, err := tx.Query(rowsSQL, rowsArgs...)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}
	defer rows.Close()
	if err := rows.Err(); err != nil {
		tx.Rollback()
		return errorF(err)
	}
	exps, storedState, err := s.scanRows(rows)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	sizeRow, err := tx.Query(sizeSQL, sizeArgs...)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}
	defer sizeRow.Close()
	if err := sizeRow.Err(); err != nil {
		tx.Rollback()
		return errorF(err)
	}
	totalSize, err := list.ScanRowToTotalSize(sizeRow)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	err = tx.Commit()
	if err != nil {
		glog.Errorf("Failed to commit transaction to list experiments")
		return errorF(err)
	}

	if len(exps) <= opts.PageSize {
		return exps, totalSize, "", nil
	}

	// The final row is the lookahead. Build its token from the SQL value
	// before legacy states are normalized for API responses.
	lookahead := *exps[opts.PageSize]
	lookahead.StorageState = storedState
	npt, err := opts.NextPageToken(&lookahead)
	return exps[:opts.PageSize], totalSize, npt, err
}

func (s *ExperimentStore) GetExperiment(uuid string) (*model.Experiment, error) {
	return s.GetExperimentContext(context.Background(), uuid)
}

func (s *ExperimentStore) GetExperimentContext(ctx context.Context, uuid string) (*model.Experiment, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	cols := make([]string, len(experimentColumns))
	for i, c := range experimentColumns {
		cols[i] = q(c)
	}
	sql, args, err := qb.
		Select(cols...).
		From(q("experiments")).
		Where(sq.Eq{q("UUID"): uuid}).
		Limit(1).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get experiment: %v", err.Error())
	}
	r, err := s.db.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get experiment: %v", err.Error())
	}
	defer r.Close()
	experiments, _, err := s.scanRows(r)

	if err != nil || len(experiments) > 1 {
		return nil, util.NewInternalServerError(err, "Failed to get experiment: %v", err.Error())
	}
	if len(experiments) == 0 {
		return nil, util.NewResourceNotFoundError("Experiment", fmt.Sprint(uuid))
	}
	return experiments[0], nil
}

func (s *ExperimentStore) GetExperimentByNameNamespace(name string, namespace string) (*model.Experiment, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	cols := make([]string, len(experimentColumns))
	for i, c := range experimentColumns {
		cols[i] = q(c)
	}
	sql, args, err := qb.
		Select(cols...).
		From(q("experiments")).
		// Name is matched case-insensitively to align with case-insensitive
		// name filtering (see filter.AddToSelect) and the scoped
		// case-insensitive uniqueness enforced on PostgreSQL (see
		// expressionIndexes in client_manager.go).
		Where(sq.Expr(fmt.Sprintf("LOWER(%s) = LOWER(?)", q("Name")), name)).
		Where(sq.Eq{q("Namespace"): namespace}).
		Limit(1).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get experiment: %v", err.Error())
	}
	r, err := s.db.Query(sql, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get experiment: %v", err.Error())
	}
	defer r.Close()
	experiments, _, err := s.scanRows(r)

	if err != nil || len(experiments) > 1 {
		return nil, util.NewInternalServerError(err, "Failed to get experiment: %v", err.Error())
	}
	if len(experiments) == 0 {
		return nil, util.NewResourceNotFoundError("Experiment", fmt.Sprint(name))
	}
	return experiments[0], nil
}

func (s *ExperimentStore) scanRows(rows *sql.Rows) ([]*model.Experiment, model.StorageState, error) {
	var storedState model.StorageState
	var experiments []*model.Experiment
	for rows.Next() {
		var uuid, name, description, namespace string
		var createdAtInSec int64
		var lastRunCreatedAtInSec int64
		err := rows.Scan(&uuid, &name, &description, &createdAtInSec, &lastRunCreatedAtInSec, &namespace, &storedState)
		if err != nil {
			return experiments, "", err
		}
		experiment := &model.Experiment{
			UUID:                  uuid,
			Name:                  name,
			Description:           description,
			CreatedAtInSec:        createdAtInSec,
			LastRunCreatedAtInSec: lastRunCreatedAtInSec,
			Namespace:             namespace,
			StorageState:          storedState.ToV2(),
		}
		// Since storage state is a field added after initial KFP release, it is possible that existing experiments don't have this field and we use AVAILABLE in that case.
		if experiment.StorageState == "" || experiment.StorageState == model.StorageStateUnspecified {
			experiment.StorageState = model.StorageStateAvailable
		}
		experiments = append(experiments, experiment)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	return experiments, storedState, nil
}

func (s *ExperimentStore) CreateExperiment(experiment *model.Experiment) (*model.Experiment, error) {
	newExperiment := *experiment
	now := s.time.Now().Unix()
	newExperiment.CreatedAtInSec = now
	// When an experiment has no runs
	// we default to "1970-01-01T00:00:00Z"
	newExperiment.LastRunCreatedAtInSec = 0
	id, err := s.uuid.NewRandom()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create an experiment id")
	}
	newExperiment.UUID = id.String()

	if newExperiment.StorageState == "" || newExperiment.StorageState == model.StorageStateUnspecified {
		newExperiment.StorageState = model.StorageStateAvailable
	}
	if !newExperiment.StorageState.IsValid() {
		return nil, util.NewInvalidInputError("Invalid value for StorageState field: %q", newExperiment.StorageState)
	}
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	sql, args, err := qb.
		Insert(q("experiments")).
		SetMap(map[string]interface{}{
			q("UUID"):                  newExperiment.UUID,
			q("CreatedAtInSec"):        newExperiment.CreatedAtInSec,
			q("LastRunCreatedAtInSec"): newExperiment.LastRunCreatedAtInSec,
			q("Name"):                  newExperiment.Name,
			q("Description"):           newExperiment.Description,
			q("Namespace"):             newExperiment.Namespace,
			q("StorageState"):          newExperiment.StorageState.ToV2().ToString(),
		}).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to insert experiment to experiment table: %v",
			err.Error())
	}
	_, err = s.db.Exec(sql, args...)
	if err != nil {
		if s.dbDialect.IsDuplicateKeyError(err) {
			return nil, util.NewAlreadyExistError(
				"Failed to create a new experiment. The name %v already exists. Please specify a new name", experiment.Name)
		}
		return nil, util.NewInternalServerError(err, "Failed to add experiment to experiment table: %v",
			err.Error())
	}
	return &newExperiment, nil
}

func (s *ExperimentStore) DeleteExperiment(id string) error {
	return s.DeleteExperimentUnless(id, nil)
}

// DeleteExperimentUnless deletes the experiment and its resource references,
// unless refuse returns an error, which is then returned as it is and
// nothing is deleted.
//
// refuse runs in the deleting transaction, after the experiment's row was
// deleted in it. From then until the transaction ends the row is locked:
// whoever creates something that needs the experiment, and locks its row to
// do so (RunStore.CreateRuntimeRun), waits, and finds the experiment gone or
// still there. Anything of the kind that was committed before is visible to
// refuse. So what refuse decides on cannot change under it.
func (s *ExperimentStore) DeleteExperimentUnless(id string, refuse func(tx *sql.Tx) error) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	experimentSQL, experimentArgs, err := qb.Delete(q("experiments")).Where(sq.Eq{q("UUID"): id}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to create query to delete experiment: %s", id)
	}
	// Use a transaction to make sure both experiment and its resource references are deleted.
	tx, err := s.db.Begin()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create a new transaction to delete experiment")
	}
	defer tx.Rollback()
	_, err = tx.Exec(experimentSQL, experimentArgs...)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to delete experiment %s from table", id)
	}
	if refuse != nil {
		if err := refuse(tx); err != nil {
			tx.Rollback()
			return err
		}
	}
	err = s.defaultExperimentStore.UnsetDefaultExperimentIdIfIdMatches(tx, id)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to clear default experiment ID for experiment %v ", id)
	}
	err = s.resourceReferenceStore.DeleteResourceReferences(tx, id, model.RunResourceType)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to delete resource references from table for experiment %v ", id)
	}
	err = tx.Commit()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to delete experiment %v and its resource references from table", id)
	}
	return nil
}

func (s *ExperimentStore) ArchiveExperiment(expID string, jobGenerations map[string]int64) error {
	// ArchiveExperiment results in
	// 1. The experiment getting archived
	// 2. All the runs in the experiment getting archived no matter what previous storage state they are in
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	// Reusable subquery template for resource_references lookups.
	// We use ? placeholders instead of calling ToSql() on a SelectBuilder to avoid
	// PostgreSQL $N placeholder conflicts in UPDATE statements. When UPDATE has a SET clause
	// consuming $1, an embedded subquery with $1,$2,$3 from ToSql() would cause conflicts.
	// Keeping ? placeholders inline allows Squirrel to renumber all placeholders correctly.
	resourceReferenceSubquery := fmt.Sprintf(
		"SELECT %s FROM %s WHERE %s = ? AND %s = ? AND %s = ?",
		q("ResourceUUID"),
		q("resource_references"),
		q("ReferenceType"),
		q("ReferenceUUID"),
		q("ResourceType"),
	)

	archiveExperimentSQL, args, err := qb.
		Update(q("experiments")).
		SetMap(sq.Eq{
			q("StorageState"): model.StorageStateArchived.ToString(),
		}).
		Where(sq.Eq{q("UUID"): expID}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create query to archive experiment")
	}

	// ArchivedAtInSec starts the run GC retention window; runs that are
	// already archived keep their original timestamp.
	now := s.time.Now().Unix()
	archiveRun := sq.Eq{
		q("StorageState"):    model.StorageStateArchived.ToString(),
		q("ArchivedAtInSec"): now,
	}

	// Archive runs via resource_references
	updateRunsSQL, updateRunsArgs, err := qb.
		Update(q("run_details")).
		SetMap(archiveRun).
		Where(sq.Expr(
			fmt.Sprintf("%s IN (%s)", q("UUID"), resourceReferenceSubquery),
			model.ExperimentResourceType, // ReferenceType
			expID,                        // ReferenceUUID
			model.RunResourceType,        // ResourceType
		)).
		Where(sq.NotEq{q("StorageState"): model.StorageStateArchived.ToString()}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create query to archive runs")
	}

	updateRunsWithExperimentUUIDSql, updateRunsWithExperimentUUIDArgs, err := qb.
		Update(q("run_details")).
		SetMap(archiveRun).
		Where(sq.Eq{q("ExperimentUUID"): expID}).
		Where(sq.NotEq{q("StorageState"): model.StorageStateArchived.ToString()}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create query to archive runs by ExperimentUUID")
	}

	ctx := context.Background()
	mysql := s.dbDialect.Name() == "mysql"
	txOptions := &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	if mysql {
		// InnoDB's STATEMENT binlog cannot write at READ COMMITTED.
		txOptions = nil
	}
	tx, err := s.db.BeginTx(ctx, txOptions)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create transaction to archive experiment")
	}
	defer tx.Rollback()

	_, err = tx.Exec(archiveExperimentSQL, args...)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to archive experiment")
	}

	// At InnoDB's default REPEATABLE READ, lock every patched job before a
	// subquery or ordinary SELECT can establish the fence read's snapshot.
	if mysql && len(jobGenerations) > 0 {
		// An IN list can turn into a locking index scan on a dense experiment,
		// even with FORCE INDEX (PRIMARY). Equality on the unique key locks
		// only that job. Use the same acquisition order for overlapping requests.
		lock, _, err := qb.Select(q("UUID")).From(q("jobs")).Where(q("UUID") + " = ?").ToSql()
		if err != nil {
			return util.NewInternalServerError(err, "Failed to build archive job lock")
		}
		lock = s.dbDialect.SelectForUpdate(lock)
		for _, id := range slices.Sorted(maps.Keys(jobGenerations)) {
			if _, err := tx.ExecContext(ctx, lock, id); err != nil {
				return util.NewInternalServerError(err, "Failed to lock patched job %s for experiment %s", id, expID)
			}
		}
	}

	_, err = tx.Exec(updateRunsSQL, updateRunsArgs...)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to archive runs via resource_references")
	}

	_, err = tx.Exec(updateRunsWithExperimentUUIDSql, updateRunsWithExperimentUUIDArgs...)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to archive runs via ExperimentUUID")
	}

	if err := s.disableArchivedJobs(ctx, tx, expID, jobGenerations, now); err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to commit transaction")
	}

	return nil
}

// Archive uses the recorded experiment ID when present. Only legacy rows
// without it fall back to an experiment reference.
func archiveJobQuery(d dialect.DBDialect, expID string, columns ...string) sq.SelectBuilder {
	q := d.QuoteIdentifier
	refs := fmt.Sprintf("%s IN (SELECT %s FROM %s WHERE %s = ? AND %s = ? AND %s = ?)",
		q("UUID"), q("ResourceUUID"), q("resource_references"), q("ReferenceType"), q("ReferenceUUID"), q("ResourceType"))
	return d.QueryBuilder().Select(dialect.QuoteAll(q, columns)...).From(q("jobs")).Where(sq.Or{
		sq.Eq{q("ExperimentUUID"): expID},
		sq.And{
			sq.Expr(fmt.Sprintf("COALESCE(%s, '') = ''", q("ExperimentUUID"))),
			sq.Expr(refs, model.ExperimentResourceType, expID, model.JobResourceType),
		},
	}).OrderBy(q("UUID"))
}

func (s *JobStore) ListJobsForExperimentArchive(expID, afterID string, limit int) ([]*model.Job, error) {
	if limit <= 0 {
		return nil, util.NewInvalidInputError("Archive page size must be positive")
	}
	query := archiveJobQuery(s.dbDialect, expID, "UUID", "Name", "Namespace")
	if afterID != "" {
		query = query.Where(sq.Gt{s.dbDialect.QuoteIdentifier("UUID"): afterID})
	}
	statement, args, err := query.Limit(uint64(limit)).ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*model.Job
	for rows.Next() {
		var job model.Job
		if err := rows.Scan(&job.UUID, &job.K8SName, &job.Namespace); err != nil {
			return nil, err
		}
		jobs = append(jobs, &job)
	}
	return jobs, rows.Err()
}

func (s *ExperimentStore) disableArchivedJobs(ctx context.Context, tx *sql.Tx, expID string, generations map[string]int64, now int64) error {
	statement, args, err := archiveJobQuery(s.dbDialect, expID, "UUID").ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build archive membership query")
	}
	// MySQL already locked the patched primary keys before taking a snapshot.
	// Locking this membership scan would also lock rows from other experiments.
	if s.dbDialect.Name() != "mysql" {
		statement = s.dbDialect.SelectForUpdate(statement)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to list jobs for experiment %s", expID)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return util.NewInternalServerError(err, "Failed to read experiment job")
		}
		generation, ok := generations[id]
		if !ok {
			return util.NewBadRequestError(fmt.Errorf("missing patched generation for job %s", id), "Jobs changed while archiving experiment %s; retry archive", expID)
		}
		if generation < DeletedScheduledWorkflowGeneration {
			return util.NewInvalidInputError("Invalid ScheduledWorkflow generation %d", generation)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return util.NewInternalServerError(err, "Failed to list experiment jobs")
	}
	buildUpdate := func() (sq.UpdateBuilder, error) { return jobModeUpdate(s.dbDialect, false, now), nil }
	for _, id := range ids {
		if _, err := updateLockedJobAtGeneration(ctx, tx, s.dbDialect, id, generations[id], buildUpdate, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *ExperimentStore) UnarchiveExperiment(expId string) error {
	// UnarchiveExperiment results in
	// 1. The experiment getting unarchived
	// 2. All the archived runs and disabled jobs will stay archived
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	sql, args, err := qb.
		Update(q("experiments")).
		SetMap(sq.Eq{
			q("StorageState"): model.StorageStateAvailable.ToString(),
		}).
		Where(sq.Eq{q("UUID"): expId}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to create query to unarchive experiment %s. error: '%v'", expId, err.Error())
	}

	_, err = s.db.Exec(sql, args...)
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to unarchive experiment %s. error: '%v'", expId, err.Error())
	}

	return nil
}

func (s *ExperimentStore) SetLastRunTimestamp(run *model.Run) error {
	expId := run.ExperimentId
	// SetLastRunTimestamp results in the experiment getting last_run_created_at updated
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	query, args, err := qb.
		Update(q("experiments")).
		SetMap(sq.Eq{
			q("LastRunCreatedAtInSec"): run.CreatedAtInSec,
		}).
		Where(sq.Eq{q("UUID"): expId}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to create query to set experiment LastRunCreatedAtInSec %s. error: '%v'", expId, err.Error())
	}
	_, err = s.db.Exec(query, args...)
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to set experiment LastRunCreatedAtInSec %s. error: '%v'", expId, err.Error())
	}
	return nil
}

// factory function for experiment store.
func NewExperimentStore(db *sql.DB, time util.TimeInterface, uuid util.UUIDGeneratorInterface, d dialect.DBDialect) (*ExperimentStore, error) {
	defaultExperimentStore, err := NewDefaultExperimentStore(db, d)
	if err != nil {
		return nil, err
	}
	return &ExperimentStore{
		db:                     db,
		time:                   time,
		uuid:                   uuid,
		resourceReferenceStore: NewResourceReferenceStore(db, nil, d),
		defaultExperimentStore: defaultExperimentStore,
		dbDialect:              d,
	}, nil
}
