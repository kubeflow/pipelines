// Copyright 2018 The Kubeflow Authors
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
	"encoding/json"
	"errors"
	"fmt"

	sq "github.com/Masterminds/squirrel"
	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/filter"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

// ErrJobCreateRolledBack means the new job insert was rolled back before commit.
// The API may remove the Kubernetes object it created for this transaction.
var ErrJobCreateRolledBack = errors.New("recurring-run creation rolled back")

var jobColumns = []string{
	"UUID",
	"DisplayName",
	"Name",
	"Namespace",
	"ServiceAccount",
	"Description",
	"MaxConcurrency",
	"NoCatchup",
	"CreatedAtInSec",
	"UpdatedAtInSec",
	"Enabled",
	"CronScheduleStartTimeInSec",
	"CronScheduleEndTimeInSec",
	"Schedule",
	"PeriodicScheduleStartTimeInSec",
	"PeriodicScheduleEndTimeInSec",
	"IntervalSecond",
	"PipelineId",
	"PipelineName",
	"PipelineSpecManifest",
	"WorkflowSpecManifest",
	"Parameters",
	"Conditions",
	"RuntimeParameters",
	"PipelineRoot",
	"EnableCaching",
	"ExperimentUUID",
	"PipelineVersionId",
	"PluginsInput",
}

type JobStoreInterface interface {
	// Create a recurring run entry in the database.
	CreateJob(*model.Job) (*model.Job, error)

	// Fetches a recurring run with a given id from the database.
	GetJob(id string) (*model.Job, error)
	GetJobWithContext(ctx context.Context, id string) (*model.Job, error)

	// Fetches recurring runs from the database with the specified filtering and listing options.
	ListJobs(filterContext *model.FilterContext, opts *list.Options) ([]*model.Job, int, string, error)

	// Enable or disables a recurring run in the database.
	ChangeJobMode(id string, enabled bool) error

	// Update a recurring run entry in the database.
	UpdateJob(swf *util.ScheduledWorkflow) error

	// Validate a report while holding its job row lock, then update it atomically.
	UpdateJobWithGuard(ctx context.Context, swf *util.ScheduledWorkflow, guard func(context.Context) (bool, error)) error

	// Update observed status without accepting changes to the authorized recurring run specification.
	UpdateJobStatus(swf *util.ScheduledWorkflow) error

	// GetRecurringRunState fetches API-owned scheduling progress.
	GetRecurringRunState(jobID string) (*model.RecurringRunState, error)
	GetRecurringRunStateWithContext(ctx context.Context, jobID string) (*model.RecurringRunState, error)

	// ClaimRecurringRun atomically reserves the next scheduled execution.
	ClaimRecurringRun(jobID, requestKey string, expectedIndex, scheduledAt, createdAt int64, pipelineVersionID string) (*model.RecurringRunState, error)

	// Removes a recurring run entry from the database.
	DeleteJob(id string) error
}

type JobStore struct {
	db                     *sql.DB
	resourceReferenceStore *ResourceReferenceStore
	time                   util.TimeInterface
	dbDialect              dialect.DBDialect
}

// Runs two SQL queries in a transaction to return a list of matching jobs, as well as their
// total_size. The total_size does not reflect the page size, but it does reflect the number of jobs
// matching the supplied filters and resource references.
func (s *JobStore) ListJobs(
	filterContext *model.FilterContext, opts *list.Options,
) ([]*model.Job, int, string, error) {
	errorF := func(err error) ([]*model.Job, int, string, error) {
		return nil, 0, "", util.NewInternalServerError(err, "Failed to list jobs: %v", err)
	}

	rowsSql, rowsArgs, err := s.buildSelectJobsQuery(false, opts, filterContext)
	if err != nil {
		return errorF(err)
	}
	sizeSql, sizeArgs, err := s.buildSelectJobsQuery(true, opts, filterContext)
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

	rows, err := tx.Query(rowsSql, rowsArgs...)
	if err != nil {
		return errorF(err)
	}
	defer rows.Close()
	if err := rows.Err(); err != nil {
		return errorF(err)
	}
	jobs, updatedAts, err := s.scanRowsWithUpdatedAt(rows)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	sizeRow, err := tx.Query(sizeSql, sizeArgs...)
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
		glog.Errorf("Failed to commit transaction to list jobs")
		return errorF(err)
	}

	if len(jobs) <= opts.PageSize {
		return jobs, totalSize, "", nil
	}

	npt, err := opts.NextPageToken(&jobListRow{Job: jobs[opts.PageSize], updatedAt: updatedAts[opts.PageSize]})
	return jobs[:opts.PageSize], totalSize, npt, err
}

