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
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func guardedReport() *util.ScheduledWorkflow {
	return util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		TypeMeta:   metav1.TypeMeta{APIVersion: "kubeflow.org/v2beta1", Kind: "ScheduledWorkflow"},
		ObjectMeta: metav1.ObjectMeta{UID: "1", Name: "pp1", Namespace: "n1", Generation: 2},
		Spec:       swfapi.ScheduledWorkflowSpec{Enabled: true},
	})
}

func TestUpdateJobWithGuard_StaleReportPreservesDisabledMode(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()
	require.NoError(t, store.ChangeJobModeAtGeneration("1", false, 0))
	guardCalled := false
	guard := func(context.Context) (bool, error) { guardCalled = true; return false, nil }
	err := store.UpdateJobWithGuard(context.Background(), guardedReport(), guard)
	require.NoError(t, err)
	job, err := store.GetJob("1")
	require.NoError(t, err)
	require.False(t, job.Enabled, "an old ENABLE report must not undo a completed Disable")
	require.True(t, guardCalled)
}

func TestUpdateJobWithGuard_SkipsLiveReadForFencedReports(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fence int64
	}{
		{"older report", 3},
		{"deleted workflow", DeletedScheduledWorkflowGeneration},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _, store := initializeDBAndStore()
			defer db.Close()
			require.NoError(t, store.ChangeJobModeAtGeneration("1", false, tc.fence))
			before, err := store.GetJob("1")
			require.NoError(t, err)
			err = store.UpdateJobWithGuard(context.Background(), guardedReport(), func(context.Context) (bool, error) {
				t.Error("obsolete report reached Kubernetes")
				return false, context.DeadlineExceeded
			})
			require.NoError(t, err)
			after, err := store.GetJob("1")
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestUpdateJobWithGuard_CurrentReportPreservesStandaloneEdits(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()
	swf := guardedReport()
	swf.Spec.Enabled = false
	swf.Spec.MaxConcurrency = util.Int64Pointer(17)
	swf.Spec.NoCatchup = util.BoolPointer(true)
	require.NoError(t, store.UpdateJobWithGuard(context.Background(), swf, func(context.Context) (bool, error) { return true, nil }))
	job, err := store.GetJob("1")
	require.NoError(t, err)
	require.False(t, job.Enabled)
	require.Equal(t, int64(17), job.MaxConcurrency)
	require.True(t, job.NoCatchup)
}

func TestUpdateJobWithGuard_GuardFailureAndMissingJob(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()
	swf := guardedReport()
	swf.Spec.Enabled = false
	err := store.UpdateJobWithGuard(context.Background(), swf, func(context.Context) (bool, error) { return false, errors.New("Kubernetes unavailable") })
	require.EqualError(t, err, "Kubernetes unavailable")
	job, err := store.GetJob("1")
	require.NoError(t, err)
	require.True(t, job.Enabled)
	swf.UID = "missing"
	called := false
	err = store.UpdateJobWithGuard(context.Background(), swf, func(context.Context) (bool, error) { called = true; return true, nil })
	require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "%v", err)
	require.False(t, called)
	require.Error(t, store.UpdateJobWithGuard(context.Background(), guardedReport(), nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, store.UpdateJobWithGuard(ctx, guardedReport(), func(context.Context) (bool, error) { called = true; return true, nil }))
	require.False(t, called)
}

// This driver verifies transaction ordering and production SQL dialects. It does
// not simulate the database engine's row locks; those require engine integration.
type jobGuardConnector struct {
	events    []string
	lockQuery string
	missing   bool
	queryErr  error
	execErr   error
	commitErr error
	ctx       context.Context
}

func (c *jobGuardConnector) Connect(context.Context) (driver.Conn, error) {
	return &jobGuardConn{c}, nil
}
func (c *jobGuardConnector) Driver() driver.Driver { return nil }

type jobGuardConn struct{ state *jobGuardConnector }

func (c *jobGuardConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected Prepare")
}
func (c *jobGuardConn) Close() error              { return nil }
func (c *jobGuardConn) Begin() (driver.Tx, error) { return nil, errors.New("use BeginTx") }
func (c *jobGuardConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	c.state.events = append(c.state.events, "begin")
	c.state.ctx = ctx
	return c, nil
}
func (c *jobGuardConn) Commit() error {
	c.state.events = append(c.state.events, "commit")
	return c.state.commitErr
}
func (c *jobGuardConn) Rollback() error {
	c.state.events = append(c.state.events, "rollback")
	return nil
}
func (c *jobGuardConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if ctx != c.state.ctx {
		return nil, errors.New("lock lost caller context")
	}
	if len(args) != 1 || args[0].Value != "1" {
		return nil, errors.New("wrong job lock")
	}
	if strings.Contains(query, "recurring_run_report_states") {
		c.state.events = append(c.state.events, "read-generation")
		return &errStreamRows{cols: []string{"Generation"}}, nil
	}
	c.state.events = append(c.state.events, "lock")
	c.state.lockQuery = query
	if c.state.queryErr != nil {
		return nil, c.state.queryErr
	}
	rows := &errStreamRows{cols: []string{"UUID"}}
	if !c.state.missing {
		rows.firstRow = []driver.Value{"1"}
	}
	return rows, nil
}
func (c *jobGuardConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if ctx != c.state.ctx {
		return nil, errors.New("write lost caller context")
	}
	if strings.HasPrefix(query, "INSERT ") {
		c.state.events = append(c.state.events, "record-generation")
		return driver.RowsAffected(1), nil
	}
	if !strings.HasPrefix(query, "UPDATE ") {
		return nil, errors.New("unexpected write")
	}
	c.state.events = append(c.state.events, "update")
	if c.state.execErr != nil {
		return nil, c.state.execErr
	}
	return driver.RowsAffected(1), nil
}

func TestUpdateJobWithGuard_ProductionDialectLockOrdering(t *testing.T) {
	for _, engine := range []string{"mysql", "pgx"} {
		t.Run(engine, func(t *testing.T) {
			for _, scenario := range []string{"current", "stale", "guard-error", "missing", "lock-error", "write-error", "commit-error"} {
				t.Run(scenario, func(t *testing.T) {
					state := &jobGuardConnector{}
					switch scenario {
					case "missing":
						state.missing = true
					case "lock-error":
						state.queryErr = errors.New("lock unavailable")
					case "write-error":
						state.execErr = errors.New("write unavailable")
					case "commit-error":
						state.commitErr = errors.New("commit unavailable")
					}
					db := sql.OpenDB(state)
					defer db.Close()
					store := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, dialect.NewDBDialect(engine))
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					called := false
					err := store.UpdateJobWithGuard(ctx, guardedReport(), func(got context.Context) (bool, error) {
						called = true
						require.Equal(t, []string{"begin", "lock", "read-generation"}, state.events)
						require.Equal(t, ctx, got)
						state.events = append(state.events, "guard")
						if scenario == "guard-error" {
							return false, errors.New("guard unavailable")
						}
						return scenario != "stale", nil
					})
					lock := "SELECT `UUID` FROM `jobs` WHERE `UUID` = ? FOR UPDATE"
					if engine == "pgx" {
						lock = `SELECT "UUID" FROM "jobs" WHERE "UUID" = $1 FOR UPDATE`
					}
					require.Equal(t, lock, state.lockQuery)
					switch scenario {
					case "current":
						require.NoError(t, err)
						require.Equal(t, []string{"begin", "lock", "read-generation", "guard", "record-generation", "update", "commit"}, state.events)
					case "stale":
						require.NoError(t, err)
						require.Equal(t, []string{"begin", "lock", "read-generation", "guard", "rollback"}, state.events)
					case "guard-error":
						require.Error(t, err)
						require.Equal(t, []string{"begin", "lock", "read-generation", "guard", "rollback"}, state.events)
					case "missing", "lock-error":
						require.Error(t, err)
						require.False(t, called)
						require.Equal(t, []string{"begin", "lock", "rollback"}, state.events)
					case "write-error":
						require.Error(t, err)
						require.Equal(t, []string{"begin", "lock", "read-generation", "guard", "record-generation", "update", "rollback"}, state.events)
					case "commit-error":
						require.Error(t, err)
						require.Equal(t, []string{"begin", "lock", "read-generation", "guard", "record-generation", "update", "commit"}, state.events)
					}
				})
			}
		})
	}
}

