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
	"fmt"
	"sort"

	sq "github.com/Masterminds/squirrel"
	"github.com/golang/glog"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/encoding/protojson"
	"k8s.io/apimachinery/pkg/util/json"
)

var runColumns = []string{
	"UUID",
	"ExperimentUUID",
	"DisplayName",
	"Name",
	"StorageState",
	"Namespace",
	"ServiceAccount",
	"Description",
	"CreatedAtInSec",
	"ScheduledAtInSec",
	"FinishedAtInSec",
	"Conditions",
	"PipelineId",
	"PipelineVersionId",
	"PipelineName",
	"PipelineSpecManifest",
	"WorkflowSpecManifest",
	"Parameters",
	"RuntimeParameters",
	"PipelineRoot",
	"EnableCaching",
	"PipelineRuntimeManifest",
	"WorkflowRuntimeManifest",
	"JobUUID",
	"State",
	"StateHistory",
	"PluginsInput",
	"PluginsOutput",
	"PipelineContextId",
	"PipelineRunContextId",
	"RetryGeneration",
	"RetryClaimedAtInSec",
	"ArchivedAtInSec",
	"ImportedFrom",
	"ImportDigest",
}

// runListColumns is a lightweight version of runColumns for List endpoints.
// It explicitly omits multi-megabyte JSON/YAML blob fields (manifests) that are
// not used by the ListRuns API. This prevents massive database over-fetching and
// OOM crashes in the API server when requesting up to 200 runs with large pipelines.
var runListColumns = []string{
	"UUID",
	"ExperimentUUID",
	"DisplayName",
	"Name",
	"StorageState",
	"Namespace",
	"ServiceAccount",
	"Description",
	"CreatedAtInSec",
	"ScheduledAtInSec",
	"FinishedAtInSec",
	"Conditions",
	"PipelineId",
	"PipelineVersionId",
	"PipelineName",
	"PipelineSpecManifest",
	"WorkflowSpecManifest",
	"Parameters",
	"RuntimeParameters",
	"PipelineRoot",
	"EnableCaching",
	"'' AS PipelineRuntimeManifest",
	"'' AS WorkflowRuntimeManifest",
	"JobUUID",
	"State",
	"StateHistory",
	"PluginsInput",
	"PluginsOutput",
	"PipelineContextId",
	"PipelineRunContextId",
	"RetryGeneration",
	"RetryClaimedAtInSec",
	"ArchivedAtInSec",
	"ImportedFrom",
	"ImportDigest",
}

// terminalRunStateStrings lists every raw value that a terminal run can carry
// in the State or Conditions column across schema generations. These are raw
// database values on purpose: RuntimeState.ToString() normalizes to v2, which
// would collapse the v1 entries into duplicates and never match legacy rows.
// ClaimRunForRetry and ArchiveExpiredRuns must agree on this list.
var terminalRunStateStrings = []string{
	string(model.RuntimeStateSucceeded),
	string(model.RuntimeStateFailed),
	string(model.RuntimeStateSkipped),
	string(model.RuntimeStateCanceled),
	string(model.RuntimeStateSucceededV1),
	string(model.RuntimeStateFailedV1),
	string(model.RuntimeStateSkippedV1),
	string(model.RuntimeStateErrorV1),
	model.LegacyStateDone,
	model.LegacyStateDisabled,
}

var terminalRunStateValues = func() map[string]bool {
	values := make(map[string]bool, len(terminalRunStateStrings))
	for _, state := range terminalRunStateStrings {
		values[state] = true
	}
	return values
}()

// nonArchivedStorageStateStrings is the closed set of StorageState values that
// StorageState.ToV2() does not map to ARCHIVED. ArchiveExpiredRuns matches on
// this positive list (plus NULL) instead of NOT IN so the query can be served
// by the leading column of idx_run_gc_lifecycle (StorageState, FinishedAtInSec).
var nonArchivedStorageStateStrings = []string{
	string(model.StorageStateAvailable),
	string(model.StorageStateAvailableV1),
	string(model.StorageStateUnspecified),
	string(model.StorageStateUnspecifiedV1),
	model.LegacyStateNoStatus,
	model.LegacyStateError,
	model.LegacyStateEnabled,
	model.LegacyStateReady,
	model.LegacyStateEmpty,
}

// RetryClaimGraceSeconds bounds how long a retry claim is trusted without any
// sign of the retried workflow. Two recovery paths key off it: the reporter
// accepts a stale-generation terminal report past this age (resource manager),
// and ClaimRunForRetry allows a new claim to take over an expired one, which
// covers a crash after the claim committed but before the retried workflow was
// created (no workflow exists, so no report can ever trigger the reporter
// path). Variable rather than const so tests can shorten it.
var RetryClaimGraceSeconds int64 = 600

// archivedStorageStateStrings is the closed set of StorageState values that
// StorageState.ToV2() maps to ARCHIVED.
var archivedStorageStateStrings = []string{
	string(model.StorageStateArchived),
	string(model.StorageStateArchivedV1),
	model.LegacyStateDisabled,
}

// NewArchivedRunRetryError is shared by the RetryRun pre-check and the recheck
// inside ClaimRunForRetry's row lock so both report the archived run the same way.
func NewArchivedRunRetryError(runID string) error {
	return util.NewFailedPreconditionError(
		errors.New("Archived runs are garbage collection candidates, so retrying one would race the collector"),
		"Failed to retry run %s as it is archived. Unarchive the run first to allow it to be retried", runID)
}

type RunStoreInterface interface {
	// CreateRun creates a run entry. Does not create children tasks.
	CreateRun(run *model.Run) (*model.Run, error)

	// GetRunLogScope resolves the namespace and workflow without hydrating the run.
	GetRunLogScope(ctx context.Context, runID string) (namespace, workflow string, err error)

	// GetRunWithoutTasks fetches a run without task details or counts.
	GetRunWithoutTasks(ctx context.Context, runID string) (*model.Run, error)

	// LoadRunTasks fills in the task details or count for a run after authorization.
	LoadRunTasks(run *model.Run, hydrateTasks bool) error

	// Creates a run of the KFP runtime and its runtime record together.
	CreateRuntimeRun(run *model.Run, workspaceProvisioner string) (*model.Run, error)

	// Returns the experiment's unfinished KFP runtime runs, as tx sees them.
	UnfinishedRuntimeRunsOfExperiment(tx *sql.Tx, experimentID string) ([]string, error)

	// GetRun fetches a run.
	// If hydrateTasks is true, full task details are loaded (expensive operation).
	// If hydrateTasks is false, only task count is populated (lightweight operation).
	GetRun(runID string, hydrateTasks bool) (*model.Run, error)

	// ListRuns fetches runs with specified options.
	// If hydrateTasks is true, full task details are loaded (expensive operation).
	// If hydrateTasks is false, only task counts are populated (lightweight operation).
	ListRuns(filterContext *model.FilterContext, opts *list.Options, hydrateTasks bool, tagFilters ...map[string]string) ([]*model.Run, int, string, error)

	// UpdateRun updates a run.
	// Note: only state, runtime manifest can be updated. Does not update dependent tasks.
	UpdateRun(run *model.Run) (err error)

	// Updates a run only when its persisted workflow runtime manifest and retry
	// generation still match the values loaded by the caller. Before a V2 run's
	// first report, when that manifest is empty, its pipeline runtime manifest is
	// also checked as an incarnation fence. Returns false without mutating the
	// row when another writer changed any guarded value.
	UpdateRunIfRuntimeManifestsUnchanged(
		run *model.Run,
		expectedWorkflowRuntimeManifest model.LargeText,
		expectedPipelineRuntimeManifest model.LargeText,
	) (bool, error)

	// Updates a run from a nonterminal Workflow observation only when its
	// persisted state, runtime manifests, and retry generation still match the
	// values loaded by the reporter. Returns false when another lifecycle
	// operation won the race.
	UpdateRunFromWorkflow(
		run *model.Run,
		expectedState model.RuntimeState,
		expectedWorkflowRuntimeManifest model.LargeText,
		expectedPipelineRuntimeManifest model.LargeText,
	) (bool, error)

	// Updates a KFP runtime run if it is still in expectedState. If the new state
	// is failed or canceled, the run's running tasks fail in the same
	// transaction, with taskFailure as their message.
	UpdateRuntimeRun(run *model.Run, expectedState model.RuntimeState, taskFailure string) (bool, error)

	// Updates only the PluginsOutput column for a run. Use this when plugin
	// handlers need to persist output without touching core run fields (State,
	// Conditions, etc.) to avoid redundant writes and potential clobbering.
	UpdateRunPluginsOutput(runID string, pluginsOutput *model.LargeText) error

	// ArchiveRun archives a run.
	ArchiveRun(runId string) error

	// UnarchiveRun un-archives a run.
	UnarchiveRun(runId string) error

	// DeleteRun deletes a run.
	DeleteRun(runId string) error

	// Deletes a run of the KFP runtime and its runtime record together.
	DeleteRuntimeRun(runID string) error

	// TerminateRun terminates a run.
	TerminateRun(runId string) error

	// Checks if a run already exists for a given recurring run and display name.
	// Returns the existing run UUID if found, or empty string if not.
	GetRunByRecurringRunIDAndDisplayName(recurringRunID, displayName string) (string, error)

	// Archives terminal active runs older than the cutoff. Returns count.
	ArchiveExpiredRuns(archiveCutoffEpoch int64, batchSize int) (int64, error)

	// Deletes archived runs older than the cutoff, including dependent tables. Returns count.
	DeleteExpiredArchivedRuns(deleteCutoffEpoch int64, batchSize int) (int64, error)

	// Atomically claims a terminal run for retry (database-side CAS).
	// Returns the original State, Conditions, FinishedAtInSec, and the new
	// RetryGeneration claim token for rollback and reporter fencing.
	// takeoverExpiredClaim additionally allows claiming a PENDING row whose
	// previous claim has aged out; the caller must first reconcile against
	// Kubernetes and prove the previous claim's workflow was never applied,
	// otherwise a takeover can restart in-flight work.
	ClaimRunForRetry(runID string, takeoverExpiredClaim bool) (originalState string, originalConditions string, originalFinishedAtInSec int64, claimGeneration int64, err error)

	// Restores a run's pre-retry state after a failed retry attempt.
	// The claimGeneration must match the value returned by ClaimRunForRetry
	// to prevent ABA rollback of a later retry.
	RollbackRetryClaim(runID string, originalState string, originalConditions string, originalFinishedAtInSec int64, claimGeneration int64) error
}

type RunStore struct {
	db                     *sql.DB
	resourceReferenceStore *ResourceReferenceStore
	taskStore              *TaskStore
	time                   util.TimeInterface
	dbDialect              dialect.DBDialect
	// hasRuntimeTables reports whether the KFP runtime's tables exist; nil means
	// that they do.
	hasRuntimeTables func() (bool, error)
}

