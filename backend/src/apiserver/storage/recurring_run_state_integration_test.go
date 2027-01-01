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
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// TestRecurringRunProductionDatabases uses disposable databases supplied through
// KFP_RECURRING_{MYSQL,POSTGRES}_TEST_DSN. It creates and removes only a uniquely
// named database (MySQL) or schema (PostgreSQL). The role needs DDL privileges
// and read access to lock-wait metadata (performance_schema on MySQL).
func TestRecurringRunProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			placeholder := "?"
			if driver == "pgx" {
				placeholder = "$1"
			}
			clock := util.NewFakeTimeForEpoch()
			jobs := make([]*JobStore, len(dbs))
			runs := make([]*RunStore, len(dbs))
			for i, db := range dbs {
				jobs[i] = NewJobStore(db, clock, nil, d)
				runs[i] = NewRunStore(db, clock, d)
			}
			createJob := func(t *testing.T, id string) {
				_, err := jobs[0].CreateJob(&model.Job{UUID: id, DisplayName: id, Namespace: "test", Enabled: true, MaxConcurrency: 1})
				require.NoError(t, err)
			}
			runFor := func(id, key string) *model.Run {
				return &model.Run{UUID: util.NewDeterministicUUID(id + "/tick/1"), DisplayName: key, RecurringRunId: id,
					Namespace: "test", RunDetails: model.RunDetails{State: model.RuntimeStateRunning}}
			}
			t.Run("pending-receipt", func(t *testing.T) {
				id := "pending-receipt"
				createJob(t, id)
				q := d.QuoteIdentifier
				query, args, err := d.QueryBuilder().Update(q("recurring_run_adoptions")).Set(q("Ready"), false).Where(sq.Eq{q("ID"): "legacy-2.18:" + id}).ToSql()
				require.NoError(t, err)
				_, err = dbs[0].Exec(query, args...)
				require.NoError(t, err)
				_, err = jobs[1].ClaimRecurringRun(id, "tick", 0, 100, 110, "")
				require.ErrorContains(t, err, "synchronization is pending")
			})
			t.Run("legacy-reference-capacity", func(t *testing.T) {
				id := "legacy-reference-capacity"
				createJob(t, id)
				status, err := NewDBStatusStore(dbs[0], d)
				require.NoError(t, err)
				orm, err := status.TransferDB()
				require.NoError(t, err)
				run := &model.Run{UUID: "historical-active", DisplayName: "historical-tick", RunDetails: model.RunDetails{Conditions: "Running"}}
				require.NoError(t, orm.Create(run).Error)
				require.NoError(t, orm.Create(&model.ResourceReference{ResourceUUID: run.UUID, ResourceType: model.RunResourceType, ReferenceUUID: id, ReferenceType: model.JobResourceType}).Error)
				replay, err := runs[1].GetRunByRecurringRunIDAndDisplayName(id, run.DisplayName)
				require.NoError(t, err)
				require.Equal(t, run.UUID, replay)
				_, err = jobs[1].ClaimRecurringRun(id, "tick", 0, 100, 110, "")
				require.ErrorContains(t, err, "maximum concurrency")
			})

			t.Run("startup-repair", func(t *testing.T) {
				id := "startup-repair"
				createJob(t, id)
				status, err := NewDBStatusStore(dbs[0], d)
				require.NoError(t, err)
				orm, err := status.TransferDB()
				require.NoError(t, err)
				state, err := jobs[0].ClaimRecurringRun(id, "pending", 0, 100, 110, "")
				require.NoError(t, err)
				page, err := PrepareRecurringRunStartupRepairs(orm, "startup-", 1, 200)
				require.NoError(t, err)
				require.Len(t, page, 1)
				require.Equal(t, id, page[0].ID)
				receipt, err := GetLegacyRecurringRunAdoptionForJob(orm, id)
				require.NoError(t, err)
				require.False(t, receipt.Ready)
				current, err := jobs[1].GetRecurringRunState(id)
				require.NoError(t, err)
				require.Equal(t, state, current)
				_, err = jobs[1].ClaimRecurringRun(id, "pending", 0, 100, 110, "")
				require.ErrorContains(t, err, "synchronization is pending")
				next, err := PrepareRecurringRunStartupRepairs(orm, id, 1, 200)
				require.NoError(t, err)
				require.Empty(t, next)
			})
			t.Run("startup-repair-allows-insert-between-page-keys", func(t *testing.T) {
				createJob(t, "zz-repair-a")
				createJob(t, "zz-repair-c")
				status, err := NewDBStatusStore(dbs[0], d)
				require.NoError(t, err)
				orm, err := status.TransferDB()
				require.NoError(t, err)
				attempted := false
				require.NoError(t, orm.Callback().Query().After("gorm:query").Register("test:insert-between-locked-jobs", func(tx *gorm.DB) {
					if _, locking := tx.Statement.Clauses["FOR"]; locking && !attempted && tx.Statement.Table == "jobs" {
						attempted = true
						// An overbroad InnoDB next-key lock makes this independent
						// connection hit its configured lock-wait timeout.
						_, err := jobs[1].CreateJob(&model.Job{UUID: "zz-repair-b", DisplayName: "new", Namespace: "test"})
						tx.AddError(err)
					}
				}))
				page, err := PrepareRecurringRunStartupRepairs(orm, "zz-repair-", 2, 200)
				require.NoError(t, err)
				require.True(t, attempted)
				require.Len(t, page, 2)
				require.Equal(t, "zz-repair-a", page[0].ID)
				require.Equal(t, "zz-repair-c", page[1].ID)
			})
			for _, sameKey := range []bool{false, true} {
				t.Run(fmt.Sprintf("concurrent-claims/same-key-%v", sameKey), func(t *testing.T) {
					id := fmt.Sprintf("claims-%v", sameKey)
					createJob(t, id)
					claims := make([]*model.RecurringRunState, len(dbs))
					errs := recurringConcurrent(len(dbs), func(i int) error {
						key := "tick"
						if !sameKey {
							key = fmt.Sprintf("tick-%d", i)
						}
						var err error
						claims[i], err = jobs[i].ClaimRecurringRun(id, key, 0, 100, int64(110+i), "version-a")
						return err
					})
					stored, err := jobs[0].GetRecurringRunState(id)
					require.NoError(t, err)
					require.Equal(t, int64(1), stored.LastRunIndex)
					successes := 0
					for i, err := range errs {
						if err == nil {
							successes++
							require.Equal(t, stored, claims[i])
						} else {
							require.ErrorContains(t, err, "pending")
						}
					}
					if sameKey {
						require.Equal(t, len(dbs), successes)
					} else {
						require.Equal(t, 1, successes)
					}
					// Concurrent retries persist one deterministic run and one completed tombstone.
					errs = recurringConcurrent(len(dbs), func(i int) error {
						_, err := runs[i].CreateRun(runFor(id, stored.RequestKey))
						return err
					})
					for _, err := range errs {
						require.NoError(t, err)
					}
					var count int
					require.NoError(t, dbs[0].QueryRow("SELECT COUNT(*) FROM "+d.QuoteIdentifier("run_details")+" WHERE "+d.QuoteIdentifier("JobUUID")+" = "+placeholder, id).Scan(&count))
					require.Equal(t, 1, count)
					completed, err := jobs[0].GetRecurringRunState(id)
					require.NoError(t, err)
					require.False(t, completed.Pending)
					// Every independent session must observe the committed active execution.
					errs = recurringConcurrent(len(dbs), func(i int) error {
						_, err := jobs[i].ClaimRecurringRun(id, "next-tick", 1, 200, 210, "")
						return err
					})
					for _, err := range errs {
						require.ErrorContains(t, err, "maximum concurrency")
					}
					require.NoError(t, runs[0].DeleteRun(runFor(id, stored.RequestKey).UUID))
					_, err = jobs[1].ClaimRecurringRun(id, stored.RequestKey, 1, 200, 210, "")
					require.ErrorContains(t, err, "already completed")
					next, err := jobs[1].ClaimRecurringRun(id, "next-tick", 1, 200, 210, "")
					require.NoError(t, err)
					require.Equal(t, int64(2), next.LastRunIndex)
				})
			}
			for _, disable := range []bool{false, true} {
				t.Run(fmt.Sprintf("blocked-claim/disable-%v", disable), func(t *testing.T) {
					id := fmt.Sprintf("blocked-%v", disable)
					createJob(t, id)
					var sessionID int64
					sessionQuery := "SELECT CONNECTION_ID()"
					if driver == "pgx" {
						sessionQuery = "SELECT pg_backend_pid()"
					}
					require.NoError(t, dbs[1].QueryRow(sessionQuery).Scan(&sessionID))
					tx, err := dbs[0].Begin()
					require.NoError(t, err)
					defer tx.Rollback()
					q := d.QuoteIdentifier
					qb := d.QueryBuilder()
					if disable {
						query, args, err := qb.Update(q("jobs")).Set(q("Enabled"), false).Where(sq.Eq{q("UUID"): id}).ToSql()
						require.NoError(t, err)
						_, err = tx.Exec(query, args...)
						require.NoError(t, err)
					} else {
						// Emulate the completion transaction: the state lock hides
						// the new active run until both changes commit together.
						query, args, err := qb.Update(q("recurring_run_states")).Set(q("Pending"), false).Where(sq.Eq{q("JobUUID"): id}).ToSql()
						require.NoError(t, err)
						_, err = tx.Exec(query, args...)
						require.NoError(t, err)
						run := runFor(id, "active")
						var dialector gorm.Dialector
						if driver == "mysql" {
							dialector = mysql.New(mysql.Config{Conn: tx, SkipInitializeWithVersion: true})
						} else {
							dialector = postgres.New(postgres.Config{Conn: tx})
						}
						orm, err := gorm.Open(dialector, &gorm.Config{SkipDefaultTransaction: true})
						require.NoError(t, err)
						require.NoError(t, orm.Create(run).Error)
					}
					result := make(chan error, 1)
					go func() { _, err := jobs[1].ClaimRecurringRun(id, "next-tick", 0, 100, 110, ""); result <- err }()
					// Observe an actual database lock wait; elapsed time alone is
					// not evidence that the contender reached the locked row.
					recurringWaitForLock(t, dbs[2], driver, sessionID)
					require.NoError(t, tx.Commit())
					select {
					case err := <-result:
						if disable {
							require.ErrorContains(t, err, "disabled")
						} else {
							require.ErrorContains(t, err, "maximum concurrency")
						}
					case <-time.After(10 * time.Second):
						t.Fatal("claim did not finish after lock release")
					}
					state, err := jobs[3].GetRecurringRunState(id)
					require.NoError(t, err)
					require.Zero(t, state.LastRunIndex)
					require.False(t, state.Pending)
				})
			}
			t.Run("completion-rollback-and-reporter-recovery", func(t *testing.T) {
				const id = "rollback"
				createJob(t, id)
				claim, err := jobs[0].ClaimRecurringRun(id, "tick", 0, 100, 110, "version-a")
				require.NoError(t, err)
				if driver == "mysql" {
					_, err = dbs[0].Exec("CREATE TRIGGER fail_completion BEFORE UPDATE ON recurring_run_states FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'simulated completion failure'")
				} else {
					_, err = dbs[0].Exec(`CREATE FUNCTION fail_completion() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated completion failure'; END $$`)
					require.NoError(t, err)
					_, err = dbs[0].Exec(`CREATE TRIGGER fail_completion BEFORE UPDATE ON recurring_run_states FOR EACH ROW EXECUTE FUNCTION fail_completion()`)
				}
				require.NoError(t, err)
				run := runFor(id, "tick")
				_, err = runs[1].CreateRun(run)
				require.ErrorContains(t, err, "simulated completion failure")
				stored, err := jobs[2].GetRecurringRunState(id)
				require.NoError(t, err)
				require.Equal(t, claim, stored)
				var count int
				require.NoError(t, dbs[2].QueryRow("SELECT COUNT(*) FROM "+d.QuoteIdentifier("run_details")+" WHERE "+d.QuoteIdentifier("UUID")+" = "+placeholder, run.UUID).Scan(&count))
				require.Zero(t, count)
				drop := "DROP TRIGGER fail_completion"
				if driver == "pgx" {
					drop += " ON recurring_run_states"
				}
				_, err = dbs[0].Exec(drop)
				require.NoError(t, err)
				// A persistence-agent report recovers the reserved identity and timestamps.
				recovered := runFor(id, "tick")
				recovered.K8SName = "run-" + util.NewDeterministicUUID(recovered.UUID)
				recovered.DisplayName = recovered.K8SName
				recovered.CreatedAtInSec = 999
				_, err = runs[3].CreateRun(recovered)
				require.NoError(t, err)
				persisted, err := runs[4].GetRun(recovered.UUID, true)
				require.NoError(t, err)
				require.Equal(t, "tick", persisted.DisplayName)
				require.Equal(t, "version-a", persisted.PipelineVersionId)
				require.Equal(t, int64(100), persisted.ScheduledAtInSec)
				require.Equal(t, int64(110), persisted.CreatedAtInSec)
				stored, err = jobs[5].GetRecurringRunState(id)
				require.NoError(t, err)
				require.False(t, stored.Pending)
			})
			// A tick's run ID is derived from public values, so a row of another
			// owner can already hold it. Every session must report a conflict
			// and leave the claim pending, never return that row as a replay.
			for _, owner := range []string{"one-off", "another-recurring-run"} {
				t.Run("replay-requires-same-owner/"+owner, func(t *testing.T) {
					id := "owner-" + owner
					createJob(t, id)
					foreign := runFor(id, "foreign")
					foreign.RecurringRunId = ""
					if owner == "another-recurring-run" {
						createJob(t, id+"-other")
						foreign.RecurringRunId = id + "-other"
						_, err := jobs[0].ClaimRecurringRun(foreign.RecurringRunId, "foreign", 0, 100, 110, "")
						require.NoError(t, err)
					}
					_, err := runs[0].CreateRun(foreign)
					require.NoError(t, err)
					claim, err := jobs[0].ClaimRecurringRun(id, "tick", 0, 100, 110, "")
					require.NoError(t, err)
					errs := recurringConcurrent(len(dbs), func(i int) error {
						_, err := runs[i].CreateRun(runFor(id, "tick"))
						return err
					})
					for _, err := range errs {
						require.True(t, util.IsUserErrorCodeMatch(err, codes.AlreadyExists), "another owner's run must not be returned as this tick: %v", err)
					}
					stored, err := jobs[1].GetRecurringRunState(id)
					require.NoError(t, err)
					require.Equal(t, claim, stored)
					persisted, err := runs[2].GetRun(foreign.UUID, true)
					require.NoError(t, err)
					require.Equal(t, foreign.RecurringRunId, persisted.RecurringRunId)
				})
			}
		})
	}
}