// Use independent production-engine connections: PostgreSQL can skip a locked
// row when an UPDATE predicate excludes its last committed mode.
func TestJobModeWritesWaitForGuardedReportProductionDatabases(t *testing.T) {
	for _, engine := range []string{"mysql", "pgx"} {
		t.Run(engine, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, engine)
			for _, operation := range []string{"disable", "enable", "archive", "stale-archive"} {
				t.Run(operation, func(t *testing.T) {
					id := "mode-" + operation
					expID := util.NewDeterministicUUID("experiment-" + operation)
					wantEnabled := operation == "enable"
					jobs := NewJobStore(dbs[0], util.NewFakeTimeForEpoch(), nil, d)
					modeJobs := NewJobStore(dbs[1], util.NewFakeTimeForEpoch(), nil, d)
					experiments, err := NewExperimentStore(dbs[1], util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(expID, nil), d)
					require.NoError(t, err)
					_, err = experiments.CreateExperiment(&model.Experiment{Name: expID, Namespace: "test"})
					require.NoError(t, err)
					_, err = jobs.CreateJob(&model.Job{UUID: id, DisplayName: id, Namespace: "test", Enabled: wantEnabled, ExperimentId: expID})
					require.NoError(t, err)

					archive := operation == "archive" || operation == "stale-archive"
					generations := make(map[string]int64)
					const legacyID = "a-legacy"
					if operation == "stale-archive" {
						// This older job sorts before the locked one and only has a
						// legacy owner reference, forcing the membership subquery to run.
						_, err = jobs.CreateJob(&model.Job{UUID: legacyID, DisplayName: legacyID, Namespace: "test", Enabled: true})
						require.NoError(t, err)
						tx, err := dbs[0].Begin()
						require.NoError(t, err)
						defer tx.Rollback()
						require.NoError(t, NewResourceReferenceStore(dbs[0], nil, d).CreateResourceReferences(tx, []*model.ResourceReference{{
							ResourceUUID: legacyID, ResourceType: model.JobResourceType, ReferenceUUID: expID,
							ReferenceType: model.ExperimentResourceType, Relationship: model.OwnerRelationship,
						}}))
						require.NoError(t, tx.Commit())
						generations[legacyID] = 1
						// Put the contested job beyond the original 100-key batch.
						addArchiveJobs(t, jobs, expID, 100, generations)
					}
					if operation == "stale-archive" && engine == "mysql" {
						var logging bool
						require.NoError(t, dbs[1].QueryRow("SELECT @@GLOBAL.log_bin AND @@SESSION.sql_log_bin").Scan(&logging))
						if logging {
							_, err = dbs[1].Exec("SET SESSION binlog_format = 'STATEMENT'")
							require.NoError(t, err)
							defer func() {
								_, err := dbs[1].Exec("SET SESSION binlog_format = DEFAULT")
								require.NoError(t, err)
							}()
						}
					}

					waitingForLock := observeSessionLockWait(t, engine, dbs[1], dbs[2])
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					locked := make(chan struct{})
					release := make(chan struct{})
					var once sync.Once
					releaseReport := func() { once.Do(func() { close(release) }) }
					defer releaseReport()
					reportDone := make(chan error, 1)
					report := guardedReport()
					report.UID = types.UID(id)
					report.Spec.Enabled = !wantEnabled // A current direct CR edit, not yet committed to SQL.
					go func() {
						reportDone <- jobs.UpdateJobWithGuard(ctx, report, func(ctx context.Context) (bool, error) {
							close(locked)
							select {
							case <-release:
								return true, nil
							case <-ctx.Done():
								return false, ctx.Err()
							}
						})
					}()
					select {
					case <-locked:
					case err := <-reportDone:
						t.Fatalf("report failed before acquiring its row lock: %v", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					modeDone := make(chan error, 1)
					go func() {
						if archive {
							generations[id] = report.Generation + 1
							if operation == "stale-archive" {
								generations[id] = report.Generation - 1
							}
							modeDone <- experiments.ArchiveExperiment(expID, generations)
						} else {
							modeDone <- modeJobs.ChangeJobModeAtGeneration(id, wantEnabled, report.Generation+1)
						}
					}()
					completedEarly := false
					var modeErr error
					require.Eventually(t, func() bool {
						select {
						case modeErr = <-modeDone:
							completedEarly = true
							return true
						default:
						}
						waiting, err := waitingForLock(ctx)
						if err != nil {
							t.Errorf("inspect row-lock wait: %v", err)
							return false
						}
						return waiting
					}, 10*time.Second, 10*time.Millisecond, "mode write did not reach the report's row lock")
					require.False(t, completedEarly, "no-op %s returned before the locked report committed: %v", operation, modeErr)
					releaseReport()
					for _, done := range []<-chan error{reportDone, modeDone} {
						select {
						case err := <-done:
							require.NoError(t, err)
						case <-ctx.Done():
							t.Fatal(ctx.Err())
						}
					}
					job, err := jobs.GetJob(id)
					require.NoError(t, err)
					require.Equal(t, wantEnabled || operation == "stale-archive", job.Enabled, "the newest generation must win for %s", operation)
					if operation == "stale-archive" {
						legacy, err := jobs.GetJob(legacyID)
						require.NoError(t, err)
						require.False(t, legacy.Enabled)
					}
					if operation == "archive" {
						// The earlier Enable patched Kubernetes before archive but
						// returned to SQL only after the archive transaction committed.
						require.NoError(t, modeJobs.ChangeJobModeAtGeneration(id, true, report.Generation))
						job, err := jobs.GetJob(id)
						require.NoError(t, err)
						require.False(t, job.Enabled, "archive must fence the delayed Enable")
					}
				})
			}
		})
	}
}