func (s *JobStore) buildSelectJobsQuery(selectCount bool, opts *list.Options,
	filterContext *model.FilterContext,
) (string, []interface{}, error) {
	var filteredSelectBuilder sq.SelectBuilder
	var err error

	refKey := filterContext.ReferenceKey
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	if refKey != nil && refKey.Type == model.ExperimentResourceType && (refKey.ID != "" || common.IsMultiUserMode()) {
		filteredSelectBuilder, err = FilterByExperiment(qb, q, "jobs", jobColumns, selectCount, refKey.ID)
	} else if refKey != nil && refKey.Type == model.NamespaceResourceType && (refKey.ID != "" || common.IsMultiUserMode()) {
		filteredSelectBuilder, err = FilterByNamespace(qb, q, "jobs", jobColumns, selectCount, refKey.ID)
	} else {
		filteredSelectBuilder, err = FilterByResourceReference(qb, q, "jobs", jobColumns, model.JobResourceType, selectCount, filterContext)
	}
	if err != nil {
		return "", nil, util.NewInternalServerError(err, "Failed to list jobs: %v", err)
	}
	sqlBuilder := opts.AddFilterToSelect(filteredSelectBuilder, q)

	// If we're not just counting, then also add select columns and perform a left join
	// to get resource reference information. Also add pagination.
	if !selectCount {
		sqlBuilder = s.addResourceReferences(sqlBuilder)
		sqlBuilder = opts.AddPaginationToSelect(sqlBuilder, q, s.dbDialect.StringCollation())
	}
	sql, args, err := s.dbDialect.FinalizeSelect(sqlBuilder)
	if err != nil {
		return "", nil, util.NewInternalServerError(err, "Failed to list jobs: %v", err)
	}
	return sql, args, err
}

func (s *JobStore) GetJob(id string) (*model.Job, error) {
	return s.GetJobWithContext(context.Background(), id)
}

func (s *JobStore) GetJobWithContext(ctx context.Context, id string) (*model.Job, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	getJobBuilder := s.addResourceReferences(
		qb.Select(dialect.QuoteAll(q, jobColumns)...).From(q("jobs")),
	).Where(sq.Eq{q("UUID"): id}).Limit(1)
	sql, args, err := s.dbDialect.FinalizeSelect(getJobBuilder)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get job: %v",
			err.Error())
	}
	row, err := s.db.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get job: %v",
			err.Error())
	}
	defer row.Close()
	jobs, err := s.scanRows(row)
	if err != nil || len(jobs) > 1 {
		return nil, util.NewInternalServerError(err, "Failed to get job: %v", err.Error())
	}
	if len(jobs) == 0 {
		return nil, util.NewResourceNotFoundError("Job", fmt.Sprint(id))
	}
	return jobs[0], nil
}