func recurringConcurrent(n int, fn func(int) error) []error {
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; errs[i] = fn(i) }()
	}
	close(start)
	wg.Wait()
	return errs
}

// The runtime's tables can have a newer collation than run_details, and MySQL
// refuses to compare such columns ("Illegal mix of collations").
//
// mixedCollationRuns returns such a database with four expired archived runs:
// "argo-run", "settled", and "has-attempt" and "has-workspace", which still
// hold something.
func mixedCollationRuns(t *testing.T) (*sql.DB, dialect.DBDialect, *RunStore) {
	t.Helper()
	dbs, d := recurringIntegrationDatabases(t, "mysql")
	db := dbs[0]
	// run_details cannot be converted because of its foreign keys.
	for _, table := range []string{"runtime_runs", "runtime_tasks"} {
		_, err := db.Exec("ALTER TABLE " + table + " CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci")
		require.NoError(t, err)
	}
	var collation string
	require.NoError(t, db.QueryRow("SELECT COLLATION_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'run_details' AND COLUMN_NAME = 'UUID'").Scan(&collation))
	require.NotEqual(t, "utf8mb4_general_ci", collation, "the tables have one collation, and the test shows nothing")
	clock := util.NewFakeTimeForEpoch()
	experiments, err := NewExperimentStore(db, clock, util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), d)
	require.NoError(t, err)
	_, err = experiments.CreateExperiment(&model.Experiment{Name: "exp1", Namespace: "ns1"})
	require.NoError(t, err)
	runs := NewRunStore(db, clock, d)
	archived := func(uuid string) *model.Run {
		return &model.Run{
			UUID: uuid, ExperimentId: defaultFakeExpId, K8SName: uuid, DisplayName: uuid, Namespace: "ns1",
			StorageState: model.StorageStateArchived,
			RunDetails:   model.RunDetails{CreatedAtInSec: 1, FinishedAtInSec: 100, State: model.RuntimeStateSucceeded, Conditions: "Succeeded"},
		}
	}
	_, err = runs.CreateRun(archived("argo-run"))
	require.NoError(t, err)
	for _, uuid := range []string{"settled", "has-attempt", "has-workspace"} {
		_, err = runs.CreateRuntimeRun(archived(uuid), "")
		require.NoError(t, err)
	}
	_, err = db.Exec("INSERT INTO runtime_tasks (TaskUUID, RunUUID, State, RetryCount) VALUES (?, ?, ?, ?)", "task-1", "has-attempt", "Running", 0)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE runtime_runs SET WorkspaceReference = ? WHERE RunUUID = ?", `{"hostPath":"/w"}`, "has-workspace")
	require.NoError(t, err)
	return db, d, runs
}