// Capture the session ID before the operation takes its only connection.
func observeSessionLockWait(t *testing.T, engine string, session, observer *sql.DB) func(context.Context) (bool, error) {
	t.Helper()
	sessionQuery := "SELECT CONNECTION_ID()"
	waitQuery := `SELECT COUNT(*) FROM performance_schema.data_lock_waits w JOIN performance_schema.threads t ON t.THREAD_ID = w.REQUESTING_THREAD_ID WHERE t.PROCESSLIST_ID = ?`
	if engine == "pgx" {
		sessionQuery = "SELECT pg_backend_pid()"
		waitQuery = `SELECT COUNT(*) FROM pg_stat_activity WHERE pid = $1 AND wait_event_type = 'Lock'`
	}
	var sessionID int64
	require.NoError(t, session.QueryRow(sessionQuery).Scan(&sessionID))
	return func(ctx context.Context) (bool, error) {
		var count int
		err := observer.QueryRowContext(ctx, waitQuery, sessionID).Scan(&count)
		return count > 0, err
	}
}

func addArchiveJobs(t *testing.T, jobs *JobStore, expID string, count int, generations map[string]int64) {
	t.Helper()
	for i := range count {
		id := fmt.Sprintf("extra-job-%03d", i)
		_, err := jobs.CreateJob(&model.Job{UUID: id, DisplayName: id, Namespace: "test", ExperimentId: expID, Enabled: true})
		require.NoError(t, err)
		generations[id] = 1
	}
}