// ListRuns runs two SQL queries in a transaction to return a list of matching runs, as well as their
// total_size. The total_size does not reflect the page size, but it does reflect the number of runs
// matching the supplied filters and resource references.
func (s *RunStore) ListRuns(
	filterContext *model.FilterContext, opts *list.Options, hydrateTasks bool, tagFilters ...map[string]string,
) ([]*model.Run, int, string, error) {
	var resolvedTagFilters map[string]string
	if len(tagFilters) > 0 {
		resolvedTagFilters = tagFilters[0]
	}
	errorF := func(err error) ([]*model.Run, int, string, error) {
		return nil, 0, "", util.NewInternalServerError(err, "Failed to list runs: %v", err)
	}

	rowsSQL, rowsArgs, err := s.buildSelectRunsQuery(false, opts, filterContext, resolvedTagFilters)
	if err != nil {
		return errorF(err)
	}

	// Use a transaction to make sure we're returning the total_size of the same rows queried
	tx, err := s.db.Begin()
	if err != nil {
		glog.Error("Failed to start transaction to list runs")
		return errorF(err)
	}
	defer tx.Rollback()

	rows, err := tx.Query(rowsSQL, rowsArgs...)
	if err != nil {
		return errorF(err)
	}
	defer rows.Close()
	if err := rows.Err(); err != nil {
		return errorF(err)
	}
	runs, sortFields, err := s.scanRowsToRunsWithSortFields(rows)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	// totalSize is -1 when the caller opted out of it via opts.SkipCount, since
	// computing it requires a second, potentially expensive query that some
	// callers (e.g. a paginated UI that never displays the total) don't need.
	totalSize := -1
	if !opts.SkipCount {
		sizeSQL, sizeArgs, err := s.buildSelectRunsQuery(true, opts, filterContext, resolvedTagFilters)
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
		totalSize, err = list.ScanRowToTotalSize(sizeRow)
		if err != nil {
			tx.Rollback()
			return errorF(err)
		}
		sizeRow.Close()
	}

	if len(runs) > 0 {
		runIDs := make([]string, len(runs))
		for i, r := range runs {
			runIDs[i] = r.UUID
		}
		tagsMap, err := queryTagsForEntities(tx, s.dbDialect, "run_tags", "RunId", runIDs)
		if err != nil {
			tx.Rollback()
			return nil, 0, "", util.NewInternalServerError(err, "Failed to load tags for listed runs")
		}
		for _, r := range runs {
			if tags, ok := tagsMap[r.UUID]; ok {
				r.Tags = tags
			}
		}
	}

	err = tx.Commit()
	if err != nil {
		glog.Error("Failed to commit transaction to list runs")
		return errorF(err)
	}

	// Either hydrate full task details or just populate task counts for the runs we return on this page
	if len(runs) <= opts.PageSize {
		if hydrateTasks {
			if err := s.hydrateTasksForRuns(runs); err != nil {
				return errorF(err)
			}
		} else {
			if err := s.populateTaskCountsForRuns(runs); err != nil {
				return errorF(err)
			}
		}
		return runs, totalSize, "", nil
	}

	npt, err := opts.NextPageToken(&runListRow{Run: runs[opts.PageSize], sortFields: sortFields[opts.PageSize]})
	if err != nil {
		return errorF(err)
	}
	page := runs[:opts.PageSize]
	if hydrateTasks {
		if err := s.hydrateTasksForRuns(page); err != nil {
			return errorF(err)
		}
	} else {
		if err := s.populateTaskCountsForRuns(page); err != nil {
			return errorF(err)
		}
	}
	return page, totalSize, npt, nil
}

// Use the same pipeline ID for display, filtering and pagination while the
// worker repairs legacy rows. Old reporters can also insert version-only runs
// after completion. Explicit stored IDs take precedence over legacy references.
func effectiveRunPipelineID(q dialect.QuoteFunction, table string) string {
	run := dialect.QualifiedColumn(q, table)
	ref := dialect.QualifiedColumn(q, "resource_references")
	referenceID := func(kind model.ResourceType) string {
		return fmt.Sprintf("(SELECT %s FROM %s WHERE %s = %s AND %s = '%s' AND %s = '%s' AND %s <> '')",
			ref("ReferenceUUID"), q("resource_references"), ref("ResourceUUID"), run("UUID"),
			ref("ResourceType"), model.RunResourceType, ref("ReferenceType"), kind, ref("ReferenceUUID"))
	}
	version := fmt.Sprintf("COALESCE(NULLIF(%s, ''), %s)", run("PipelineVersionId"), referenceID(model.PipelineVersionResourceType))
	pv := dialect.QualifiedColumn(q, "pipeline_versions")
	versionParent := fmt.Sprintf("(SELECT %s FROM %s WHERE %s = %s AND %s <> '')",
		pv("PipelineId"), q("pipeline_versions"), pv("UUID"), version, pv("PipelineId"))
	// A deleted version's repaired source job is usable only if the job still
	// identifies the same version as the run.
	job := dialect.QualifiedColumn(q, "jobs")
	jobParent := fmt.Sprintf("(SELECT %s FROM %s WHERE %s = %s AND %s = %s)",
		job("PipelineId"), q("jobs"), job("UUID"), run("JobUUID"), job("PipelineVersionId"), version)
	return fmt.Sprintf("COALESCE(NULLIF(%s, ''), %s, %s, %s, '')",
		run("PipelineId"), referenceID(model.PipelineResourceType), versionParent, jobParent)
}

func getRunListColumns(opts *list.Options, q dialect.QuoteFunction) []string {
	columns := make([]string, len(runListColumns))
	copy(columns, runListColumns)

	if opts != nil {
		for i, col := range columns {
			switch {
			case col == "'' AS PipelineRuntimeManifest" && opts.SortByFieldName == "PipelineRuntimeManifest":
				columns[i] = "PipelineRuntimeManifest"
			case col == "PipelineId" && opts.SortBySQLColumn == "PipelineId":
				columns[i] = effectiveRunPipelineID(q, "run_details") + " AS " + q(col)
			}
		}
	}
	return columns
}

func (s *RunStore) buildSelectRunsQuery(selectCount bool, opts *list.Options,
	filterContext *model.FilterContext, tagFilters map[string]string,
) (string, []interface{}, error) {
	q := s.dbDialect.QuoteIdentifier
	// Use Question format for subqueries to ensure correct parameter numbering
	qb := sq.StatementBuilder.PlaceholderFormat(sq.Question)
	var filteredSelectBuilder sq.SelectBuilder
	var err error

	refKey := filterContext.ReferenceKey
	if refKey != nil && refKey.Type == model.ExperimentResourceType && (refKey.ID != "" || common.IsMultiUserMode()) {
		// for performance reasons need to special treat experiment ID filter on runs
		// currently only the run table have experiment UUID column
		filteredSelectBuilder, err = FilterByExperiment(qb, q, "run_details", getRunListColumns(opts, q), selectCount, refKey.ID)
	} else if refKey != nil && refKey.Type == model.NamespaceResourceType && (refKey.ID != "" || common.IsMultiUserMode()) {
		filteredSelectBuilder, err = FilterByNamespace(qb, q, "run_details", getRunListColumns(opts, q),
			selectCount, refKey.ID)
	} else {
		filteredSelectBuilder, err = FilterByResourceReference(qb, q, "run_details", getRunListColumns(opts, q),
			model.RunResourceType, selectCount, filterContext)
	}
	if err != nil {
		return "", nil, util.NewInternalServerError(err, "Failed to list runs: %v", err)
	}

	sqlBuilder := opts.AddFilterToSelect(filteredSelectBuilder, func(column string) string {
		if column == "PipelineId" {
			return effectiveRunPipelineID(q, "run_details")
		}
		return q(column)
	})

	// Apply tag filters: for each tag, add a subquery ensuring the run has that tag.
	// Force the subquery to use '?' placeholders, then wrap in sq.Expr so the outer
	// query's ReplacePlaceholders pass assigns correct sequential $N numbers (PostgreSQL).
	for key, value := range tagFilters {
		subQuery := qb.Select(q("RunId")).From(q("run_tags")).Where(sq.And{
			sq.Eq{q("TagKey"): key},
			sq.Eq{q("TagValue"): value},
		})
		subSQL, subArgs, subErr := subQuery.PlaceholderFormat(sq.Question).ToSql()
		if subErr != nil {
			return "", nil, util.NewInternalServerError(subErr, "Failed to build tag filter subquery for tag key %q", key)
		}
		sqlBuilder = sqlBuilder.Where(sq.Expr(fmt.Sprintf("%s.%s IN (%s)", q("run_details"), q("UUID"), subSQL), subArgs...))
	}

	if !selectCount {
		// Paginate-then-aggregate: build a lightweight subquery that pages by UUID
		// with cursor WHERE + ORDER BY + LIMIT, then aggregate resource references
		// only for the paged rows.
		pagedBuilder := s.buildPagedUUIDSubquery(sqlBuilder, opts)
		sqlBuilder = s.addResourceReferences(pagedBuilder)
		sqlBuilder = opts.AddOrderByToSelect(sqlBuilder, q, s.dbDialect.StringCollation())
	}
	sql, args, err := s.dbDialect.FinalizeSelect(sqlBuilder)
	if err != nil {
		return "", nil, util.NewInternalServerError(err, "Failed to list runs: %v", err)
	}
	return sql, args, err
}

// GetRunLogScope resolves only the fields needed for readLog. Preserve the
// legacy reference fallback from scanRowsToRuns before using the experiment.
func (s *RunStore) GetRunLogScope(ctx context.Context, runID string) (namespace, workflow string, err error) {
	q := s.dbDialect.QuoteIdentifier
	refJoin := func(alias string) string {
		return fmt.Sprintf("%s AS %s ON %s.%s = r.%s AND %s.%s = ? AND %s.%s = ?",
			q("resource_references"), alias, alias, q("ResourceUUID"), q("UUID"),
			alias, q("ResourceType"), alias, q("ReferenceType"))
	}
	experimentID := fmt.Sprintf("COALESCE(NULLIF(r.%s, ''), er.%s)", q("ExperimentUUID"), q("ReferenceUUID"))
	builder := s.dbDialect.QueryBuilder().
		Select("r."+q("Namespace"), "r."+q("Name"), "nr."+q("ReferenceUUID"), "e."+q("Namespace")).
		From(q("run_details")+" AS r").
		LeftJoin(refJoin("nr"), model.RunResourceType, model.NamespaceResourceType).
		LeftJoin(refJoin("er"), model.RunResourceType, model.ExperimentResourceType).
		LeftJoin(fmt.Sprintf("%s AS e ON e.%s = %s", q("experiments"), q("UUID"), experimentID)).
		Where(sq.Eq{"r." + q("UUID"): runID})
	query, args, err := s.dbDialect.FinalizeSelect(builder)
	if err != nil {
		return "", "", util.NewInternalServerError(err, "Failed to build run log scope query")
	}
	var namespaceRef, experimentNamespace sql.NullString
	err = s.db.QueryRowContext(ctx, query, args...).Scan(&namespace, &workflow, &namespaceRef, &experimentNamespace)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", util.NewResourceNotFoundError("Run", runID)
	}
	if err != nil {
		return "", "", util.NewInternalServerError(err, "Failed to read run log scope")
	}
	if namespace == "" {
		namespace = namespaceRef.String
	}
	if namespace == "" || namespace == model.NoNamespace {
		namespace = experimentNamespace.String
	}
	return namespace, workflow, nil
}

// GetRun Get the run manifest from Workflow CRD.
func (s *RunStore) GetRun(runID string, hydrateTasks bool) (*model.Run, error) {
	run, err := s.GetRunWithoutTasks(context.Background(), runID)
	if err != nil {
		return nil, err
	}
	if err := s.LoadRunTasks(run, hydrateTasks); err != nil {
		return nil, err
	}
	return run, nil
}

func (s *RunStore) LoadRunTasks(run *model.Run, hydrateTasks bool) error {
	runs := []*model.Run{run}
	if hydrateTasks {
		if err := s.hydrateTasksForRuns(runs); err != nil {
			return util.NewInternalServerError(err, "Failed to get run tasks: %v", err)
		}
	} else if err := s.populateTaskCountsForRuns(runs); err != nil {
		return util.NewInternalServerError(err, "Failed to get run task counts: %v", err)
	}
	return nil
}