// Garbage collection must work on long-lived clusters, which have mixed
// collations.
func TestDeleteExpiredArchivedRuns_OnTablesWithDifferentCollations(t *testing.T) {
	db, _, runs := mixedCollationRuns(t)

	// One at a time, so that a kept run would have to be passed over.
	for range 2 {
		deleted, err := runs.DeleteExpiredArchivedRuns(200, 1)
		require.NoError(t, err)
		require.Equal(t, int64(1), deleted)
	}
	deleted, err := runs.DeleteExpiredArchivedRuns(200, 100)
	require.NoError(t, err)
	require.Zero(t, deleted, "what the runtime still holds is kept")
	var kept int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM run_details WHERE UUID IN ('has-attempt', 'has-workspace')").Scan(&kept))
	require.Equal(t, 2, kept)
}

// The worker lists its runs on startup and on every poll.
func TestRuntimeStore_ListRunIDsInState_OnTablesWithDifferentCollations(t *testing.T) {
	db, _, _ := mixedCollationRuns(t)
	orm, err := gorm.Open(mysql.New(mysql.Config{Conn: db}), &gorm.Config{})
	require.NoError(t, err)
	store := NewRuntimeStore(orm)

	finished, err := store.ListRunIDsInState(model.RuntimeStateSucceeded)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"settled", "has-attempt", "has-workspace"}, finished, "the runs of the runtime, and not the one Argo Workflows executes")
	// What the worker asks at its start, and on each poll.
	interrupted, err := store.ListRunIDsInState(model.RuntimeStateRunning, model.RuntimeStateCancelling)
	require.NoError(t, err)
	require.Empty(t, interrupted)
	pending, err := store.ListRunIDsInState(model.RuntimeStatePending)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestUpdateRuntimeRun_ProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			var dialector = mysql.New(mysql.Config{Conn: dbs[0]})
			if driver == "pgx" {
				dialector = postgres.New(postgres.Config{Conn: dbs[0]})
			}
			orm, err := gorm.Open(dialector, &gorm.Config{})
			require.NoError(t, err)
			found, err := NewRuntimeStore(orm).HasTables()
			require.NoError(t, err)
			require.True(t, found)

			clock := util.NewFakeTimeForEpoch()
			runs, tasks := NewRunStore(dbs[0], clock, d), NewTaskStore(dbs[0], clock, util.NewUUIDGenerator(), d)
			run, err := runs.CreateRun(&model.Run{UUID: "run-1", K8SName: "run-1", DisplayName: "run-1", Namespace: "ns1", RunDetails: model.RunDetails{State: model.RuntimeStateRunning}})
			require.NoError(t, err)
			task, err := tasks.CreateTask(&model.Task{RunUUID: run.UUID, Name: "train", State: model.TaskStatus(apiv2.PipelineTask_RUNNING)})
			require.NoError(t, err)
			run.State, run.FinishedAtInSec = model.RuntimeStateFailed, 42

			written, err := runs.UpdateRuntimeRun(run, model.RuntimeStateCancelling, "the worker stopped")
			require.NoError(t, err)
			require.False(t, written)
			stored, err := tasks.GetTask(task.UUID)
			require.NoError(t, err)
			require.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), stored.State)

			written, err = runs.UpdateRuntimeRun(run, model.RuntimeStateRunning, "the worker stopped")
			require.NoError(t, err)
			require.True(t, written)
			stored, err = tasks.GetTask(task.UUID)
			require.NoError(t, err)
			require.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), stored.State)
			require.Equal(t, "the worker stopped", stored.StatusMetadata["message"])
		})
	}
}