func TestArchiveExperiment_DisjointArchivesProductionDatabases(t *testing.T) {
	for _, engine := range []string{"mysql", "pgx"} {
		t.Run(engine, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, engine)
			jobs := NewJobStore(dbs[0], util.NewFakeTimeForEpoch(), nil, d)
			jobIDs := []string{"job-a", "job-b"}
			var experiments []*ExperimentStore
			var expIDs []string
			for i, id := range jobIDs {
				expID := util.NewDeterministicUUID(id)
				store, err := NewExperimentStore(dbs[i], util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(expID, nil), d)
				require.NoError(t, err)
				_, err = store.CreateExperiment(&model.Experiment{Name: expID, Namespace: "test"})
				require.NoError(t, err)
				_, err = jobs.CreateJob(&model.Job{UUID: id, DisplayName: id, Namespace: "test", ExperimentId: expID, Enabled: true})
				require.NoError(t, err)
				experiments = append(experiments, store)
				expIDs = append(expIDs, expID)
			}

			// A dense IN list can make MySQL scan unrelated primary keys.
			generationsA := map[string]int64{jobIDs[0]: 1}
			addArchiveJobs(t, jobs, expIDs[0], 101, generationsA)

			// Keep archive B waiting on its own job until archive A completes.
			// A locking membership scan in A would wait for B's unrelated job.
			blocker, err := dbs[2].Begin()
			require.NoError(t, err)
			defer blocker.Rollback()
			q := d.QuoteIdentifier
			lock, args, err := d.QueryBuilder().Select(q("UUID")).From(q("jobs")).Where(q("UUID")+" = ?", jobIDs[1]).ToSql()
			require.NoError(t, err)
			var lockedID string
			require.NoError(t, blocker.QueryRow(d.SelectForUpdate(lock), args...).Scan(&lockedID))
			waitingForLock := observeSessionLockWait(t, engine, dbs[1], dbs[3])
			archiveB := make(chan error, 1)
			go func() { archiveB <- experiments[1].ArchiveExperiment(expIDs[1], map[string]int64{jobIDs[1]: 1}) }()
			require.Eventually(t, func() bool {
				waiting, err := waitingForLock(t.Context())
				if err != nil {
					t.Errorf("inspect archive lock wait: %v", err)
				}
				return waiting
			}, 10*time.Second, 10*time.Millisecond, "archive B did not reach its job lock")
			archiveA := experiments[0].ArchiveExperiment(expIDs[0], generationsA)
			require.NoError(t, blocker.Rollback())
			archiveBErr := <-archiveB
			require.NoError(t, archiveA)
			require.NoError(t, archiveBErr)
			for i, id := range jobIDs {
				job, err := jobs.GetJob(id)
				require.NoError(t, err)
				require.False(t, job.Enabled)
				exp, err := experiments[i].GetExperiment(expIDs[i])
				require.NoError(t, err)
				require.Equal(t, model.StorageStateArchived, exp.StorageState)
			}
		})
	}
}