func (s *JobStore) addResourceReferences(filteredSelectBuilder sq.SelectBuilder) sq.SelectBuilder {
	q := s.dbDialect.QuoteIdentifier
	qb := sq.StatementBuilder.PlaceholderFormat(sq.Question)
	filteredSelectBuilder = filteredSelectBuilder.PlaceholderFormat(sq.Question)
	agg := s.dbDialect.ConcatAgg(false, filter.QualifyIdentifier(q, "r.Payload"), ",")
	// Build correlated subquery. This is a correlated subquery that references
	// the outer query's jobs.UUID, so we use string concatenation for the structure.
	// The ResourceType value 'Job' is a constant (model.JobResourceType), not user input.
	// While we could make this more "pure" by avoiding the literal, the performance
	// and compatibility implications are minimal since this is a constant comparison.
	sub := fmt.Sprintf("SELECT %s FROM %s AS %s WHERE %s='Job' AND %s = %s",
		agg,
		q("resource_references"), q("r"),
		filter.QualifyIdentifier(q, "r.ResourceType"),
		filter.QualifyIdentifier(q, "r.ResourceUUID"), filter.QualifyIdentifier(q, "jobs.UUID"))
	refsExpr := s.dbDialect.ConcatExprs(
		[]string{"'['", "COALESCE((" + sub + "), '')", "']'"},
		"",
	)
	return qb.
		Select(q("jobs")+`.*`, refsExpr+" AS "+q("refs")).
		FromSelect(filteredSelectBuilder, q("jobs"))
}

// jobListRow preserves the nullable database timestamp used for pagination.
type jobListRow struct {
	*model.Job
	updatedAt *int64
}

func (j *jobListRow) GetFieldValue(name string) interface{} {
	if name == "UpdatedAtInSec" {
		return j.updatedAt
	}
	return j.Job.GetFieldValue(name)
}

func (s *JobStore) scanRows(rows *sql.Rows) ([]*model.Job, error) {
	jobs, _, err := s.scanRowsWithUpdatedAt(rows)
	return jobs, err
}

func (s *JobStore) scanRowsWithUpdatedAt(r *sql.Rows) ([]*model.Job, []*int64, error) {
	var jobs []*model.Job
	var updatedAts []*int64
	for r.Next() {
		var uuid, displayName, name, namespace, pipelineId, pipelineName, conditions, serviceAccount,
			description, parameters, pipelineSpecManifest, workflowSpecManifest string
		var cronScheduleStartTimeInSec, cronScheduleEndTimeInSec, createdAtInSec,
			periodicScheduleStartTimeInSec, periodicScheduleEndTimeInSec, intervalSecond, updatedAtInSec sql.NullInt64
		var cron, resourceReferencesInString, runtimeParameters, pipelineRoot sql.NullString
		var experimentID, pipelineVersionID, pluginsInput sql.NullString
		var enableCaching sql.NullBool
		var enabled, noCatchup bool
		var maxConcurrency int64
		err := r.Scan(
			&uuid, &displayName, &name, &namespace, &serviceAccount, &description,
			&maxConcurrency, &noCatchup, &createdAtInSec, &updatedAtInSec, &enabled,
			&cronScheduleStartTimeInSec, &cronScheduleEndTimeInSec, &cron,
			&periodicScheduleStartTimeInSec, &periodicScheduleEndTimeInSec, &intervalSecond,
			&pipelineId, &pipelineName, &pipelineSpecManifest, &workflowSpecManifest, &parameters,
			&conditions, &runtimeParameters, &pipelineRoot, &enableCaching, &experimentID,
			&pipelineVersionID, &pluginsInput, &resourceReferencesInString)
		if err != nil {
			return nil, nil, err
		}
		resourceReferences, _ := parseResourceReferences(resourceReferencesInString)
		expID := experimentID.String
		pvID := pipelineVersionID.String
		if len(resourceReferences) > 0 {
			if expID == "" {
				expID = model.GetRefIdFromResourceReferences(resourceReferences, model.ExperimentResourceType)
			}
			if namespace == "" {
				namespace = model.GetRefIdFromResourceReferences(resourceReferences, model.NamespaceResourceType)
			}
			if pipelineId == "" {
				pipelineId = model.GetRefIdFromResourceReferences(resourceReferences, model.PipelineResourceType)
			}
			if pvID == "" {
				pvID = model.GetRefIdFromResourceReferences(resourceReferences, model.PipelineVersionResourceType)
			}
		}
		runtimeConfig := parseRuntimeConfig(runtimeParameters, pipelineRoot, enableCaching)
		job := &model.Job{
			UUID:           uuid,
			DisplayName:    displayName,
			K8SName:        name,
			Namespace:      namespace,
			ServiceAccount: serviceAccount,
			Description:    description,
			Enabled:        enabled,
			Conditions:     conditions,
			ExperimentId:   expID,
			MaxConcurrency: maxConcurrency,
			NoCatchup:      noCatchup,
			// ResourceReferences: resourceReferences,
			Trigger: model.Trigger{
				CronSchedule: model.CronSchedule{
					CronScheduleStartTimeInSec: NullInt64ToPointer(cronScheduleStartTimeInSec),
					CronScheduleEndTimeInSec:   NullInt64ToPointer(cronScheduleEndTimeInSec),
					Cron:                       NullStringToPointer(cron),
				},
				PeriodicSchedule: model.PeriodicSchedule{
					PeriodicScheduleStartTimeInSec: NullInt64ToPointer(periodicScheduleStartTimeInSec),
					PeriodicScheduleEndTimeInSec:   NullInt64ToPointer(periodicScheduleEndTimeInSec),
					IntervalSecond:                 NullInt64ToPointer(intervalSecond),
				},
			},
			PipelineSpec: model.PipelineSpec{
				PipelineId:           pipelineId,
				PipelineVersionId:    pvID,
				PipelineName:         pipelineName,
				PipelineSpecManifest: model.LargeText(pipelineSpecManifest),
				WorkflowSpecManifest: model.LargeText(workflowSpecManifest),
				Parameters:           model.LargeText(parameters),
				RuntimeConfig:        runtimeConfig,
			},
			CreatedAtInSec: createdAtInSec.Int64,
			UpdatedAtInSec: updatedAtInSec.Int64,
		}
		if pluginsInput.Valid {
			lt := model.LargeText(pluginsInput.String)
			job.PluginsInputString = &lt
		}
		job = job.ToV2()
		jobs = append(jobs, job)
		updatedAts = append(updatedAts, NullInt64ToPointer(updatedAtInSec))
	}
	if err := r.Err(); err != nil {
		return nil, nil, err
	}
	return jobs, updatedAts, nil
}