// GetRunWithoutTasks fetches the persisted run without querying any task tables.
func (s *RunStore) GetRunWithoutTasks(ctx context.Context, runID string) (*model.Run, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	getRunBuilder := s.addResourceReferences(
		qb.Select(dialect.QuoteAll(q, runColumns)...).
			From(q("run_details")).
			Where(sq.Eq{q("UUID"): runID}).
			Limit(1))
	sql, args, err := s.dbDialect.FinalizeSelect(getRunBuilder)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get run: %v", err.Error())
	}
	r, err := s.db.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get run: %v", err.Error())
	}
	defer r.Close()
	runs, err := s.scanRowsToRuns(r)

	if err != nil || len(runs) > 1 {
		return nil, util.NewInternalServerError(err, "Failed to get run: %v", err.Error())
	}
	if len(runs) == 0 {
		return nil, util.NewResourceNotFoundError("Run", fmt.Sprint(runID))
	}
	if string(runs[0].WorkflowRuntimeManifest) == "" && string(runs[0].WorkflowSpecManifest) != "" {
		// This can only happen when workflow reporting is failed.
		return nil, util.NewResourceNotFoundError("Failed to get run: %s", runID)
	}

	run := runs[0]
	tagsMap, err := queryTagsForEntitiesContext(ctx, s.db, s.dbDialect, "run_tags", "RunId", []string{run.UUID})
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to load tags for run %v", run.UUID)
	}
	if tags, ok := tagsMap[run.UUID]; ok {
		run.Tags = tags
	}
	return run, nil
}