func TestJobStore_ObservedGenerationAndMissingClusterResourceSemantics(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()

	// Unreconciled generation report (ObservedGeneration == 0 or != Generation) must not advance ObservedEnabled.
	early := guardedReport()
	early.Generation = 2
	early.Spec.Enabled = false
	early.Status.ObservedGeneration = 0
	require.NoError(t, store.UpdateJobWithGuard(context.Background(), early, func(context.Context) (bool, error) { return true, nil }))
	job, err := store.GetJob("1")
	require.NoError(t, err)
	require.Equal(t, int64(2), job.DesiredGeneration)
	require.Zero(t, job.ObservedGeneration)
	require.Nil(t, job.ObservedEnabled)

	// Reconciled generation 2 sets ObservedGeneration=2 and ObservedEnabled=false.
	early.Status.ObservedGeneration = 2
	require.NoError(t, store.UpdateJobWithGuard(context.Background(), early, func(context.Context) (bool, error) { return true, nil }))
	job, err = store.GetJob("1")
	require.NoError(t, err)
	require.Equal(t, int64(2), job.ObservedGeneration)
	require.NotNil(t, job.ObservedEnabled)
	require.False(t, *job.ObservedEnabled)

	// Rapid enable (gen=3) followed by out-of-order stale disable (gen=2) must keep DesiredGeneration=3 and Enabled=true.
	require.NoError(t, store.ChangeJobModeAtGeneration("1", true, 3))
	require.NoError(t, store.ChangeJobModeAtGeneration("1", false, 2))
	job, err = store.GetJob("1")
	require.NoError(t, err)
	require.True(t, job.Enabled)
	require.Equal(t, int64(3), job.DesiredGeneration)
	require.Equal(t, int64(2), job.ObservedGeneration)

	// Multi-user UpdateJobStatus must never let a lower ObservedGeneration overwrite a higher one.
	staleStatus := guardedReport()
	staleStatus.Generation = 1
	staleStatus.Spec.Enabled = true
	staleStatus.Status.ObservedGeneration = 1
	require.NoError(t, store.UpdateJobStatus(staleStatus))
	job, err = store.GetJob("1")
	require.NoError(t, err)
	require.Equal(t, int64(2), job.ObservedGeneration)
	require.False(t, *job.ObservedEnabled)

	// Missing cluster resource on disable reconciles immediately without controller observation.
	require.NoError(t, store.ChangeJobModeAtGeneration("1", false, DeletedScheduledWorkflowGeneration))
	job, err = store.GetJob("1")
	require.NoError(t, err)
	require.False(t, job.Enabled)
	require.NotNil(t, job.ObservedEnabled)
	require.False(t, *job.ObservedEnabled)
	require.GreaterOrEqual(t, job.ObservedGeneration, job.DesiredGeneration)
}