func (s *JobStore) DeleteJob(id string) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	jobSQL, jobArgs, err := qb.Delete(q("jobs")).Where(sq.Eq{q("UUID"): id}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to create query to delete job: %s", id)
	}
	// Use a transaction to make sure both run and its resource references are stored.
	tx, err := s.db.Begin()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create a new transaction to delete job")
	}
	defer tx.Rollback()
	_, err = tx.Exec(jobSQL, jobArgs...)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to delete job %s from table", id)
	}
	stateSQL, stateArgs, err := qb.Delete(q("recurring_run_states")).Where(sq.Eq{q("JobUUID"): id}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build scheduling-state deletion for recurring run %s", id)
	}
	if _, err = tx.Exec(stateSQL, stateArgs...); err != nil {
		return util.NewInternalServerError(err, "Failed to delete scheduling state for recurring run %s", id)
	}
	err = s.resourceReferenceStore.DeleteResourceReferences(tx, id, model.JobResourceType)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to delete resource references from table for job %v ", id)
	}
	err = tx.Commit()
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to delete job %v and its resource references from table", id)
	}
	return nil
}

func (s *JobStore) CreateJob(j *model.Job) (*model.Job, error) {
	// Add creation/update time.
	j = j.ToV2()
	now := s.time.Now().Unix()
	j.CreatedAtInSec = now
	j.UpdatedAtInSec = now

	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	jobSQL, jobArgs, err := qb.
		Insert(q("jobs")).
		SetMap(sq.Eq{
			q("UUID"):                           j.UUID,
			q("DisplayName"):                    j.DisplayName,
			q("Name"):                           j.K8SName,
			q("Namespace"):                      j.Namespace,
			q("ServiceAccount"):                 j.ServiceAccount,
			q("Description"):                    j.Description,
			q("MaxConcurrency"):                 j.MaxConcurrency,
			q("NoCatchup"):                      j.NoCatchup,
			q("Enabled"):                        j.Enabled,
			q("Conditions"):                     j.Conditions,
			q("CronScheduleStartTimeInSec"):     PointerToNullInt64(j.Trigger.CronSchedule.CronScheduleStartTimeInSec),
			q("CronScheduleEndTimeInSec"):       PointerToNullInt64(j.Trigger.CronSchedule.CronScheduleEndTimeInSec),
			q("Schedule"):                       PointerToNullString(j.Trigger.CronSchedule.Cron),
			q("PeriodicScheduleStartTimeInSec"): PointerToNullInt64(j.Trigger.PeriodicSchedule.PeriodicScheduleStartTimeInSec),
			q("PeriodicScheduleEndTimeInSec"):   PointerToNullInt64(j.Trigger.PeriodicSchedule.PeriodicScheduleEndTimeInSec),
			q("IntervalSecond"):                 PointerToNullInt64(j.Trigger.PeriodicSchedule.IntervalSecond),
			q("CreatedAtInSec"):                 j.CreatedAtInSec,
			q("UpdatedAtInSec"):                 j.UpdatedAtInSec,
			q("PipelineId"):                     j.PipelineSpec.PipelineId,
			q("PipelineName"):                   j.PipelineSpec.PipelineName,
			q("PipelineSpecManifest"):           j.PipelineSpec.PipelineSpecManifest,
			q("WorkflowSpecManifest"):           j.PipelineSpec.WorkflowSpecManifest,
			q("Parameters"):                     j.PipelineSpec.Parameters,
			q("RuntimeParameters"):              j.PipelineSpec.RuntimeConfig.Parameters,
			q("PipelineRoot"):                   j.PipelineSpec.RuntimeConfig.PipelineRoot,
			q("EnableCaching"):                  j.PipelineSpec.RuntimeConfig.EnableCaching,
			q("ExperimentUUID"):                 j.ExperimentId,
			q("PipelineVersionId"):              j.PipelineSpec.PipelineVersionId,
			q("PluginsInput"):                   largeTextToNullableSQL(j.PluginsInputString),
		}).ToSql()

	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to add job to job table: %v",
			err.Error())
	}

	// Persist the native record and its scheduling state atomically.
	tx, err := s.db.Begin()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create a transaction to store job")
	}
	defer tx.Rollback()
	_, err = tx.Exec(jobSQL, jobArgs...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to store job %v to table", j.DisplayName)
	}
	stateSQL, stateArgs, err := qb.Insert(q("recurring_run_states")).
		Columns(q("JobUUID"), q("RequestKey"), q("PipelineVersionID")).Values(j.UUID, "", "").ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to build scheduling-state initialization for recurring run %s", j.UUID)
	}
	if _, err = tx.Exec(stateSQL, stateArgs...); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to initialize scheduling state for recurring run %s", j.UUID)
	}

	// Seal native scheduling provenance in the same transaction. Tag a confirmed
	// rollback so the caller can clean up its ScheduledWorkflow. A commit error
	// below is ambiguous and deliberately carries no rollback marker.
	if err := insertNativeRecurringRunReceipt(tx, s.dbDialect, j); err != nil {
		if tx.Rollback() == nil {
			err = errors.Join(ErrJobCreateRolledBack, err)
		}
		return nil, util.NewInternalServerError(err, "Failed to seal scheduling state for recurring run %s", j.UUID)
	}

	err = tx.Commit()
	if err != nil {
		tx.Rollback()
		return nil, util.NewInternalServerError(err, "Failed to store job %v and its scheduling state to table", j.DisplayName)
	}
	return j, nil
}