// On servers with concurrent connections, whichever of the two comes second
// waits for the row and sees the other's result.
func TestExperimentDeletionAndRuntimeRunSubmissionWaitForEachOther(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			clock := util.NewFakeTimeForEpoch()
			sessionQuery := "SELECT CONNECTION_ID()"
			if driver == "pgx" {
				sessionQuery = "SELECT pg_backend_pid()"
			}
			session := func(db *sql.DB) int64 {
				var id int64
				require.NoError(t, db.QueryRow(sessionQuery).Scan(&id))
				return id
			}
			// One connection deletes and one submits; a third watches.
			deleting, err := NewExperimentStore(dbs[0], clock, util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), d)
			require.NoError(t, err)
			checking := NewRunStore(dbs[0], clock, d)
			submitting := NewRunStore(dbs[1], clock, d)
			pending := func(uuid, experiment string) *model.Run {
				return &model.Run{
					UUID: uuid, ExperimentId: experiment, K8SName: uuid, DisplayName: uuid, Namespace: "ns1",
					StorageState: model.StorageStateAvailable,
					RunDetails:   model.RunDetails{CreatedAtInSec: 1, State: model.RuntimeStatePending},
				}
			}
			unlessUnfinished := func(experiment string) func(*sql.Tx) error {
				return func(tx *sql.Tx) error {
					unfinished, err := checking.UnfinishedRuntimeRunsOfExperiment(tx, experiment)
					if err != nil {
						return err
					}
					if len(unfinished) > 0 {
						return fmt.Errorf("unfinished runs: %v", unfinished)
					}
					return nil
				}
			}
			experiment := func(name string) string {
				store, err := NewExperimentStore(dbs[2], clock, util.NewUUIDGenerator(), d)
				require.NoError(t, err)
				created, err := store.CreateExperiment(&model.Experiment{Name: name, Namespace: "ns1"})
				require.NoError(t, err)
				return created.UUID
			}
			count := func(query string, arguments ...any) int {
				var found int
				require.NoError(t, dbs[2].QueryRow(query, arguments...).Scan(&found))
				return found
			}

			t.Run("a submission waits for a deletion, and finds the experiment gone", func(t *testing.T) {
				id := experiment("deleted-first")
				paused, resume := make(chan struct{}), make(chan struct{})
				// Also on failure: an open transaction keeps its connection.
				release := sync.OnceFunc(func() { close(resume) })
				defer release()
				deleted := make(chan error, 1)
				go func() {
					deleted <- deleting.DeleteExperimentUnless(id, func(tx *sql.Tx) error {
						if err := unlessUnfinished(id)(tx); err != nil {
							return err
						}
						close(paused)
						<-resume
						return nil
					})
				}()
				<-paused
				submitted := make(chan error, 1)
				go func() { _, err := submitting.CreateRuntimeRun(pending("late-run", id), ""); submitted <- err }()
				// An actual wait at the row, not time that passed.
				recurringWaitForLock(t, dbs[2], driver, session(dbs[1]))
				release()
				require.NoError(t, <-deleted)
				err := <-submitted
				require.Error(t, err, "a run was accepted for an experiment that was deleted while it was submitted")
				require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), err)
				require.Zero(t, count("SELECT COUNT(*) FROM run_details WHERE "+d.QuoteIdentifier("ExperimentUUID")+" = '"+id+"'"))
				require.Zero(t, count("SELECT COUNT(*) FROM runtime_runs WHERE "+d.QuoteIdentifier("RunUUID")+" = 'late-run'"))
			})

			t.Run("a deletion waits for a submission, and sees its run", func(t *testing.T) {
				id := experiment("submitted-first")
				run := pending("early-run", id)
				paused, resume := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				defer release()
				submitted := make(chan error, 1)
				go func() {
					// What CreateRuntimeRun does, held before it commits.
					_, err := submitting.createRun(run, func(tx *sql.Tx) error {
						if err := submitting.registerRuntimeRun(tx, run, ""); err != nil {
							return err
						}
						close(paused)
						<-resume
						return nil
					})
					submitted <- err
				}()
				<-paused
				deleted := make(chan error, 1)
				go func() { deleted <- deleting.DeleteExperimentUnless(id, unlessUnfinished(id)) }()
				recurringWaitForLock(t, dbs[2], driver, session(dbs[0]))
				release()
				require.NoError(t, <-submitted)
				err := <-deleted
				require.ErrorContains(t, err, "unfinished runs: [early-run]", "the experiment of a run that was being submitted was deleted")
				require.Equal(t, 1, count("SELECT COUNT(*) FROM experiments WHERE "+d.QuoteIdentifier("UUID")+" = '"+id+"'"))
			})
		})
	}
}