func TestJobStore_MissingReportStateTableDuringUpgradeDoesNotFailReads(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()

	_, err := db.Exec("DROP TABLE recurring_run_report_states")
	require.NoError(t, err)

	job, err := store.GetJob("1")
	require.NoError(t, err)
	require.Zero(t, job.DesiredGeneration)
	require.Zero(t, job.ObservedGeneration)
	require.Nil(t, job.ObservedEnabled)
}

func TestJobStore_CreateJobPersistsInitialReportState(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()

	_, err := store.CreateJob(&model.Job{
		UUID:              "created-with-gen",
		DisplayName:       "created-with-gen",
		K8SName:           "created-with-gen",
		Namespace:         "n1",
		ExperimentId:      defaultFakeExpId,
		Enabled:           true,
		DesiredGeneration: 1,
		PipelineSpec: model.PipelineSpec{
			PipelineId: "1",
		},
	})
	require.NoError(t, err)

	got, err := store.GetJob("created-with-gen")
	require.NoError(t, err)
	require.Equal(t, int64(1), got.DesiredGeneration)
	require.Zero(t, got.ObservedGeneration)
	require.Nil(t, got.ObservedEnabled)
}

func TestJobStore_PreUpgradeDeletionFencePopulatedOnDisable(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()

	q := store.dbDialect.QuoteIdentifier
	insertSQL, insertArgs, err := store.dbDialect.QueryBuilder().
		Insert(q("recurring_run_report_states")).
		Columns(q("JobUUID"), q("Generation")).
		Values("1", DeletedScheduledWorkflowGeneration).
		ToSql()
	require.NoError(t, err)
	_, err = db.Exec(insertSQL, insertArgs...)
	require.NoError(t, err)

	// Ordinary controller reports remain fenced out by Generation=-1.
	report := guardedReport()
	report.Generation = 5
	report.Status.ObservedGeneration = 5
	require.NoError(t, store.UpdateJob(report))
	job, err := store.GetJob("1")
	require.NoError(t, err)
	require.Nil(t, job.ObservedEnabled)

	// Explicit missing-CR disable populates ObservedEnabled=false and ObservedGeneration=-1.
	require.NoError(t, store.ChangeJobModeAtGeneration("1", false, DeletedScheduledWorkflowGeneration))
	job, err = store.GetJob("1")
	require.NoError(t, err)
	require.False(t, job.Enabled)
	require.Equal(t, DeletedScheduledWorkflowGeneration, job.DesiredGeneration)
	require.Equal(t, DeletedScheduledWorkflowGeneration, job.ObservedGeneration)
	require.NotNil(t, job.ObservedEnabled)
	require.False(t, *job.ObservedEnabled)
}