func insertNativeRecurringRunReceipt(tx *sql.Tx, d dialect.DBDialect, job *model.Job) error {
	ids, err := json.Marshal([]string{job.UUID})
	if err != nil {
		return err
	}
	q := d.QuoteIdentifier
	query, args, err := d.QueryBuilder().Insert(q("recurring_run_adoptions")).
		Columns(q("ID"), q("AdoptedCount"), q("CompletedAt"), q("JobIDs"), q("Ready")).
		Values(legacyRecurringRunRecordPrefix+job.UUID, 1, job.CreatedAtInSec, string(ids), true).ToSql()
	if err != nil {
		return err
	}
	_, err = tx.Exec(query, args...)
	return err
}

func (s *JobStore) ChangeJobMode(id string, enabled bool) error {
	// Match by identity even for no-op requests so PostgreSQL waits for an
	// in-flight report's row lock before applying the requested mode.
	now := s.time.Now().Unix()
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	sql, args, err := qb.
		Update(q("jobs")).
		SetMap(sq.Eq{
			q("Enabled"):        enabled,
			q("UpdatedAtInSec"): now,
		}).
		Where(sq.Eq{q("UUID"): id}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Error when creating query to enable job %v to %v", id, enabled)
	}
	_, err = s.db.Exec(sql, args...)
	if err != nil {
		return util.NewInternalServerError(err, "Error when enabling job %v to %v", id, enabled)
	}
	return nil
}