// hydrateTasksForRuns fetches tasks for the provided runs and assigns them to the Run model.
// It issues queries using WHERE RunUUID IN (...) and groups results by RunUUID.
// It also maps artifacts to tasks using artifact_tasks joined with artifacts.
func (s *RunStore) hydrateTasksForRuns(runs []*model.Run) error {
	if len(runs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(runs))
	index := make(map[string]*model.Run, len(runs))
	for _, r := range runs {
		if r == nil || r.UUID == "" {
			continue
		}
		if _, ok := index[r.UUID]; !ok {
			index[r.UUID] = r
			ids = append(ids, r.UUID)
		}
	}

	// Select only needed columns from tasks; scan and attach in Go.
	q := s.dbDialect.QuoteIdentifier
	sqlQuery, args, err := s.dbDialect.QueryBuilder().
		Select(dialect.QuoteAll(q, taskColumns)...).
		From(q("tasks")).
		Where(sq.Eq{q("RunUUID"): ids}).
		OrderBy(q("RunUUID")+" ASC", q("CreatedAtInSec")+" ASC", q("UUID")+" ASC").
		ToSql()
	if err != nil {
		return err
	}

	tx, err := beginTaskReadSnapshot(s.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(sqlQuery, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	// The query returns each task once. The hydration helper indexes them by ID.
	var allTasks []*model.Task
	for rows.Next() {
		task, err := scanTaskRow(rows)
		if err != nil {
			return err
		}
		allTasks = append(allTasks, task)
		if run, ok := index[task.RunUUID]; ok {
			run.Tasks = append(run.Tasks, task)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if err := hydrateArtifactsForTasks(tx, allTasks, s.dbDialect); err != nil {
		return err
	}
	return tx.Commit()
}

// populateTaskCountsForRuns fetches task counts for the provided runs and assigns them to the Run model.
// This is a lightweight alternative to hydrateTasksForRuns that only populates the TaskCount field
// without performing expensive task hydration.
func (s *RunStore) populateTaskCountsForRuns(runs []*model.Run) error {
	if len(runs) == 0 {
		return nil
	}

	runIDs := make([]string, 0, len(runs))
	for _, run := range runs {
		if run == nil || run.UUID == "" {
			continue
		}
		runIDs = append(runIDs, run.UUID)
	}

	countsByRunID, err := s.taskStore.GetTaskCountsForRuns(runIDs)
	if err != nil {
		return err
	}

	for _, run := range runs {
		if run == nil || run.UUID == "" {
			continue
		}
		run.TaskCount = countsByRunID[run.UUID]
	}

	return nil
}

// buildPagedUUIDSubquery creates a lightweight subquery that selects only the
// UUIDs needed for the current page. It applies cursor-based keyset pagination
// (WHERE + ORDER BY + LIMIT) so that the expensive resource references
// aggregation in addResourceReferences runs only over
// PageSize+1 rows instead of the entire filtered result set.
func (s *RunStore) buildPagedUUIDSubquery(filteredBuilder sq.SelectBuilder, opts *list.Options) sq.SelectBuilder {
	q := s.dbDialect.QuoteIdentifier
	qb := sq.StatementBuilder.PlaceholderFormat(sq.Question)
	collation := s.dbDialect.StringCollation()

	// Regular sort: select UUID (+ sort column if different from UUID).
	columns := []string{q("UUID")}
	if opts.SortBySQLColumn != "" && opts.SortBySQLColumn != "UUID" {
		columns = append(columns, q(opts.SortBySQLColumn))
	}
	pageBuilder := qb.Select(columns...).FromSelect(filteredBuilder, "filtered")
	return opts.AddPaginationToSelect(pageBuilder, q, collation)
}

func (s *RunStore) addResourceReferences(filteredSelectBuilder sq.SelectBuilder) sq.SelectBuilder {
	q := s.dbDialect.QuoteIdentifier
	// All builders in this function must use Question format.
	// Reason: squirrel's aliasExpr.ToSql() (used by FromSelect) calls each
	// sub-builder's own ToSql() independently. If any sub-builder uses Dollar
	// format, it replaces its own ?s with $1,$2 before the outer builder runs,
	// causing duplicate $1 numbering and mismatched args. Question is a no-op,
	// so the outermost caller can do one unified Dollar replacement on the
	// complete SQL string via dbDialect.FinalizeSelect().
	qb := sq.StatementBuilder.PlaceholderFormat(sq.Question)
	filteredSelectBuilder = filteredSelectBuilder.PlaceholderFormat(sq.Question)

	// Only pass UUID and reference aggregates through the LEFT JOIN,
	// then JOIN back to run_details at the end to get all runColumns.
	// This avoids GROUP BY on LONGTEXT columns (PipelineSpecManifest, WorkflowSpecManifest, etc.)
	// and improves performance by reducing data transfer through intermediate queries.

	// Layer 1: LEFT JOIN resource_references
	resourceRefConcatQuery := s.dbDialect.ConcatExprs(
		[]string{
			"'['", "COALESCE(" + s.dbDialect.ConcatAgg(false, "rr."+q("Payload"), ",") + ", '')", "']'",
		}, "",
	)
	columnsAfterJoiningResourceReferences := []string{
		"filtered." + q("UUID"),
		resourceRefConcatQuery + " AS " + q("refs"),
	}
	subQ := qb.
		Select(columnsAfterJoiningResourceReferences...).
		FromSelect(filteredSelectBuilder, "filtered").
		LeftJoin(fmt.Sprintf("%s AS rr ON rr.%s='Run' AND filtered.%s=rr.%s",
			q("resource_references"), q("ResourceType"), q("UUID"), q("ResourceUUID"))).
		GroupBy("filtered." + q("UUID"))

	// Final layer: JOIN back to run_details to get all runColumns
	// We wrap this in a subquery to avoid column ambiguity issues with ORDER BY
	joinedColumns := append(
		dialect.QuoteAll(func(column string) string {
			if column == "PipelineId" {
				return effectiveRunPipelineID(q, "rd") + " AS " + q(column)
			}
			return "rd." + q(column)
		}, runColumns),
		"withrefs."+q("refs"))

	joinedSubQ := qb.
		Select(joinedColumns...).
		FromSelect(subQ, "withrefs").
		Join(fmt.Sprintf("%s AS rd ON withrefs.%s=rd.%s",
			q("run_details"), q("UUID"), q("UUID")))

	// Wrap in final SELECT to provide clean column names without table prefixes
	// This avoids ambiguity in ORDER BY clauses added by pagination
	finalSelectColumns := dialect.QuoteAll(q, runColumns)
	finalSelectColumns = append(finalSelectColumns, q("refs"))

	return qb.
		Select(finalSelectColumns...).
		FromSelect(joinedSubQ, "final")
}

// runListRow keeps database cursor values separate from API normalization.
type runListRow struct {
	*model.Run
	sortFields map[string]interface{}
}

func (r *runListRow) GetFieldValue(name string) interface{} {
	if value, ok := r.sortFields[name]; ok {
		return value
	}
	return r.Run.GetFieldValue(name)
}

func (s *RunStore) scanRowsToRuns(rows *sql.Rows) ([]*model.Run, error) {
	runs, _, err := s.scanRowsToRunsWithSortFields(rows)
	return runs, err
}

func (s *RunStore) scanRowsToRunsWithSortFields(rows *sql.Rows) ([]*model.Run, []map[string]interface{}, error) {
	var runs []*model.Run
	var sortFields []map[string]interface{}
	for rows.Next() {
		var uuid, experimentUUID, displayName, name, storageState, namespace, serviceAccount, conditions, description, pipelineId,
			pipelineName, pipelineSpecManifest, workflowSpecManifest, parameters, pipelineRuntimeManifest,
			workflowRuntimeManifest string
		var createdAtInSec, scheduledAtInSec, finishedAtInSec, pipelineContextID, pipelineRunContextID, retryGeneration, retryClaimedAtInSec, archivedAtInSec sql.NullInt64
		var resourceReferencesInString, runtimeParameters, pipelineRoot, jobID, state, stateHistory, pluginsInput, pluginsOutput, pipelineVersionID, importedFrom, importDigest sql.NullString
		var enableCaching sql.NullBool

		// Scan the run columns and historical reference aggregate.
		scanDest := []interface{}{
			&uuid,
			&experimentUUID,
			&displayName,
			&name,
			&storageState,
			&namespace,
			&serviceAccount,
			&description,
			&createdAtInSec,
			&scheduledAtInSec,
			&finishedAtInSec,
			&conditions,
			&pipelineId,
			&pipelineVersionID,
			&pipelineName,
			&pipelineSpecManifest,
			&workflowSpecManifest,
			&parameters,
			&runtimeParameters,
			&pipelineRoot,
			&enableCaching,
			&pipelineRuntimeManifest,
			&workflowRuntimeManifest,
			&jobID,
			&state,
			&stateHistory,
			&pluginsInput,
			&pluginsOutput,
			&pipelineContextID,
			&pipelineRunContextID,
			&retryGeneration,
			&retryClaimedAtInSec,
			&archivedAtInSec,
			&importedFrom,
			&importDigest,
			&resourceReferencesInString,
		}

		err := rows.Scan(scanDest...)
		if err != nil {
			glog.Errorf("Failed to scan row into a run: %v", err)
			return nil, nil, err
		}
		resourceReferences, err := parseResourceReferences(resourceReferencesInString)
		if err != nil {
			// throw internal exception if failed to parse the resource reference.
			return nil, nil, util.NewInternalServerError(err, "Failed to parse resource reference")
		}
		// Keep the values used by SQL before legacy reference fallback and ToV2.
		rawSortFields := map[string]interface{}{
			"State":            NullStringToPointer(state),
			"StateHistory":     NullStringToPointer(stateHistory),
			"StorageState":     storageState,
			"ExperimentUUID":   experimentUUID,
			"Namespace":        namespace,
			"JobUUID":          NullStringToPointer(jobID),
			"ScheduledAtInSec": NullInt64ToPointer(scheduledAtInSec),
			"FinishedAtInSec":  NullInt64ToPointer(finishedAtInSec),
		}
		jID := jobID.String
		pvID := pipelineVersionID.String
		if len(resourceReferences) > 0 {
			if experimentUUID == "" {
				experimentUUID = model.GetRefIdFromResourceReferences(resourceReferences, model.ExperimentResourceType)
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
			if jID == "" {
				jID = model.GetRefIdFromResourceReferences(resourceReferences, model.JobResourceType)
			}
		}
		runtimeConfig := parseRuntimeConfig(runtimeParameters, pipelineRoot, enableCaching)
		var stateHistoryNew []*model.RuntimeStatus
		if stateHistory.Valid {
			err := json.Unmarshal([]byte(stateHistory.String), &stateHistoryNew)
			if err != nil {
				return nil, nil, err
			}
		}
		run := &model.Run{
			UUID:           uuid,
			ExperimentId:   experimentUUID,
			DisplayName:    displayName,
			K8SName:        name,
			StorageState:   model.StorageState(storageState),
			Namespace:      namespace,
			ServiceAccount: serviceAccount,
			Description:    description,
			RecurringRunId: jID,
			ImportedFrom:   importedFrom.String,
			ImportDigest:   importDigest.String,
			RunDetails: model.RunDetails{
				CreatedAtInSec:          createdAtInSec.Int64,
				ScheduledAtInSec:        scheduledAtInSec.Int64,
				FinishedAtInSec:         finishedAtInSec.Int64,
				Conditions:              conditions,
				State:                   model.RuntimeState(state.String),
				PipelineRuntimeManifest: model.LargeText(pipelineRuntimeManifest),
				WorkflowRuntimeManifest: model.LargeText(workflowRuntimeManifest),
				PipelineContextId:       pipelineContextID.Int64,
				PipelineRunContextId:    pipelineRunContextID.Int64,
				RetryGeneration:         retryGeneration.Int64,
				RetryClaimedAtInSec:     retryClaimedAtInSec.Int64,
				ArchivedAtInSec:         archivedAtInSec.Int64,
				StateHistory:            stateHistoryNew,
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
		}
		if pluginsInput.Valid {
			lt := model.LargeText(pluginsInput.String)
			run.PluginsInputString = &lt
		}
		if pluginsOutput.Valid {
			lt := model.LargeText(pluginsOutput.String)
			run.PluginsOutputString = &lt
		}
		run = run.ToV2()
		runs = append(runs, run)
		sortFields = append(sortFields, rawSortFields)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return runs, sortFields, nil
}

func parseRuntimeConfig(runtimeParameters sql.NullString, pipelineRoot sql.NullString, enableCaching sql.NullBool) model.RuntimeConfig {
	var runtimeParametersString, pipelineRootString string
	if runtimeParameters.Valid {
		runtimeParametersString = runtimeParameters.String
	}
	if pipelineRoot.Valid {
		pipelineRootString = pipelineRoot.String
	}
	config := model.RuntimeConfig{Parameters: model.LargeText(runtimeParametersString), PipelineRoot: model.LargeText(pipelineRootString)}
	if enableCaching.Valid {
		config.EnableCaching = &enableCaching.Bool
	}
	return config
}

func parseResourceReferences(resourceRefString sql.NullString) ([]*model.ResourceReference, error) {
	if !resourceRefString.Valid {
		return nil, nil
	}
	var refs []*model.ResourceReference
	if err := json.Unmarshal([]byte(resourceRefString.String), &refs); err != nil {
		return nil, util.Wrapf(err, "Failed to parse resource references '%s'", resourceRefString.String)
	}
	return refs, nil
}

func (s *RunStore) CreateRun(r *model.Run) (*model.Run, error) {
	return s.createRun(r, nil)
}

// CreateRuntimeRun stores a run and its runtime record in one transaction. A
// run without the record is taken for an Argo run. workspaceProvisioner is ""
// if the pipeline asks for no workspace.
func (s *RunStore) CreateRuntimeRun(r *model.Run, workspaceProvisioner string) (*model.Run, error) {
	return s.createRun(r, func(tx *sql.Tx) error {
		return s.registerRuntimeRun(tx, r, workspaceProvisioner)
	})
}

// registerRuntimeRun writes the runtime record in tx, after locking the
// experiment's row. A concurrent deletion of the experiment
// (ExperimentStore.DeleteExperimentUnless) therefore either finishes first, or
// waits and sees the run.
func (s *RunStore) registerRuntimeRun(tx *sql.Tx, r *model.Run, workspaceProvisioner string) error {
	q := s.dbDialect.QuoteIdentifier
	if r.ExperimentId != "" {
		lockSQL, lockArgs, err := s.dbDialect.QueryBuilder().
			Select(q("UUID")).From(q("experiments")).Where(sq.Eq{q("UUID"): r.ExperimentId}).ToSql()
		if err != nil {
			return err
		}
		var held string
		err = tx.QueryRow(s.dbDialect.SelectForUpdate(lockSQL), lockArgs...).Scan(&held)
		if errors.Is(err, sql.ErrNoRows) {
			return util.NewResourceNotFoundError("Experiment", r.ExperimentId)
		}
		if err != nil {
			return fmt.Errorf("hold experiment %s for run %s: %w", r.ExperimentId, r.UUID, err)
		}
	}
	var provisioner any
	if workspaceProvisioner != "" {
		provisioner = workspaceProvisioner
	}
	registerSQL, registerArgs, err := s.dbDialect.QueryBuilder().
		Insert(q("runtime_runs")).
		SetMap(sq.Eq{q("RunUUID"): r.UUID, q("ExecutorType"): "", q("WorkspaceProvisioner"): provisioner}).
		ToSql()
	if err != nil {
		return err
	}
	_, err = tx.Exec(registerSQL, registerArgs...)
	return err
}

// rowQueryer is the reading side that a database and a transaction share.
type rowQueryer interface {
	Query(query string, args ...interface{}) (*sql.Rows, error)
}

// queryIDs returns the values of the one string column a query selects.
func queryIDs(from rowQueryer, builder sq.SelectBuilder) ([]string, error) {
	query, args, err := builder.ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := from.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// inChunksOfRunIDs calls each with at most runIDsPerQuery IDs at a time.
func inChunksOfRunIDs(ids []string, each func(chunk []string) error) error {
	for start := 0; start < len(ids); start += runIDsPerQuery {
		if err := each(ids[start:min(start+runIDsPerQuery, len(ids))]); err != nil {
			return err
		}
	}
	return nil
}

// UnfinishedRuntimeRunsOfExperiment returns the experiment's unfinished KFP
// runtime runs, oldest first. The tables are queried separately: see
// RuntimeStore.ListRunIDsInState.
func (s *RunStore) UnfinishedRuntimeRunsOfExperiment(tx *sql.Tx, experimentID string) ([]string, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	unfinished, err := queryIDs(tx, qb.Select(q("UUID")).From(q("run_details")).Where(sq.And{
		sq.Eq{q("ExperimentUUID"): experimentID},
		sq.Eq{q("State"): []string{
			model.RuntimeStatePending.ToString(),
			model.RuntimeStateRunning.ToString(),
			model.RuntimeStateCancelling.ToString(),
		}},
	}).OrderBy(q("CreatedAtInSec"), q("UUID")))
	if err != nil {
		return nil, fmt.Errorf("list the unfinished runs of experiment %s: %w", experimentID, err)
	}
	owned := map[string]bool{}
	err = inChunksOfRunIDs(unfinished, func(chunk []string) error {
		registered, err := queryIDs(tx, qb.Select(q("RunUUID")).From(q("runtime_runs")).Where(sq.Eq{q("RunUUID"): chunk}))
		for _, id := range registered {
			owned[id] = true
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list the unfinished runs of experiment %s: %w", experimentID, err)
	}
	var runtimes []string
	for _, id := range unfinished {
		if owned[id] {
			runtimes = append(runtimes, id)
		}
	}
	return runtimes, nil
}

// createRun stores a run. alongside, if set, runs first in the same
// transaction.
func (s *RunStore) createRun(r *model.Run, alongside func(tx *sql.Tx) error) (*model.Run, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	r = r.ToV2()
	if r.StorageState == "" || r.StorageState == model.StorageStateUnspecified || r.StorageState == model.StorageStateUnspecifiedV1 {
		r.StorageState = model.StorageStateAvailable
	}

	if !r.StorageState.IsValid() {
		return nil, util.NewInvalidInputError("Invalid value for StorageState field: %q", r.StorageState)
	}

	if len(r.RunDetails.StateHistory) == 0 || r.RunDetails.StateHistory[len(r.RunDetails.StateHistory)-1].State != r.RunDetails.State {
		r.RunDetails.StateHistory = append(r.RunDetails.StateHistory, &model.RuntimeStatus{
			UpdateTimeInSec: s.time.Now().Unix(),
			State:           r.RunDetails.State,
		})
	}

	stateHistoryString := ""
	if history, err := json.Marshal(r.RunDetails.StateHistory); err == nil {
		stateHistoryString = string(history)
	} else {
		return nil, util.NewInternalServerError(err, "Failed to marshal state history in a new run")
	}
	runSQL, runArgs, err := qb.
		Insert(q("run_details")).
		SetMap(sq.Eq{
			q("UUID"):                    r.UUID,
			q("ExperimentUUID"):          r.ExperimentId,
			q("DisplayName"):             r.DisplayName,
			q("Name"):                    r.K8SName,
			q("StorageState"):            r.StorageState.ToString(),
			q("Namespace"):               r.Namespace,
			q("ServiceAccount"):          r.ServiceAccount,
			q("Description"):             r.Description,
			q("CreatedAtInSec"):          r.RunDetails.CreatedAtInSec,
			q("ScheduledAtInSec"):        r.RunDetails.ScheduledAtInSec,
			q("FinishedAtInSec"):         r.RunDetails.FinishedAtInSec,
			q("Conditions"):              r.RunDetails.Conditions,
			q("WorkflowRuntimeManifest"): r.RunDetails.WorkflowRuntimeManifest,
			q("PipelineRuntimeManifest"): r.RunDetails.PipelineRuntimeManifest,
			q("PipelineId"):              r.PipelineSpec.PipelineId,
			q("PipelineName"):            r.PipelineSpec.PipelineName,
			q("PipelineSpecManifest"):    r.PipelineSpec.PipelineSpecManifest,
			q("WorkflowSpecManifest"):    r.PipelineSpec.WorkflowSpecManifest,
			q("Parameters"):              r.PipelineSpec.Parameters,
			q("RuntimeParameters"):       r.PipelineSpec.RuntimeConfig.Parameters,
			q("PipelineRoot"):            r.PipelineSpec.RuntimeConfig.PipelineRoot,
			q("EnableCaching"):           r.PipelineSpec.RuntimeConfig.EnableCaching,
			q("PipelineVersionId"):       r.PipelineSpec.PipelineVersionId,
			q("JobUUID"):                 r.RecurringRunId,
			q("ImportedFrom"):            r.ImportedFrom,
			q("ImportDigest"):            r.ImportDigest,
			q("State"):                   r.RunDetails.State.ToString(),
			q("StateHistory"):            stateHistoryString,
			q("PluginsInput"):            largeTextToNullableSQL(r.RunDetails.PluginsInputString),
			q("PluginsOutput"):           largeTextToNullableSQL(r.RunDetails.PluginsOutputString),
		}).ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to store run to run table: '%v/%v",
			r.Namespace, r.DisplayName)
	}

	// Persist the native record and its scheduling state atomically.
	tx, err := s.db.Begin()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to store run: could not create a transaction")
	}
	defer tx.Rollback()
	if alongside != nil {
		if err := alongside(tx); err != nil {
			// Keep errors meant for the API caller.
			var userError *util.UserError
			if errors.As(err, &userError) {
				return nil, util.Wrapf(err, "Failed to store run %v", r.DisplayName)
			}
			return nil, util.NewInternalServerError(err, "Failed to store what belongs to run %v", r.DisplayName)
		}
	}
	_, err = tx.Exec(runSQL, runArgs...)
	if err != nil {
		// A concurrent recurring-run trigger may have already created this run. Such runs
		// use a deterministic UUID derived from their trusted tick or request key, so the
		// duplicate insert collides on the primary key. Resolve it idempotently by
		// returning the already-persisted run instead of surfacing an error.
		if r.RecurringRunId != "" && s.dbDialect.IsDuplicateKeyError(err) {
			tx.Rollback()
			existingRun, getErr := s.GetRun(r.UUID, true)
			if getErr != nil {
				return nil, util.NewInternalServerError(err, "Failed to fetch existing run %v after duplicate key conflict", r.UUID)
			}
			// Only the same recurring run can be the concurrent creator. A record
			// that another owner holds under this ID is a conflict, not a replay.
			// Namespaces are a tenant boundary only in multi-user mode; a
			// standalone replay is identified by its recurring run alone.
			if existingRun.RecurringRunId != r.RecurringRunId ||
				(common.IsMultiUserMode() && existingRun.Namespace != r.Namespace) {
				return nil, util.NewAlreadyExistError(
					"Failed to create a new run. Run %v already exists and does not belong to recurring run %v", r.UUID, r.RecurringRunId)
			}
			return existingRun, nil
		}
		return nil, util.NewInternalServerError(err, "Failed to store run %v to table", r.DisplayName)
	}

	if err := insertTagsInTx(tx, s.dbDialect, "run_tags", "RunId", r.UUID, r.Tags); err != nil {
		return nil, err
	}

	if err := s.completeRecurringRunWithInsert(tx, r); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to complete the scheduling claim for run %s", r.UUID)
	}
	err = tx.Commit()
	if err != nil {
		tx.Rollback()
		return nil, util.NewInternalServerError(err, "Failed to store run %v and its scheduling state to table", r.DisplayName)
	}
	return r, nil
}

func (s *RunStore) UpdateRun(run *model.Run) error {
	_, err := s.updateRun(run, nil, nil)
	return err
}

func (s *RunStore) UpdateRunIfRuntimeManifestsUnchanged(
	run *model.Run,
	expectedWorkflowRuntimeManifest model.LargeText,
	expectedPipelineRuntimeManifest model.LargeText,
) (bool, error) {
	return s.updateRun(run, &runRuntimeManifestPrecondition{
		workflow:        expectedWorkflowRuntimeManifest,
		pipeline:        expectedPipelineRuntimeManifest,
		retryGeneration: run.RetryGeneration,
	}, nil)
}

// UpdateRunFromWorkflow applies nonterminal Workflow-derived fields with a
// database-side compare-and-set. The transition check handles the opposite
// race ordering: when cancellation committed before the reporter read the run,
// matching the observed CANCELING state must not authorize a stale RUNNING
// report.
func (s *RunStore) UpdateRunFromWorkflow(
	run *model.Run,
	expectedState model.RuntimeState,
	expectedWorkflowRuntimeManifest model.LargeText,
	expectedPipelineRuntimeManifest model.LargeText,
) (bool, error) {
	return s.updateRunInState(run, expectedState, expectedWorkflowRuntimeManifest, expectedPipelineRuntimeManifest, nil)
}

// UpdateRuntimeRun is described in RunStoreInterface.
func (s *RunStore) UpdateRuntimeRun(run *model.Run, expectedState model.RuntimeState, taskFailure string) (bool, error) {
	var alongside func(tx *sql.Tx) error
	if run.State == model.RuntimeStateFailed || run.State == model.RuntimeStateCanceled {
		alongside = func(tx *sql.Tx) error {
			return s.failRunningTasks(tx, run.UUID, run.FinishedAtInSec, taskFailure)
		}
	}
	return s.updateRunInState(run, expectedState, run.WorkflowRuntimeManifest, run.PipelineRuntimeManifest, alongside)
}

// failRunningTasks fails the run's running tasks with message, once nothing is
// left to finish them.
func (s *RunStore) failRunningTasks(tx *sql.Tx, runID string, finishedAtInSec int64, message string) error {
	// Encoded the way the task store writes the column.
	statusMetadata, err := protojson.Marshal(&apiv2.PipelineTask_StatusMetadata{Message: message})
	if err != nil {
		return err
	}
	q := s.dbDialect.QuoteIdentifier
	query, args, err := s.dbDialect.QueryBuilder().Update(q("tasks")).SetMap(sq.Eq{
		q("State"):          model.TaskStatus(apiv2.PipelineTask_FAILED),
		q("FinishedInSec"):  finishedAtInSec,
		q("StatusMetadata"): string(statusMetadata),
	}).Where(sq.Eq{q("RunUUID"): runID, q("State"): model.TaskStatus(apiv2.PipelineTask_RUNNING)}).ToSql()
	if err != nil {
		return err
	}
	_, err = tx.Exec(query, args...)
	return err
}

// updateRunInState updates a run that is unchanged since it was read.
// alongside, if set, runs in the same transaction, after the update.
func (s *RunStore) updateRunInState(
	run *model.Run,
	expectedState model.RuntimeState,
	expectedWorkflowRuntimeManifest model.LargeText,
	expectedPipelineRuntimeManifest model.LargeText,
	alongside func(tx *sql.Tx) error,
) (bool, error) {
	expectedState = expectedState.ToV2()
	incomingState := run.State.ToV2()

	switch expectedState {
	case model.RuntimeStateCancelling:
		switch incomingState {
		case model.RuntimeStateCancelling,
			model.RuntimeStateSucceeded,
			model.RuntimeStateSkipped,
			model.RuntimeStateFailed,
			model.RuntimeStateCanceled:
			// A canceling run may remain canceling or reach a terminal state.
		default:
			return false, nil
		}
	case model.RuntimeStateSucceeded,
		model.RuntimeStateSkipped,
		model.RuntimeStateFailed,
		model.RuntimeStateCanceled:
		if incomingState != expectedState {
			return false, nil
		}
	}

	return s.updateRun(run, &runRuntimeManifestPrecondition{
		workflow:        expectedWorkflowRuntimeManifest,
		pipeline:        expectedPipelineRuntimeManifest,
		retryGeneration: run.RetryGeneration,
		state:           &expectedState,
	}, alongside)
}

// storedRuntimeStates returns the known raw database values that normalize to
// state. Older rows may use v1 values or keep the value only in Conditions.
func storedRuntimeStates(state model.RuntimeState) []string {
	switch state.ToV2() {
	case model.RuntimeStateUnspecified:
		return []string{"RUNTIME_STATE_UNSPECIFIED", "UNKNOWN", "NO_STATUS"}
	case model.RuntimeStatePending:
		return []string{"PENDING"}
	case model.RuntimeStateRunning:
		return []string{"RUNNING", "ENABLED", "READY"}
	case model.RuntimeStateSucceeded:
		return []string{"SUCCEEDED", "DONE"}
	case model.RuntimeStateSkipped:
		return []string{"SKIPPED"}
	case model.RuntimeStateFailed:
		return []string{"FAILED", "ERROR"}
	case model.RuntimeStateCancelling:
		return []string{"CANCELING", "TERMINATING"}
	case model.RuntimeStateCanceled:
		return []string{"CANCELED", "DISABLED"}
	case model.RuntimeStatePaused:
		return []string{"PAUSED"}
	default:
		return nil
	}
}

// effectiveStatePredicate mirrors model.Run's legacy state reconstruction:
// State wins when present; otherwise Conditions supplies the effective state.
// q quotes bare column identifiers so the generated expressions match the
// case-preserving quoted columns each dialect creates its tables with.
func effectiveStatePredicate(q dialect.QuoteFunction, states ...model.RuntimeState) sq.Sqlizer {
	stored := make([]string, 0, len(states))
	matchesUnspecified := false
	for _, state := range states {
		stored = append(stored, storedRuntimeStates(state)...)
		if state.ToV2() == model.RuntimeStateUnspecified {
			matchesUnspecified = true
		}
	}

	stateAbsent := sq.Or{sq.Eq{q("State"): nil}, sq.Eq{q("State"): ""}}
	fromConditions := sq.Or{sq.And{stateAbsent, sq.Eq{fmt.Sprintf("UPPER(%s)", q("Conditions")): stored}}}
	if matchesUnspecified {
		fromConditions = append(fromConditions, sq.And{
			stateAbsent,
			sq.Or{sq.Eq{q("Conditions"): nil}, sq.Eq{q("Conditions"): ""}},
		})
	}

	return sq.Or{sq.Eq{fmt.Sprintf("UPPER(%s)", q("State")): stored}, fromConditions}
}

type runRuntimeManifestPrecondition struct {
	workflow        model.LargeText
	pipeline        model.LargeText
	retryGeneration int64
	namespace       *string
	state           *model.RuntimeState
}

// lockedRun is the state of a run row read under lockRunForRuntimeManifestWrite.
type lockedRun struct {
	exists             bool
	preconditionsMatch bool
	// stateHistory is the persisted history, which may be newer than the
	// caller's snapshot when another transition committed in between.
	stateHistory sql.NullString
}

func lockRunForRuntimeManifestWrite(
	tx *sql.Tx,
	d dialect.DBDialect,
	runID string,
	expected runRuntimeManifestPrecondition,
) (lockedRun, error) {
	q := d.QuoteIdentifier
	qb := d.QueryBuilder()

	lockColumns := []string{"StateHistory", "WorkflowRuntimeManifest"}
	checkPipelineRuntimeManifest := expected.workflow == ""
	if checkPipelineRuntimeManifest {
		lockColumns = append(lockColumns, "PipelineRuntimeManifest")
	}
	if expected.namespace != nil {
		lockColumns = append(lockColumns, "Namespace")
	}
	if expected.state != nil {
		lockColumns = append(lockColumns, "State", "Conditions")
	}
	lockColumns = append(lockColumns, "RetryGeneration")
	lockSQL, lockArgs, err := qb.
		Select(dialect.QuoteAll(q, lockColumns)...).
		From(q("run_details")).
		Where(sq.Eq{q("UUID"): runID}).
		ToSql()
	if err != nil {
		return lockedRun{}, err
	}
	var locked lockedRun
	var currentWorkflowRuntimeManifest model.LargeText
	var currentPipelineRuntimeManifest model.LargeText
	var currentNamespace string
	var currentState sql.NullString
	var currentConditions sql.NullString
	var currentRetryGeneration sql.NullInt64
	lockScanTargets := []any{&locked.stateHistory, &currentWorkflowRuntimeManifest}
	if checkPipelineRuntimeManifest {
		lockScanTargets = append(lockScanTargets, &currentPipelineRuntimeManifest)
	}
	if expected.namespace != nil {
		lockScanTargets = append(lockScanTargets, &currentNamespace)
	}
	if expected.state != nil {
		lockScanTargets = append(lockScanTargets, &currentState, &currentConditions)
	}
	lockScanTargets = append(lockScanTargets, &currentRetryGeneration)
	if err := tx.QueryRow(d.SelectForUpdate(lockSQL), lockArgs...).Scan(lockScanTargets...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return lockedRun{}, nil
		}
		return lockedRun{}, err
	}
	locked.exists = true
	effectiveState := model.RuntimeStateUnspecified
	if currentState.Valid && currentState.String != "" {
		effectiveState = model.RuntimeState(currentState.String).ToV2()
	} else if currentConditions.Valid {
		effectiveState = model.RuntimeState(currentConditions.String).ToV2()
	}
	locked.preconditionsMatch = currentWorkflowRuntimeManifest == expected.workflow &&
		(!checkPipelineRuntimeManifest || currentPipelineRuntimeManifest == expected.pipeline) &&
		(expected.namespace == nil || currentNamespace == *expected.namespace) &&
		(expected.state == nil || effectiveState == expected.state.ToV2()) &&
		currentRetryGeneration.Int64 == expected.retryGeneration
	return locked, nil
}

func (s *RunStore) updateRun(
	run *model.Run,
	expectedRuntimeManifests *runRuntimeManifestPrecondition,
	alongside func(tx *sql.Tx) error,
) (bool, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	tx, err := s.db.Begin()
	if err != nil {
		return false, util.NewInternalServerError(err, "transaction creation failed")
	}
	defer tx.Rollback()
	if expectedRuntimeManifests != nil {
		locked, lockError := lockRunForRuntimeManifestWrite(
			tx,
			s.dbDialect,
			run.UUID,
			*expectedRuntimeManifests,
		)
		if lockError != nil {
			tx.Rollback()
			return false, util.NewInternalServerError(
				lockError,
				"Failed to lock run %s before updating",
				run.UUID,
			)
		}
		if !locked.exists {
			tx.Rollback()
			return false, util.Wrap(
				util.NewResourceNotFoundError("Run", run.UUID),
				"Failed to update run",
			)
		}
		if !locked.preconditionsMatch {
			tx.Rollback()
			return false, nil
		}
		// The preconditions don't cover StateHistory, so a transition that
		// committed after the caller loaded the run (such as TerminateRun
		// recording CANCELING) would be lost if the snapshot's history were
		// written back. Build on the persisted history instead.
		var persistedHistory []*model.RuntimeStatus
		if locked.stateHistory.Valid && locked.stateHistory.String != "" {
			if err := json.Unmarshal([]byte(locked.stateHistory.String), &persistedHistory); err != nil {
				tx.Rollback()
				return false, util.NewInternalServerError(err, "Failed to parse state history of run %s", run.UUID)
			}
		}
		run.StateHistory = persistedHistory
	}
	if len(run.StateHistory) == 0 || run.StateHistory[len(run.StateHistory)-1].State != run.State {
		run.StateHistory = append(run.StateHistory, &model.RuntimeStatus{
			UpdateTimeInSec: s.time.Now().Unix(),
			State:           run.State,
		})
	}
	stateHistoryString := ""
	if historyString, err := json.Marshal(run.StateHistory); err == nil {
		stateHistoryString = string(historyString)
	}
	updateFields := sq.Eq{
		q("Conditions"):              run.Conditions,
		q("State"):                   run.State.ToString(),
		q("StateHistory"):            stateHistoryString,
		q("FinishedAtInSec"):         run.FinishedAtInSec,
		q("WorkflowRuntimeManifest"): run.WorkflowRuntimeManifest,
	}
	if run.K8SName != "" {
		updateFields[q("Name")] = run.K8SName
	}
	if run.Namespace != "" {
		updateFields[q("Namespace")] = run.Namespace
	}
	// PluginsOutput is only updated when explicitly set by the caller (e.g.
	// MLflow terminal sync, retry). A nil pointer means "leave unchanged" so
	// that normal state-update callers don't accidentally overwrite it.
	// Note: PluginsInput is intentionally omitted — it is immutable after
	// run creation and never updated.
	if run.PluginsOutputString != nil {
		updateFields[q("PluginsOutput")] = largeTextToNullableSQL(run.PluginsOutputString)
	}
	// Include RetryGeneration in the WHERE clause so that a stale workflow
	// reporter that passed workflowStillMatchesReportedVersion before a
	// ClaimRunForRetry increment cannot overwrite the claimed row.
	sql, args, err := qb.
		Update(q("run_details")).
		SetMap(updateFields).
		Where(sq.And{
			sq.Eq{q("UUID"): run.UUID},
			sq.Eq{q("RetryGeneration"): run.RetryGeneration},
		}).
		ToSql()
	if err != nil {
		tx.Rollback()
		return false, util.NewInternalServerError(err,
			"Failed to create query to update run %s", run.UUID)
	}
	result, err := tx.Exec(sql, args...)
	if err != nil {
		tx.Rollback()
		return false, util.NewInternalServerError(err,
			"Failed to update run %s", run.UUID)
	}
	r, err := result.RowsAffected()
	if err != nil {
		tx.Rollback()
		return false, util.NewInternalServerError(err,
			"Failed to update run %s", run.UUID)
	}
	if r > 1 {
		tx.Rollback()
		return false, util.NewInternalServerError(errors.New("Failed to update run"), "Failed to update run %s. More than 1 rows affected", run.UUID)
	} else if r == 0 {
		if expectedRuntimeManifests != nil {
			tx.Rollback()
			return false, nil
		}
		tx.Rollback()
		return false, util.Wrap(util.NewResourceNotFoundError("Run", run.UUID), "Failed to update run")
	}
	if alongside != nil {
		if err := alongside(tx); err != nil {
			return false, util.NewInternalServerError(err, "Failed to update the tasks of run %s", run.UUID)
		}
	}

	if err := tx.Commit(); err != nil {
		return false, util.NewInternalServerError(err, "failed to commit transaction for run %s", run.UUID)
	}
	return true, nil
}

func (s *RunStore) ArchiveRun(runId string) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	sql, args, err := qb.
		Update(q("run_details")).
		SetMap(sq.Eq{
			q("StorageState"):    model.StorageStateArchived.ToString(),
			q("ArchivedAtInSec"): s.time.Now().Unix(),
		}).
		Where(sq.Eq{q("UUID"): runId}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to create query to archive run %s. error: '%v'", runId, err.Error())
	}

	_, err = s.db.Exec(sql, args...)
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to archive run %s. error: '%v'", runId, err.Error())
	}

	return nil
}

func (s *RunStore) UnarchiveRun(runId string) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	sql, args, err := qb.
		Update(q("run_details")).
		SetMap(sq.Eq{
			q("StorageState"):    model.StorageStateAvailable.ToString(),
			q("ArchivedAtInSec"): 0,
		}).
		Where(sq.Eq{q("UUID"): runId}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to create query to unarchive run %s. error: '%v'", runId, err.Error())
	}

	_, err = s.db.Exec(sql, args...)
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to unarchive run %s. error: '%v'", runId, err.Error())
	}

	return nil
}

func (s *RunStore) DeleteRun(id string) error {
	return s.deleteRun(id, nil)
}

// DeleteRuntimeRun deletes a run and its runtime record in one transaction.
// Without the record, the run would be taken for an Argo run.
func (s *RunStore) DeleteRuntimeRun(id string) error {
	return s.deleteRun(id, func(tx *sql.Tx) error {
		q := s.dbDialect.QuoteIdentifier
		recordSQL, recordArgs, err := s.dbDialect.QueryBuilder().Delete(q("runtime_runs")).Where(sq.Eq{q("RunUUID"): id}).ToSql()
		if err != nil {
			return err
		}
		_, err = tx.Exec(recordSQL, recordArgs...)
		return err
	})
}

// deleteRun deletes a run. alongside, if set, runs first in the same
// transaction.
func (s *RunStore) deleteRun(id string, alongside func(tx *sql.Tx) error) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	tx, err := s.db.Begin()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create a new transaction to delete run")
	}
	defer tx.Rollback()

	// Lock parent row first to match GC DeleteExpiredArchivedRuns lock ordering
	// (parent → children). Without this, concurrent GC and manual deletion of
	// the same run can deadlock: GC holds parent waiting for children, manual
	// holds children waiting for parent.
	lockSQL, lockArgs, err := qb.Select(q("UUID")).From(q("run_details")).Where(sq.Eq{q("UUID"): id}).ToSql()
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to create lock query for run %s", id)
	}
	var lockedID string
	if err := tx.QueryRow(s.dbDialect.SelectForUpdate(lockSQL), lockArgs...).Scan(&lockedID); err != nil && err != sql.ErrNoRows {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to lock run %s for deletion", id)
	}

	metricsSQL, metricsArgs, err := qb.Delete(q("run_metrics")).Where(sq.Eq{q("RunUUID"): id}).ToSql()
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to create query to delete run metrics for run %s", id)
	}
	_, err = tx.Exec(metricsSQL, metricsArgs...)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to delete run metrics for run %s", id)
	}

	if err = s.taskStore.DeleteTasksForRun(tx, id); err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to delete tasks for run %s", id)
	}

	err = s.resourceReferenceStore.DeleteResourceReferences(tx, id, model.RunResourceType)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to delete resource references for run %s", id)
	}

	if alongside != nil {
		if err := alongside(tx); err != nil {
			tx.Rollback()
			return util.NewInternalServerError(err, "Failed to delete what belongs to run %s", id)
		}
	}

	runSQL, runArgs, err := qb.Delete(q("run_details")).Where(sq.Eq{q("UUID"): id}).ToSql()
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to create query to delete run %s", id)
	}
	_, err = tx.Exec(runSQL, runArgs...)
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to delete run %s from table", id)
	}

	err = tx.Commit()
	if err != nil {
		tx.Rollback()
		return util.NewInternalServerError(err, "Failed to commit deletion of run %s", id)
	}
	return nil
}