func TestJobStore_UpdateJobStatusDoesNotAdvanceAPIModeFence(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()

	require.NoError(t, store.ChangeJobModeAtGeneration("1", false, 1))

	// Namespace user edit in multi-user mode produces generation 3; UpdateJobStatus
	// records observation at gen 3 without advancing the API mode fence beyond 1.
	report := guardedReport()
	report.Generation = 3
	report.Spec.Enabled = false
	report.Status.ObservedGeneration = 3
	require.NoError(t, store.UpdateJobStatus(report))

	job, err := store.GetJob("1")
	require.NoError(t, err)
	require.Equal(t, int64(1), job.DesiredGeneration)
	require.Equal(t, int64(3), job.ObservedGeneration)

	// A concurrent API Enable at generation 2 must still persist Enabled=true.
	require.NoError(t, store.ChangeJobModeAtGeneration("1", true, 2))
	job, err = store.GetJob("1")
	require.NoError(t, err)
	require.True(t, job.Enabled)
	require.Equal(t, int64(2), job.DesiredGeneration)
}

func TestJobStore_UpdateJobStatusIgnoresMismatchedObservedGenerationWhenUnrecorded(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()

	// Nothing recorded yet in recurring_run_report_states. A multi-user status
	// report with Generation=3 and Status.ObservedGeneration=2 must be ignored.
	report := guardedReport()
	report.Generation = 3
	report.Spec.Enabled = true
	report.Status.ObservedGeneration = 2

	require.NoError(t, store.UpdateJobStatus(report))
	job, err := store.GetJob("1")
	require.NoError(t, err)
	require.Zero(t, job.ObservedGeneration)
	require.Nil(t, job.ObservedEnabled)

	require.NoError(t, store.UpdateJob(report))
	job, err = store.GetJob("1")
	require.NoError(t, err)
	require.Zero(t, job.ObservedGeneration)
	require.Nil(t, job.ObservedEnabled)
}

type snapshotHookConnector struct {
	driver driver.Driver
	dsn    string
	onRead func(query string)
}

func (c *snapshotHookConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &snapshotHookConn{conn: conn, onRead: c.onRead}, nil
}

func (c *snapshotHookConnector) Driver() driver.Driver { return c.driver }

type snapshotHookConn struct {
	conn   driver.Conn
	onRead func(query string)
}

func (c *snapshotHookConn) Prepare(query string) (driver.Stmt, error) { return c.conn.Prepare(query) }
func (c *snapshotHookConn) Close() error                              { return c.conn.Close() }
func (c *snapshotHookConn) Begin() (driver.Tx, error)                 { return nil, errors.New("use BeginTx") }
func (c *snapshotHookConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if beginner, ok := c.conn.(driver.ConnBeginTx); ok {
		return beginner.BeginTx(ctx, opts)
	}
	return nil, errors.New("underlying connection does not implement ConnBeginTx")
}
func (c *snapshotHookConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.onRead != nil {
		c.onRead(query)
	}
	if queryer, ok := c.conn.(driver.QueryerContext); ok {
		return queryer.QueryContext(ctx, query, args)
	}
	return nil, errors.New("underlying connection does not implement QueryerContext")
}
func (c *snapshotHookConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if execer, ok := c.conn.(driver.ExecerContext); ok {
		return execer.ExecContext(ctx, query, args)
	}
	return nil, errors.New("underlying connection does not implement ExecerContext")
}