func (s *JobStore) UpdateJob(swf *util.ScheduledWorkflow) error {
	updateSQL, err := s.jobUpdateQuery(swf)
	if err != nil {
		return err
	}
	return s.updateJob(swf, updateSQL)
}

// UpdateJobWithGuard serializes a report with API mode changes. The guard must
// read current source evidence only after the job row is locked; it must not
// call back into the store or acquire another database connection.
func (s *JobStore) UpdateJobWithGuard(ctx context.Context, swf *util.ScheduledWorkflow, guard func(context.Context) (bool, error)) error {
	if guard == nil {
		return util.NewInvalidInputError("A scheduled workflow report requires a freshness guard")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to start scheduled workflow report transaction")
	}
	defer tx.Rollback()
	q := s.dbDialect.QuoteIdentifier
	query, args, err := s.dbDialect.QueryBuilder().Select(q("UUID")).From(q("jobs")).Where(sq.Eq{q("UUID"): string(swf.UID)}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build scheduled workflow report lock")
	}
	var id string
	if err := tx.QueryRowContext(ctx, s.dbDialect.SelectForUpdate(query), args...).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return util.NewResourceNotFoundError("Recurring run", string(swf.UID))
		}
		return util.NewInternalServerError(err, "Failed to lock recurring run %s for reporting", swf.UID)
	}
	current, err := guard(ctx)
	if err != nil {
		return err
	}
	if !current {
		return nil
	}
	updateSQL, err := s.jobUpdateQuery(swf)
	if err != nil {
		return err
	}
	if err := s.updateJobWithExecutor(swf, updateSQL, func(query string, args ...any) (sql.Result, error) {
		return tx.ExecContext(ctx, query, args...)
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return util.NewInternalServerError(err, "Failed to commit scheduled workflow report")
	}
	return nil
}