func (s *RunStore) ClaimRunForRetry(runID string, takeoverExpiredClaim bool) (string, string, int64, int64, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	tx, err := s.db.Begin()
	if err != nil {
		return "", "", 0, 0, util.NewInternalServerError(err, "Failed to start transaction for retry claim on run %s", runID)
	}
	defer tx.Rollback()

	// Lock the row and read current state. Use sql.NullString for State
	// because legacy runs intentionally have State NULL.
	selectSQL, selectArgs, err := qb.
		Select(q("State"), q("Conditions"), q("FinishedAtInSec"), q("RetryGeneration"), q("RetryClaimedAtInSec"), q("StorageState")).
		From(q("run_details")).
		Where(sq.Eq{q("UUID"): runID}).
		ToSql()
	if err != nil {
		tx.Rollback()
		return "", "", 0, 0, util.NewInternalServerError(err, "Failed to build retry claim select query for run %s", runID)
	}
	row := tx.QueryRow(s.dbDialect.SelectForUpdate(selectSQL), selectArgs...)
	var nullableState sql.NullString
	var originalConditions string
	var originalFinishedAtInSec int64
	var currentGeneration int64
	var retryClaimedAtInSec int64
	// Legacy rows predate the column, so it can still be NULL.
	var nullableStorageState sql.NullString
	if err := row.Scan(&nullableState, &originalConditions, &originalFinishedAtInSec, &currentGeneration, &retryClaimedAtInSec, &nullableStorageState); err != nil {
		tx.Rollback()
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", 0, 0, util.NewResourceNotFoundError("Run", runID)
		}
		return "", "", 0, 0, util.NewInternalServerError(err, "Failed to read run %s for retry claim", runID)
	}
	originalState := ""
	if nullableState.Valid {
		originalState = nullableState.String
	}

	// RetryRun checks this before taking the lock, but ArchiveExpiredRuns can
	// commit ARCHIVED between that read and this one. Rejecting here, before any
	// mutation, keeps a run from ending up RUNNING and ARCHIVED at once.
	if model.StorageState(nullableStorageState.String).ToV2() == model.StorageStateArchived {
		tx.Rollback()
		return "", "", 0, 0, NewArchivedRunRetryError(runID)
	}

	// Verify the locked row is still in a terminal state. Between the
	// earlier CanRetry check and lock acquisition, another retry may have
	// claimed the row (PENDING) or the run may have transitioned to an
	// active state (RUNNING, PAUSED, CANCELING).
	isTerminal := terminalRunStateValues[originalState]
	// Legacy v1 rows have State NULL/empty; derive terminal status from Conditions.
	if !isTerminal && originalState == "" {
		isTerminal = terminalRunStateValues[originalConditions]
	}
	if !isTerminal {
		// Allow a new claim to take over an expired one, but only when the
		// caller has explicitly authorized it after reconciling against
		// Kubernetes (RetryRun proves the previous claim's workflow was
		// never applied before setting takeoverExpiredClaim). A previous
		// retry that crashed after committing its claim but before creating
		// the workflow leaves the row PENDING with no workflow to report it;
		// without takeover the run would be stuck forever (not terminal, so
		// not claimable; FinishedAtInSec=0, so invisible to GC). Expiry is
		// re-checked here under the row lock as defense in depth.
		isAbandonedClaim := takeoverExpiredClaim &&
			originalState == string(model.RuntimeStatePending) &&
			currentGeneration > 0 &&
			(retryClaimedAtInSec == 0 || s.time.Now().Unix()-retryClaimedAtInSec > RetryClaimGraceSeconds)
		if !isAbandonedClaim {
			tx.Rollback()
			return "", "", 0, 0, util.NewBadRequestError(
				fmt.Errorf("run is not in a terminal state: State=%q Conditions=%q", originalState, originalConditions),
				"Cannot claim run %s for retry: not in a terminal state", runID)
		}
		glog.Warningf("Run %s has an abandoned retry claim (generation %d, claimed at %d); taking it over", runID, currentGeneration, retryClaimedAtInSec)
	}

	// Atomically transition to PENDING and increment RetryGeneration.
	// The new generation acts as a unique claim token that fences stale
	// workflow reporters and prevents ABA rollback.
	newGeneration := currentGeneration + 1
	claimSQL, claimArgs, err := qb.
		Update(q("run_details")).
		Set(q("State"), model.RuntimeStatePending.ToString()).
		Set(q("Conditions"), string(model.RuntimeStatePending.ToExecutionPhase())).
		Set(q("FinishedAtInSec"), 0).
		Set(q("RetryGeneration"), newGeneration).
		Set(q("RetryClaimedAtInSec"), s.time.Now().Unix()).
		Where(sq.Eq{q("UUID"): runID}).
		ToSql()
	if err != nil {
		tx.Rollback()
		return "", "", 0, 0, util.NewInternalServerError(err, "Failed to build retry claim query for run %s", runID)
	}
	if _, err := tx.Exec(claimSQL, claimArgs...); err != nil {
		tx.Rollback()
		return "", "", 0, 0, util.NewInternalServerError(err, "Failed to execute retry claim for run %s", runID)
	}

	if err := tx.Commit(); err != nil {
		return "", "", 0, 0, util.NewInternalServerError(err, "Failed to commit retry claim for run %s", runID)
	}
	return originalState, originalConditions, originalFinishedAtInSec, newGeneration, nil
}