func TestJobStore_GetAndListJobsReadConsistentSnapshot(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "snapshot.db")
	gormDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, gormDB.AutoMigrate(model.AllModels()...))
	writerDB, err := gormDB.DB()
	require.NoError(t, err)
	defer writerDB.Close()

	sqliteDialect := dialect.NewDBDialect("sqlite")
	fakeTime := util.NewFakeTimeForEpoch()
	writerStore := NewJobStore(writerDB, fakeTime, nil, sqliteDialect)

	// Seed job "1" with Enabled=true at DesiredGeneration=1 and no controller observation yet.
	_, err = writerStore.CreateJob(&model.Job{
		UUID:              "1",
		DisplayName:       "job-1",
		K8SName:           "job-1",
		Namespace:         "n1",
		ExperimentId:      defaultFakeExpId,
		Enabled:           true,
		DesiredGeneration: 1,
		PipelineSpec:      model.PipelineSpec{PipelineId: "1"},
	})
	require.NoError(t, err)

	separateReportQueries := 0
	interleaved := false
	applyInterleaving := func() {
		if interleaved {
			return
		}
		interleaved = true
		require.NoError(t, writerStore.ChangeJobModeAtGeneration("1", false, 2))
		report := guardedReport()
		report.Generation = 3
		report.Spec.Enabled = true
		report.Status.ObservedGeneration = 3
		require.NoError(t, writerStore.UpdateJobStatus(report))
	}

	readerDB := sql.OpenDB(&snapshotHookConnector{
		driver: writerDB.Driver(),
		dsn:    dbPath,
		onRead: func(query string) {
			// If GetJob or ListJobs ever splits into a separate report-state query,
			// commit the interleaved writes right before it to expose snapshot skew.
			if strings.Contains(query, "recurring_run_report_states") && !strings.Contains(query, "LEFT JOIN") {
				separateReportQueries++
				applyInterleaving()
			}
		},
	})
	defer readerDB.Close()
	readerStore := NewJobStore(readerDB, fakeTime, nil, sqliteDialect)

	assertConsistentUnreconciled := func(job *model.Job, wantEnabled bool, wantDesired, wantObserved int64, wantObsEnabled *bool) {
		require.Equal(t, wantEnabled, job.Enabled)
		require.Equal(t, wantDesired, job.DesiredGeneration)
		require.Equal(t, wantObserved, job.ObservedGeneration)
		require.Equal(t, wantObsEnabled, job.ObservedEnabled)
	}

	opts, err := list.NewOptions(&model.Job{}, 10, "", nil)
	require.NoError(t, err)

	// 1. Pre-interleaving snapshot: Enabled=true, DesiredGeneration=1, no observation yet (PENDING).
	got, err := readerStore.GetJob("1")
	require.NoError(t, err)
	assertConsistentUnreconciled(got, true, 1, 0, nil)

	listed, total, _, err := readerStore.ListJobs(&model.FilterContext{}, opts)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, listed, 1)
	assertConsistentUnreconciled(listed[0], true, 1, 0, nil)
	require.Zero(t, separateReportQueries, "GetJob and ListJobs must read report state in the same query")

	// 2. Commit API disable at gen 2 and direct ScheduledWorkflow edit status-only report at gen 3 (enabled=true).
	applyInterleaving()

	// 3. Post-interleaving snapshot: Enabled=false, DesiredGeneration=2, ObservedGeneration=3, ObservedEnabled=true (PENDING, not RECONCILED).
	gotAfter, err := readerStore.GetJob("1")
	require.NoError(t, err)
	assertConsistentUnreconciled(gotAfter, false, 2, 3, util.BoolPointer(true))

	listedAfter, totalAfter, _, err := readerStore.ListJobs(&model.FilterContext{}, opts)
	require.NoError(t, err)
	require.Equal(t, 1, totalAfter)
	require.Len(t, listedAfter, 1)
	assertConsistentUnreconciled(listedAfter[0], false, 2, 3, util.BoolPointer(true))
	require.Zero(t, separateReportQueries, "GetJob and ListJobs must read report state in the same query")
}