func recurringIntegrationDatabases(t *testing.T, driver string) ([]*sql.DB, dialect.DBDialect) {
	t.Helper()
	env := "KFP_RECURRING_MYSQL_TEST_DSN"
	if driver == "pgx" {
		env = "KFP_RECURRING_POSTGRES_TEST_DSN"
	}
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skip("set " + env + " for production-database concurrency coverage")
	}
	d := dialect.NewDBDialect(driver)
	name := fmt.Sprintf("kfp_recurring_%d", time.Now().UnixNano())
	var admin *sql.DB
	var open func() *sql.DB
	var ormDialector func(*sql.DB) gorm.Dialector
	var create, drop string
	if driver == "mysql" {
		config, err := mysqldriver.ParseDSN(dsn)
		require.NoError(t, err)
		config.DBName = ""
		admin, err = sql.Open(driver, config.FormatDSN())
		require.NoError(t, err)
		create = "CREATE DATABASE " + d.QuoteIdentifier(name) + " CHARACTER SET utf8mb4"
		drop = "DROP DATABASE " + d.QuoteIdentifier(name)
		config.DBName = name
		open = func() *sql.DB { db, err := sql.Open(driver, config.FormatDSN()); require.NoError(t, err); return db }
		ormDialector = func(db *sql.DB) gorm.Dialector { return mysql.New(mysql.Config{Conn: db}) }
	} else {
		config, err := pgx.ParseConfig(dsn)
		require.NoError(t, err)
		admin = stdlib.OpenDB(*config)
		create = "CREATE SCHEMA " + d.QuoteIdentifier(name)
		drop = "DROP SCHEMA " + d.QuoteIdentifier(name) + " CASCADE"
		config.RuntimeParams["search_path"] = name
		open = func() *sql.DB { return stdlib.OpenDB(*config) }
		ormDialector = func(db *sql.DB) gorm.Dialector { return postgres.New(postgres.Config{Conn: db}) }
	}
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	_, err := admin.Exec(create)
	require.NoError(t, err)
	t.Cleanup(func() { _, err := admin.Exec(drop); require.NoError(t, err) })
	dbs := make([]*sql.DB, 12)
	// Independent pools each hold one live connection: concurrency cannot silently
	// collapse into SQLite's single-connection test serialization.
	for i := range dbs {
		db := open()
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		require.NoError(t, db.Ping())
		var isolation string
		if driver == "mysql" {
			_, err := db.Exec("SET SESSION innodb_lock_wait_timeout = 15")
			require.NoError(t, err)
			// MySQL 8 uses transaction_isolation and MariaDB 10.11 uses tx_isolation.
			var variable string
			require.NoError(t, db.QueryRow("SHOW VARIABLES WHERE Variable_name IN ('transaction_isolation', 'tx_isolation')").Scan(&variable, &isolation))
			require.Equal(t, "REPEATABLE-READ", isolation)
		} else {
			_, err := db.Exec("SET statement_timeout = '15s'")
			require.NoError(t, err)
			require.NoError(t, db.QueryRow("SHOW transaction_isolation").Scan(&isolation))
			require.Equal(t, "read committed", isolation)
		}
		dbs[i] = db
	}
	orm, err := gorm.Open(ormDialector(dbs[0]), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, orm.AutoMigrate(append(model.AllModels(), model.RuntimeModels()...)...))
	return dbs, d
}

func recurringWaitForLock(t *testing.T, db *sql.DB, driver string, sessionID int64) {
	t.Helper()
	query := `SELECT COUNT(*) FROM performance_schema.data_lock_waits w JOIN performance_schema.threads t ON t.THREAD_ID = w.REQUESTING_THREAD_ID WHERE t.PROCESSLIST_ID = ?`
	pollInterval := 10 * time.Millisecond
	if driver == "mariadb" {
		// MariaDB only refreshes INNODB_TRX after more than 100 ms without
		// a read. Polling faster can keep the initial empty snapshot alive.
		pollInterval = 200 * time.Millisecond
		query = `SELECT COUNT(*) FROM information_schema.innodb_trx WHERE trx_mysql_thread_id = ? AND trx_state = 'LOCK WAIT'`
	}
	if driver == "pgx" {
		query = `SELECT COUNT(*) FROM pg_stat_activity WHERE pid = $1 AND wait_event_type = 'Lock'`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		var count int
		require.NoError(t, db.QueryRowContext(ctx, query, sessionID).Scan(&count))
		if count > 0 {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("session %d never reached the database row lock", sessionID)
		}
	}
}