func (s *RunStore) RollbackRetryClaim(runID string, originalState string, originalConditions string, originalFinishedAtInSec int64, claimGeneration int64) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	rollbackSQL, rollbackArgs, err := qb.
		Update(q("run_details")).
		Set(q("State"), originalState).
		Set(q("Conditions"), originalConditions).
		Set(q("FinishedAtInSec"), originalFinishedAtInSec).
		// Clear the claim timestamp so the reporter's orphaned-claim
		// recovery does not treat this restored terminal row as claimed.
		Set(q("RetryClaimedAtInSec"), 0).
		Where(sq.And{
			sq.Eq{q("UUID"): runID},
			sq.Eq{q("RetryGeneration"): claimGeneration},
		}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build rollback query for run %s", runID)
	}
	_, err = s.db.Exec(rollbackSQL, rollbackArgs...)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to rollback retry claim for run %s", runID)
	}
	return nil
}

func (s *RunStore) ArchiveExpiredRuns(archiveCutoffEpoch int64, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 100
	}
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	selectSQL, selectArgs, err := qb.
		Select(q("UUID")).
		From(q("run_details")).
		Where(sq.And{
			// Match terminal runs by State column, or by Conditions column
			// for legacy v1 rows where State is NULL/empty (ToV2() derives
			// State from Conditions at read time but does not backfill the DB).
			sq.Or{
				sq.Eq{q("State"): terminalRunStateStrings},
				sq.And{
					sq.Or{sq.Eq{q("State"): ""}, sq.Expr(q("State") + " IS NULL")},
					sq.Eq{q("Conditions"): terminalRunStateStrings},
				},
			},
			sq.Lt{q("FinishedAtInSec"): archiveCutoffEpoch},
			sq.Gt{q("FinishedAtInSec"): 0},
			// Positive match on the closed set of non-archived storage states
			// (plus NULL for legacy rows) so idx_run_gc_lifecycle's leading
			// StorageState column can serve this query; NOT IN cannot use it.
			sq.Or{
				sq.Eq{q("StorageState"): nonArchivedStorageStateStrings},
				sq.Expr(q("StorageState") + " IS NULL"),
			},
		}).
		OrderBy(q("FinishedAtInSec") + " ASC").
		Limit(uint64(batchSize)).
		ToSql()
	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to build query for archiving expired runs")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to start transaction for archiving expired runs")
	}
	defer tx.Rollback()

	rows, err := tx.Query(selectSQL, selectArgs...)
	if err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to query expired runs for archiving")
	}
	defer rows.Close()

	var uuids []string
	for rows.Next() {
		var uuid string
		if err := rows.Scan(&uuid); err != nil {
			tx.Rollback()
			return 0, util.NewInternalServerError(err, "Failed to scan run UUID during archive")
		}
		uuids = append(uuids, uuid)
	}
	if err := rows.Err(); err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to iterate expired runs for archiving")
	}

	if len(uuids) == 0 {
		if err := tx.Commit(); err != nil {
			return 0, util.NewInternalServerError(err, "Failed to commit transaction for archiving expired runs")
		}
		return 0, nil
	}

	updateSQL, updateArgs, err := qb.
		Update(q("run_details")).
		Set(q("StorageState"), model.StorageStateArchived.ToString()).
		// Start the archived-run observation window at archival time; the
		// delete pass measures ARCHIVED_RUNS_RETENTION_TIME from this value.
		Set(q("ArchivedAtInSec"), s.time.Now().Unix()).
		Where(sq.And{
			sq.Eq{q("UUID"): uuids},
			sq.Lt{q("FinishedAtInSec"): archiveCutoffEpoch},
			sq.Gt{q("FinishedAtInSec"): 0},
		}).
		ToSql()
	if err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to build update query for archiving expired runs")
	}

	result, err := tx.Exec(updateSQL, updateArgs...)
	if err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to archive expired runs")
	}

	if err := tx.Commit(); err != nil {
		return 0, util.NewInternalServerError(err, "Failed to commit transaction for archiving expired runs")
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to read affected row count after archiving expired runs")
	}
	return affected, nil
}