func (s *JobStore) jobUpdateQuery(swf *util.ScheduledWorkflow) (sq.UpdateBuilder, error) {
	now := s.time.Now().Unix()
	parameters, err := swf.ParametersAsString()
	if err != nil {
		return sq.UpdateBuilder{}, err
	}
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	updateSQL := qb.
		Update(q("jobs")).
		SetMap(sq.Eq{
			q("Name"): swf.Name,
			// Namespace changes for recurring runs is forbidden
			// q(\"Namespace\"):                   swf.Namespace,
			q("Enabled"):                        swf.Spec.Enabled,
			q("Conditions"):                     model.StatusState(swf.ConditionSummary()).ToString(),
			q("MaxConcurrency"):                 swf.MaxConcurrencyOr0(),
			q("NoCatchup"):                      swf.NoCatchupOrFalse(),
			q("UpdatedAtInSec"):                 now,
			q("CronScheduleStartTimeInSec"):     PointerToNullInt64(swf.CronScheduleStartTimeInSecOrNull()),
			q("CronScheduleEndTimeInSec"):       PointerToNullInt64(swf.CronScheduleEndTimeInSecOrNull()),
			q("Schedule"):                       swf.CronOrEmpty(),
			q("PeriodicScheduleStartTimeInSec"): PointerToNullInt64(swf.PeriodicScheduleStartTimeInSecOrNull()),
			q("PeriodicScheduleEndTimeInSec"):   PointerToNullInt64(swf.PeriodicScheduleEndTimeInSecOrNull()),
			q("IntervalSecond"):                 swf.IntervalSecondOr0(),
		})
	if len(parameters) > 0 {
		if swf.GetVersion() == util.SWFv1 {
			updateSQL = updateSQL.SetMap(sq.Eq{q("Parameters"): parameters})
		} else if swf.GetVersion() == util.SWFv2 {
			updateSQL = updateSQL.SetMap(sq.Eq{q("RuntimeParameters"): parameters})
		} else {
			return sq.UpdateBuilder{}, util.NewInternalServerError(util.NewInvalidInputError("ScheduledWorkflow has an invalid version: %v", swf.GetVersion()), "Failed to update job %v", swf.UID)
		}
	}
	return updateSQL, nil
}

// UpdateJobStatus keeps the API-created job specification authoritative when
// reporting a ScheduledWorkflow that namespace users may be able to modify.
func (s *JobStore) UpdateJobStatus(swf *util.ScheduledWorkflow) error {
	q := s.dbDialect.QuoteIdentifier
	updateSQL := s.dbDialect.QueryBuilder().Update(q("jobs")).SetMap(sq.Eq{
		q("Conditions"):     model.StatusState(swf.ConditionSummary()).ToString(),
		q("UpdatedAtInSec"): s.time.Now().Unix(),
	})
	return s.updateJob(swf, updateSQL)
}

func (s *JobStore) updateJob(swf *util.ScheduledWorkflow, updateSQL sq.UpdateBuilder) error {
	return s.updateJobWithExecutor(swf, updateSQL, s.db.Exec)
}

func (s *JobStore) updateJobWithExecutor(swf *util.ScheduledWorkflow, updateSQL sq.UpdateBuilder, exec func(string, ...any) (sql.Result, error)) error {
	q := s.dbDialect.QuoteIdentifier
	sql, args, err := updateSQL.Where(sq.Eq{q("UUID"): string(swf.UID)}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err,
			"Error while creating query to update job with scheduled workflow: %v: %+v",
			err, swf.ScheduledWorkflow)
	}
	r, err := exec(sql, args...)
	if err != nil {
		return util.NewInternalServerError(err,
			"Error while updating job with scheduled workflow: %v: %+v",
			err, swf.ScheduledWorkflow)
	}

	rowsAffected, err := r.RowsAffected()
	if err != nil {
		return util.NewInternalServerError(err,
			"Error getting affected rows while updating job with scheduled workflow: %v: %+v",
			err, swf.ScheduledWorkflow)
	}
	if rowsAffected <= 0 {
		return util.NewInvalidInputError(
			"There is no job corresponding to this scheduled workflow: %v/%v/%v",
			swf.UID, swf.Namespace, swf.Name)
	}

	return nil
}

// If pipelineStore is provided, it will be used instead of direct database queries for getting pipelines
// and pipeline versions.
func NewJobStore(db *sql.DB, time util.TimeInterface, pipelineStore PipelineStoreInterface, d dialect.DBDialect) *JobStore {
	return &JobStore{
		db:                     db,
		resourceReferenceStore: NewResourceReferenceStore(db, pipelineStore, d),
		time:                   time,
		dbDialect:              d,
	}
}