// releaseRuntimeRuns deletes the runtime records of uuids in tx and returns the
// runs that may be deleted. Runs that still hold a workload or workspace are
// left out, because nothing else refers to those. Other engines' runs are
// returned unchanged.
func (s *RunStore) releaseRuntimeRuns(tx *sql.Tx, uuids []string) ([]string, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	collect := func(builder sq.SelectBuilder) (map[string]bool, error) {
		ids, err := queryIDs(tx, builder)
		found := make(map[string]bool, len(ids))
		for _, id := range ids {
			found[id] = true
		}
		return found, err
	}
	owned, err := collect(qb.Select(q("RunUUID")).From(q("runtime_runs")).Where(sq.Eq{q("RunUUID"): uuids}))
	if err != nil {
		return nil, err
	}
	if len(owned) == 0 {
		return uuids, nil
	}
	withWorkspace, err := collect(qb.Select(q("RunUUID")).From(q("runtime_runs")).Where(sq.And{
		sq.Eq{q("RunUUID"): uuids},
		sq.NotEq{q("WorkspaceReference"): nil},
		sq.NotEq{q("WorkspaceReference"): ""},
	}))
	if err != nil {
		return nil, err
	}
	withAttempts, err := collect(qb.Select(q("RunUUID")).From(q("runtime_tasks")).Where(sq.Eq{q("RunUUID"): uuids}))
	if err != nil {
		return nil, err
	}
	var deletable, released []string
	for _, uuid := range uuids {
		switch {
		case withWorkspace[uuid] || withAttempts[uuid]:
			// Kept until the runtime has released what it holds.
		case owned[uuid]:
			released = append(released, uuid)
			deletable = append(deletable, uuid)
		default:
			deletable = append(deletable, uuid)
		}
	}
	if len(released) > 0 {
		query, args, err := qb.Delete(q("runtime_runs")).Where(sq.Eq{q("RunUUID"): released}).ToSql()
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(query, args...); err != nil {
			return nil, err
		}
	}
	return deletable, nil
}

// archivedRunsHeldByRuntime returns archived runs with a workload or workspace
// left. The tables are queried separately: see DeleteExpiredArchivedRuns.
func (s *RunStore) archivedRunsHeldByRuntime() ([]string, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	collect := func(builder sq.SelectBuilder, into map[string]bool) error {
		ids, err := queryIDs(s.db, builder)
		for _, id := range ids {
			into[id] = true
		}
		return err
	}
	holding := map[string]bool{}
	if err := collect(qb.Select(q("RunUUID")).Distinct().From(q("runtime_tasks")), holding); err != nil {
		return nil, err
	}
	if err := collect(qb.Select(q("RunUUID")).From(q("runtime_runs")).Where(sq.And{
		sq.NotEq{q("WorkspaceReference"): nil},
		sq.NotEq{q("WorkspaceReference"): ""},
	}), holding); err != nil {
		return nil, err
	}
	if len(holding) == 0 {
		return nil, nil
	}
	// Most held runs are still executing, so keep only archived ones.
	uuids := make([]string, 0, len(holding))
	for uuid := range holding {
		uuids = append(uuids, uuid)
	}
	sort.Strings(uuids)
	archived := map[string]bool{}
	err := inChunksOfRunIDs(uuids, func(chunk []string) error {
		return collect(qb.Select(q("UUID")).From(q("run_details")).Where(sq.And{
			sq.Eq{q("UUID"): chunk},
			sq.Eq{q("StorageState"): archivedStorageStateStrings},
		}), archived)
	})
	if err != nil {
		return nil, err
	}
	held := make([]string, 0, len(archived))
	for _, uuid := range uuids {
		if archived[uuid] {
			held = append(held, uuid)
		}
	}
	return held, nil
}

func (s *RunStore) DeleteExpiredArchivedRuns(deleteCutoffEpoch int64, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 100
	}
	// Candidate selection runs as two index-aligned queries. Rows archived
	// since ArchivedAtInSec existed are driven by idx_run_gc_archived
	// (StorageState, ArchivedAtInSec); a single combined query would be
	// driven by the finish-time index and, after a mass archival, would
	// re-scan the entire old finish-time range every tick only to reject
	// fresh archival timestamps. Legacy rows (ArchivedAtInSec=0) are driven
	// by idx_run_gc_lifecycle (StorageState, FinishedAtInSec); that set only
	// shrinks, so its scan cost drains to zero. Legacy candidates fill the
	// batch first: they are by definition the oldest rows, and draining that
	// bounded set first ends the dual-query era instead of starving it
	// behind a steady stream of current-format rows.
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	// Exclude runs the KFP runtime still holds something for before cutting the
	// batch, or they could fill every batch.
	//
	// They are excluded by ID: MySQL refuses to compare columns across tables
	// with different collations.
	runtimeTables := true
	var held []string
	var err error
	if s.hasRuntimeTables != nil {
		// Asked before the transaction, which may hold the only connection.
		if runtimeTables, err = s.hasRuntimeTables(); err != nil {
			return 0, util.NewInternalServerError(err, "Failed to read the runs the KFP runtime still holds")
		}
	}
	if runtimeTables {
		if held, err = s.archivedRunsHeldByRuntime(); err != nil {
			return 0, util.NewInternalServerError(err, "Failed to read the runs the KFP runtime still holds")
		}
	}
	candidates := func(conditions sq.And) sq.And {
		if len(held) > 0 {
			conditions = append(conditions, sq.NotEq{q("UUID"): held})
		}
		return conditions
	}

	currentSQL, currentArgs, err := qb.
		Select(q("UUID")).
		From(q("run_details")).
		Where(candidates(sq.And{
			sq.Eq{q("StorageState"): archivedStorageStateStrings},
			// Observation window measured from archival time.
			sq.Gt{q("ArchivedAtInSec"): 0},
			sq.Lt{q("ArchivedAtInSec"): deleteCutoffEpoch},
			// Conservative extra bound: never deletable less than the
			// retention period after the run finished (covers runs archived
			// while still running). Filter only; ArchivedAtInSec drives.
			sq.Lt{q("FinishedAtInSec"): deleteCutoffEpoch},
			sq.Gt{q("FinishedAtInSec"): 0},
		})).
		OrderBy(q("ArchivedAtInSec") + " ASC").
		Limit(uint64(batchSize)).
		ToSql()
	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to build query for deleting expired archived runs")
	}
	legacySQL, legacyArgs, err := qb.
		Select(q("UUID")).
		From(q("run_details")).
		Where(candidates(sq.And{
			sq.Eq{q("StorageState"): archivedStorageStateStrings},
			// Rows archived before ArchivedAtInSec existed carry 0 and fall
			// back to the finish-time bound.
			sq.Eq{q("ArchivedAtInSec"): 0},
			sq.Lt{q("FinishedAtInSec"): deleteCutoffEpoch},
			sq.Gt{q("FinishedAtInSec"): 0},
		})).
		OrderBy(q("FinishedAtInSec") + " ASC").
		Limit(uint64(batchSize)).
		ToSql()
	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to build legacy query for deleting expired archived runs")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to start transaction for deleting expired archived runs")
	}
	defer tx.Rollback()

	// Lock the candidate rows for the duration of the transaction so a
	// concurrent unarchive cannot flip StorageState between this select and the
	// deletes below, which would otherwise delete a run the user just restored.
	var uuids []string
	for _, candidateQuery := range []struct {
		sql  string
		args []interface{}
	}{{legacySQL, legacyArgs}, {currentSQL, currentArgs}} {
		if len(uuids) >= batchSize {
			break
		}
		lockedCandidateRows, err := tx.Query(s.dbDialect.SelectForUpdate(candidateQuery.sql), candidateQuery.args...)
		if err != nil {
			tx.Rollback()
			return 0, util.NewInternalServerError(err, "Failed to query expired archived runs for deletion")
		}
		for lockedCandidateRows.Next() && len(uuids) < batchSize {
			var uuid string
			if scanError := lockedCandidateRows.Scan(&uuid); scanError != nil {
				lockedCandidateRows.Close()
				tx.Rollback()
				return 0, util.NewInternalServerError(scanError, "Failed to scan run UUID during delete")
			}
			uuids = append(uuids, uuid)
		}
		iterationError := lockedCandidateRows.Err()
		lockedCandidateRows.Close()
		if iterationError != nil {
			tx.Rollback()
			return 0, util.NewInternalServerError(iterationError, "Failed to iterate expired archived runs for deletion")
		}
	}

	if len(uuids) == 0 {
		if err := tx.Commit(); err != nil {
			return 0, util.NewInternalServerError(err, "Failed to commit transaction for deleting expired archived runs")
		}
		return 0, nil
	}

	// Re-verify locked rows still match all deletion predicates.
	// Between the initial SELECT and the lock acquisition, RetryRun may have
	// reset FinishedAtInSec to 0 (relaunching the workflow), or UnarchiveRun
	// may have flipped StorageState back to AVAILABLE. Deleting such rows
	// would orphan an active workflow or destroy a run the user just restored.
	verifySQL, verifyArgs, err := qb.
		Select(q("UUID")).
		From(q("run_details")).
		Where(sq.And{
			sq.Eq{q("UUID"): uuids},
			sq.Eq{q("StorageState"): archivedStorageStateStrings},
			sq.Lt{q("FinishedAtInSec"): deleteCutoffEpoch},
			sq.Gt{q("FinishedAtInSec"): 0},
			sq.Or{
				sq.Eq{q("ArchivedAtInSec"): 0},
				sq.Lt{q("ArchivedAtInSec"): deleteCutoffEpoch},
			},
		}).ToSql()
	if err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to build re-verification query for deletion candidates")
	}
	verifyRows, err := tx.Query(verifySQL, verifyArgs...)
	if err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to re-verify deletion candidates")
	}
	var verifiedUUIDs []string
	for verifyRows.Next() {
		var uuid string
		if err := verifyRows.Scan(&uuid); err != nil {
			verifyRows.Close()
			tx.Rollback()
			return 0, util.NewInternalServerError(err, "Failed to scan verified UUID during delete")
		}
		verifiedUUIDs = append(verifiedUUIDs, uuid)
	}
	verifyRows.Close()
	if err := verifyRows.Err(); err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to iterate re-verified deletion candidates")
	}

	if len(verifiedUUIDs) == 0 {
		if err := tx.Commit(); err != nil {
			return 0, util.NewInternalServerError(err, "Failed to commit transaction after re-verification filtered all candidates")
		}
		return 0, nil
	}
	uuids = verifiedUUIDs

	// KFP runtime runs are deleted with their record, and only when nothing is
	// held. A server since reconfigured for Argo Workflows can reach this.
	if runtimeTables {
		uuids, err = s.releaseRuntimeRuns(tx, uuids)
		if err != nil {
			tx.Rollback()
			return 0, util.NewInternalServerError(err, "Failed to check expired archived runs of the KFP runtime")
		}
	}
	if len(uuids) == 0 {
		if err := tx.Commit(); err != nil {
			return 0, util.NewInternalServerError(err, "Failed to commit transaction after keeping runs the KFP runtime still holds")
		}
		return 0, nil
	}

	// Delete from dependent tables in child-first order.
	deleteMetricsSQL, deleteMetricsArgs, err := qb.Delete(q("run_metrics")).Where(sq.Eq{q("RunUUID"): uuids}).ToSql()
	if err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to build delete query for run_metrics")
	}
	if _, execError := tx.Exec(deleteMetricsSQL, deleteMetricsArgs...); execError != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(execError, "Failed to delete run_metrics for expired archived runs")
	}

	for _, uuid := range uuids {
		if err := s.taskStore.DeleteTasksForRun(tx, uuid); err != nil {
			return 0, util.NewInternalServerError(err, "Failed to delete tasks for expired archived runs")
		}
	}

	deleteReferencesSQL, deleteReferencesArgs, err := qb.
		Delete(q("resource_references")).
		Where(sq.And{
			sq.Eq{q("ResourceType"): model.RunResourceType},
			sq.Eq{q("ResourceUUID"): uuids},
		}).ToSql()
	if err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to build delete query for resource_references")
	}
	if _, execError := tx.Exec(deleteReferencesSQL, deleteReferencesArgs...); execError != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(execError, "Failed to delete resource_references for expired archived runs")
	}

	deleteRunsSQL, deleteRunsArgs, err := qb.Delete(q("run_details")).Where(sq.Eq{q("UUID"): uuids}).ToSql()
	if err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to build delete query for run_details")
	}
	result, err := tx.Exec(deleteRunsSQL, deleteRunsArgs...)
	if err != nil {
		tx.Rollback()
		return 0, util.NewInternalServerError(err, "Failed to delete expired archived runs")
	}

	if commitError := tx.Commit(); commitError != nil {
		return 0, util.NewInternalServerError(commitError, "Failed to commit transaction for deleting expired archived runs")
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to read affected row count after deleting expired archived runs")
	}
	return affected, nil
}

// Returns a new RunStore.
func NewRunStore(db *sql.DB, time util.TimeInterface, d dialect.DBDialect) *RunStore {
	return &RunStore{
		db:                     db,
		resourceReferenceStore: NewResourceReferenceStore(db, nil, d),
		taskStore:              NewTaskStore(db, time, util.NewUUIDGenerator(), d),
		time:                   time,
		dbDialect:              d,
	}
}

// WithRuntimeTablesIn returns a store that uses the KFP runtime's tables only
// once runtime finds them.
func (s *RunStore) WithRuntimeTablesIn(runtime *RuntimeStore) *RunStore {
	store := *s
	store.hasRuntimeTables = runtime.HasTables
	return &store
}

func (s *RunStore) TerminateRun(runId string) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	terminable := sq.And{
		sq.Eq{q("UUID"): runId},
		effectiveStatePredicate(
			q,
			model.RuntimeStatePaused,
			model.RuntimeStatePending,
			model.RuntimeStateRunning,
			model.RuntimeStateUnspecified,
			model.RuntimeStateCancelling,
		),
	}

	tx, err := s.db.Begin()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to start transaction for terminating run %s", runId)
	}
	defer tx.Rollback()

	// Lock the row so the history read below and the update cannot interleave
	// with another state transition.
	selectSQL, selectArgs, err := qb.
		Select(q("StateHistory")).
		From(q("run_details")).
		Where(terminable).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build query for terminating run %s", runId)
	}
	var stateHistoryString sql.NullString
	if err := tx.QueryRow(s.dbDialect.SelectForUpdate(selectSQL), selectArgs...).Scan(&stateHistoryString); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return util.NewInvalidInputError("Failed to terminate a run %s. Row not found", runId)
		}
		return util.NewInternalServerError(err, "Failed to read run %s for termination", runId)
	}
	var stateHistory []*model.RuntimeStatus
	if stateHistoryString.Valid && stateHistoryString.String != "" {
		if err := json.Unmarshal([]byte(stateHistoryString.String), &stateHistory); err != nil {
			return util.NewInternalServerError(err, "Failed to parse state history of run %s", runId)
		}
	}
	// Terminating an already-canceling run is idempotent, so record the
	// transition only once.
	if len(stateHistory) == 0 || stateHistory[len(stateHistory)-1].State != model.RuntimeStateCancelling {
		stateHistory = append(stateHistory, &model.RuntimeStatus{
			UpdateTimeInSec: s.time.Now().Unix(),
			State:           model.RuntimeStateCancelling,
		})
	}
	updatedHistory, err := json.Marshal(stateHistory)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to serialize state history of run %s", runId)
	}

	updateSQL, updateArgs, err := qb.
		Update(q("run_details")).
		SetMap(sq.Eq{
			q("Conditions"):   string(model.RuntimeStateCancelling.ToExecutionPhase()),
			q("State"):        model.RuntimeStateCancelling.ToString(),
			q("StateHistory"): string(updatedHistory),
		}).
		Where(terminable).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build query for terminating run %s", runId)
	}
	result, err := tx.Exec(updateSQL, updateArgs...)
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to terminate a run %s. Error: '%v'", runId, err.Error())
	}

	r, err := result.RowsAffected()
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to verify termination of run %s", runId)
	}
	if r != 1 {
		return util.NewInvalidInputError("Failed to terminate a run %s. Row not found", runId)
	}
	if err := tx.Commit(); err != nil {
		return util.NewInternalServerError(err, "Failed to commit termination of run %s", runId)
	}
	return nil
}

// UpdateRunPluginsOutput updates only the PluginsOutput column for the given
// run, leaving all other columns untouched. This avoids redundant writes of
// core run fields (State, Conditions, WorkflowRuntimeManifest, etc.) when
// plugin handlers need to persist their output after the run state has already
// been committed.
func (s *RunStore) UpdateRunPluginsOutput(runID string, pluginsOutput *model.LargeText) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	sql, args, err := qb.
		Update(q("run_details")).
		SetMap(sq.Eq{
			q("PluginsOutput"): largeTextToNullableSQL(pluginsOutput),
		}).
		Where(sq.Eq{q("UUID"): runID}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create query to update plugins output for run %s", runID)
	}
	result, err := s.db.Exec(sql, args...)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to update plugins output for run %s", runID)
	}
	r, err := result.RowsAffected()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to update plugins output for run %s", runID)
	}
	if r == 0 {
		return util.Wrap(util.NewResourceNotFoundError("Run", runID), "Failed to update plugins output for run")
	}
	return nil
}

func (s *RunStore) GetRunByRecurringRunIDAndDisplayName(recurringRunID, displayName string) (string, error) {
	q := s.dbDialect.QuoteIdentifier
	query, args, err := s.dbDialect.FinalizeSelect(recurringRunReplayQuery(q, recurringRunID, displayName))
	if err != nil {
		return "", util.NewInternalServerError(err, "Failed to build query for idempotency check")
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return "", util.NewInternalServerError(err, "Failed to check for existing run")
	}
	defer rows.Close()
	if rows.Next() {
		var uuid string
		if err := rows.Scan(&uuid); err != nil {
			return "", util.NewInternalServerError(err, "Failed to scan existing run UUID")
		}
		return uuid, nil
	}
	if err := rows.Err(); err != nil {
		return "", util.NewInternalServerError(err, "Failed to check for existing run")
	}
	return "", nil
}
