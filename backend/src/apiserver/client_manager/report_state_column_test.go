// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package clientmanager

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type reportStateDDLTracer struct {
	logger.Interface
	mu  sync.Mutex
	ddl []string
}

func (l *reportStateDDLTracer) Trace(ctx context.Context, started time.Time, sqlFn func() (string, int64), err error) {
	query, _ := sqlFn()
	fields := strings.Fields(query)
	if len(fields) > 0 {
		verb := strings.ToUpper(fields[0])
		if verb == "CREATE" || verb == "ALTER" || verb == "DROP" {
			l.mu.Lock()
			l.ddl = append(l.ddl, query)
			l.mu.Unlock()
		}
	}
	l.Interface.Trace(ctx, started, sqlFn, err)
}

func (l *reportStateDDLTracer) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ddl...)
}

func TestReportStateColumnUpgradeSQLite(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))

	sqlDB, err := db.DB()
	require.NoError(t, err)
	d := dialect.NewDBDialect("sqlite")
	store := storage.NewJobStore(sqlDB, util.NewFakeTimeForEpoch(), nil, d)

	seedTwoColumnJobsAndStates(t, sqlDB, db, d, store, "sqlite", 0)

	// Confirm the documented pre-upgrade failure before startup migration:
	// joined GET/LIST fail on the 2-column schema until startup migration runs,
	// so readiness gating (NewClientManager before HTTP/gRPC startup) prevents
	// new queries from reaching an unmigrated table.
	_, err = store.GetJob("gen-1")
	require.Error(t, err)
	require.Contains(t, err.Error(), observedGenerationColumn)

	trace := &reportStateDDLTracer{Interface: logger.Default.LogMode(logger.Silent)}
	require.NoError(t, autoMigrate(db.Session(&gorm.Session{Logger: trace})))

	firstDDL := trace.snapshot()
	var added []string
	for _, stmt := range firstDDL {
		if strings.Contains(stmt, reportStateTableName) {
			added = append(added, stmt)
		}
	}
	require.Len(t, added, 2)
	for _, stmt := range added {
		require.True(t, strings.HasPrefix(strings.ToUpper(stmt), "ALTER TABLE"), stmt)
	}

	verifyUpgradedReportStateBehavior(t, sqlDB, store, d, "sqlite", 0)

	// Second startup performs no additional DDL on recurring_run_report_states.
	secondTrace := &reportStateDDLTracer{Interface: logger.Default.LogMode(logger.Silent)}
	require.NoError(t, autoMigrate(db.Session(&gorm.Session{Logger: secondTrace})))
	for _, stmt := range secondTrace.snapshot() {
		require.NotContains(t, stmt, reportStateTableName, "second startup must not emit DDL for %s", reportStateTableName)
	}
}

func TestReportStateColumnIncompatibleSchemaFailsClosedSQLite(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))

	require.NoError(t, db.Exec(`DROP TABLE recurring_run_report_states`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE recurring_run_report_states ("JobUUID" varchar(191) PRIMARY KEY, "Generation" integer NOT NULL, "ObservedGeneration" text NOT NULL DEFAULT 'bad')`).Error)

	err := autoMigrate(db)
	require.ErrorIs(t, err, errIncompatibleReportStateSchema)
}

func TestReportStateColumnMigratorSkipsImplicitAlter(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))

	trace := &reportStateDDLTracer{Interface: logger.Default.LogMode(logger.Silent)}
	wrapped := db.Session(&gorm.Session{Logger: trace})
	wrapped.Dialector = reportStateColumnDialector{wrapped.Dialector}
	mig := wrapped.Migrator()

	require.NoError(t, mig.AddColumn(&model.RecurringRunReportState{}, observedGenerationColumn))
	require.NoError(t, mig.AddColumn(&model.RecurringRunReportState{}, observedEnabledColumn))
	for _, stmt := range trace.snapshot() {
		require.NotContains(t, stmt, "ALTER TABLE")
	}
}

func TestReportStateColumnUpgradeProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			t.Run("upgrade_with_concurrent_io_rollout_and_second_startup", func(t *testing.T) {
				pools, orm, d := openReportStateUpgradeDatabases(t, driver)
				require.NoError(t, migrateDatabaseOnStartup(context.Background(), orm, driver, d, false, true))

				store := storage.NewJobStore(pools[1], util.NewFakeTimeForEpoch(), nil, d)
				const fillerRows = 500
				seedTwoColumnJobsAndStates(t, pools[0], orm, d, store, driver, fillerRows)

				beforeID := reportStateTableIdentity(t, pools[0], driver)

				// Pre-migration probe fails with missing ObservedGeneration column,
				// confirming startup must fail closed before opening /apis/v2/healthz.
				_, err := store.GetJob("gen-1")
				require.Error(t, err)

				// Exercise concurrent legacy 2-column reads and writes on independent
				// pools while the online migration executes.
				stopIO := make(chan struct{})
				var ioWg sync.WaitGroup
				var readErr, writeErr error
				var readOps, writeOps int
				var maxReadLatency, maxWriteLatency time.Duration
				q, qb := d.QuoteIdentifier, d.QueryBuilder()

				ioWg.Add(2)
				go func() {
					defer ioWg.Done()
					readQuery, readArgs, buildErr := qb.Select(q("Generation")).From(q(reportStateTableName)).Where(sq.Eq{q("JobUUID"): "gen-5"}).ToSql()
					if buildErr != nil {
						readErr = buildErr
						return
					}
					for {
						select {
						case <-stopIO:
							return
						default:
						}
						started := time.Now()
						var gen int64
						if qErr := pools[2].QueryRow(readQuery, readArgs...).Scan(&gen); qErr != nil {
							readErr = qErr
							return
						}
						if gen != 5 {
							readErr = fmt.Errorf("expected gen-5=5 during concurrent read, got %d", gen)
							return
						}
						if elapsed := time.Since(started); elapsed > maxReadLatency {
							maxReadLatency = elapsed
						}
						readOps++
						time.Sleep(time.Millisecond)
					}
				}()
				go func() {
					defer ioWg.Done()
					var nextGen int64 = 10
					for {
						select {
						case <-stopIO:
							return
						default:
						}
						started := time.Now()
						upsertSQL, upsertArgs, buildErr := d.Upsert(reportStateTableName, []string{"JobUUID"}, true, []string{"Generation"}).
							Columns(q("JobUUID"), q("Generation")).Values("concurrent-write", nextGen).ToSql()
						if buildErr != nil {
							writeErr = buildErr
							return
						}
						if _, wErr := pools[3].Exec(upsertSQL, upsertArgs...); wErr != nil {
							writeErr = wErr
							return
						}
						if elapsed := time.Since(started); elapsed > maxWriteLatency {
							maxWriteLatency = elapsed
						}
						nextGen++
						writeOps++
						time.Sleep(time.Millisecond)
					}
				}()

				// Let concurrent legacy I/O establish baseline traffic before upgrading.
				time.Sleep(25 * time.Millisecond)

				trace := &reportStateDDLTracer{Interface: logger.Default.LogMode(logger.Silent)}
				upgradeORM := openReportStateORM(t, driver, pools[0], trace)
				upgradeStart := time.Now()
				upgradeErr := migrateDatabaseOnStartup(context.Background(), upgradeORM, driver, d, false, true)
				upgradeElapsed := time.Since(upgradeStart)

				time.Sleep(25 * time.Millisecond)
				close(stopIO)
				ioWg.Wait()

				require.NoError(t, upgradeErr)
				require.NoError(t, readErr, "concurrent legacy 2-column reads failed during upgrade")
				require.NoError(t, writeErr, "concurrent legacy 2-column writes failed during upgrade")
				require.Greater(t, readOps, 0)
				require.Greater(t, writeOps, 0)
				t.Logf("%s online upgrade completed in %v (concurrent reads=%d max=%v, writes=%d max=%v)",
					driver, upgradeElapsed, readOps, maxReadLatency, writeOps, maxWriteLatency)

				var reportStateDDL []string
				for _, stmt := range trace.snapshot() {
					if strings.Contains(stmt, reportStateTableName) {
						reportStateDDL = append(reportStateDDL, stmt)
					}
				}
				require.Len(t, reportStateDDL, 1, "expected a single atomic online ALTER TABLE, got %v", reportStateDDL)
				if driver == "mysql" {
					require.Contains(t, reportStateDDL[0], "ALGORITHM=INSTANT")
				}
				t.Logf("%s online DDL: %s", driver, reportStateDDL[0])

				afterID := reportStateTableIdentity(t, pools[0], driver)
				require.Equal(t, beforeID, afterID, "online column addition must not rebuild %s", reportStateTableName)

				verifyUpgradedReportStateBehavior(t, pools[0], store, d, driver, fillerRows)

				// Legacy 2-column writes (rollback / mixed-version window) remain compatible.
				rollbackSQL, rollbackArgs, err := d.Upsert(reportStateTableName, []string{"JobUUID"}, true, []string{"Generation"}).
					Columns(q("JobUUID"), q("Generation")).Values("rollback-check", 9).ToSql()
				require.NoError(t, err)
				_, err = pools[2].Exec(rollbackSQL, rollbackArgs...)
				require.NoError(t, err)
				rolled, err := store.GetJob("rollback-check")
				require.NoError(t, err)
				require.Equal(t, int64(9), rolled.DesiredGeneration)
				require.Zero(t, rolled.ObservedGeneration)
				require.Nil(t, rolled.ObservedEnabled)

				// Second startup must execute zero ALTERs on recurring_run_report_states
				// and preserve existing generations and observations.
				secondTrace := &reportStateDDLTracer{Interface: logger.Default.LogMode(logger.Silent)}
				secondORM := openReportStateORM(t, driver, pools[0], secondTrace)
				require.NoError(t, migrateDatabaseOnStartup(context.Background(), secondORM, driver, d, false, true))
				for _, stmt := range secondTrace.snapshot() {
					require.NotContains(t, stmt, reportStateTableName, "second startup must emit no DDL for %s", reportStateTableName)
				}
				gen5, err := store.GetJob("gen-5")
				require.NoError(t, err)
				require.Equal(t, int64(5), gen5.DesiredGeneration)
			})

			t.Run("lock_contention_bounds_and_recovery", func(t *testing.T) {
				pools, orm, d := openReportStateUpgradeDatabases(t, driver)
				require.NoError(t, migrateDatabaseOnStartup(context.Background(), orm, driver, d, false, true))

				store := storage.NewJobStore(pools[1], util.NewFakeTimeForEpoch(), nil, d)
				seedTwoColumnJobsAndStates(t, pools[0], orm, d, store, driver, 10)
				beforeID := reportStateTableIdentity(t, pools[0], driver)

				blocker, err := pools[2].Begin()
				require.NoError(t, err)
				defer blocker.Rollback()
				q := d.QuoteIdentifier
				var held int64
				require.NoError(t, blocker.QueryRow("SELECT "+q("Generation")+" FROM "+q(reportStateTableName)+" WHERE "+q("JobUUID")+"='gen-1'").Scan(&held))
				require.Equal(t, int64(1), held)

				started := time.Now()
				err = migrateDatabaseOnStartup(context.Background(), orm, driver, d, false, true)
				elapsed := time.Since(started)
				require.Error(t, err, "contended upgrade must fail closed rather than queue indefinitely or expose unmigrated queries")
				require.Less(t, elapsed, 4*time.Second, "metadata lock wait must remain bounded")
				t.Logf("%s contended migration aborted in %v: %v", driver, elapsed, err)
				require.False(t, orm.Migrator().HasColumn(&model.RecurringRunReportState{}, observedGenerationColumn))
				require.False(t, orm.Migrator().HasColumn(&model.RecurringRunReportState{}, observedEnabledColumn))

				// Independent queries remain responsive while the blocker holds its lock.
				ioCtx, cancelIO := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancelIO()
				var jobEnabled bool
				ioStart := time.Now()
				require.NoError(t, pools[3].QueryRowContext(ioCtx, "SELECT "+q("Enabled")+" FROM "+q("jobs")+" WHERE "+q("UUID")+"='gen-5'").Scan(&jobEnabled))
				require.True(t, jobEnabled)
				if driver == "pgx" {
					// After the bounded 250ms lock_timeout aborts the DDL attempt, no
					// AccessExclusiveLock remains queued behind the blocker.
					var g int64
					require.NoError(t, pools[3].QueryRowContext(ioCtx, "SELECT "+q("Generation")+" FROM "+q(reportStateTableName)+" WHERE "+q("JobUUID")+"='gen-5'").Scan(&g))
					require.Equal(t, int64(5), g)
				}
				t.Logf("%s independent read completed in %v during contention", driver, time.Since(ioStart))

				// Recovery after clearing the blocking transaction.
				require.NoError(t, blocker.Rollback())
				require.NoError(t, migrateDatabaseOnStartup(context.Background(), orm, driver, d, false, true))
				require.Equal(t, beforeID, reportStateTableIdentity(t, pools[0], driver))
				verifyUpgradedReportStateBehavior(t, pools[0], store, d, driver, 10)
			})

			if driver == "mysql" {
				t.Run("mysql_row_format_compressed_fails_closed_without_copy_fallback", func(t *testing.T) {
					pools, orm, d := openReportStateUpgradeDatabases(t, driver)
					require.NoError(t, migrateDatabaseOnStartup(context.Background(), orm, driver, d, false, true))

					store := storage.NewJobStore(pools[1], util.NewFakeTimeForEpoch(), nil, d)
					seedTwoColumnJobsAndStates(t, pools[0], orm, d, store, driver, 5)
					_, err := pools[0].Exec("ALTER TABLE `recurring_run_report_states` ROW_FORMAT=COMPRESSED")
					require.NoError(t, err)
					beforeID := reportStateTableIdentity(t, pools[0], driver)

					err = migrateDatabaseOnStartup(context.Background(), orm, driver, d, false, true)
					require.Error(t, err)
					require.Contains(t, err.Error(), "ALGORITHM=INSTANT")
					require.Contains(t, err.Error(), "ROW_FORMAT=DYNAMIC")
					require.Equal(t, beforeID, reportStateTableIdentity(t, pools[0], driver), "failed instant upgrade must not trigger table rebuild")
					require.False(t, orm.Migrator().HasColumn(&model.RecurringRunReportState{}, observedGenerationColumn))

					// Operator recovery: convert back to DYNAMIC and restart.
					_, err = pools[0].Exec("ALTER TABLE `recurring_run_report_states` ROW_FORMAT=DYNAMIC")
					require.NoError(t, err)
					recoveredID := reportStateTableIdentity(t, pools[0], driver)
					require.NoError(t, migrateDatabaseOnStartup(context.Background(), orm, driver, d, false, true))
					require.Equal(t, recoveredID, reportStateTableIdentity(t, pools[0], driver))
					verifyUpgradedReportStateBehavior(t, pools[0], store, d, driver, 5)
				})
			}

			t.Run("incompatible_column_definition_fails_closed", func(t *testing.T) {
				pools, orm, d := openReportStateUpgradeDatabases(t, driver)
				require.NoError(t, migrateDatabaseOnStartup(context.Background(), orm, driver, d, false, true))

				store := storage.NewJobStore(pools[1], util.NewFakeTimeForEpoch(), nil, d)
				seedTwoColumnJobsAndStates(t, pools[0], orm, d, store, driver, 2)
				q := d.QuoteIdentifier
				_, err := pools[0].Exec("ALTER TABLE " + q(reportStateTableName) + " ADD COLUMN " + q(observedGenerationColumn) + " varchar(32)")
				require.NoError(t, err)

				err = migrateDatabaseOnStartup(context.Background(), orm, driver, d, false, true)
				require.ErrorIs(t, err, errIncompatibleReportStateSchema)
			})
		})
	}
}

type priorRecurringRunReportState struct {
	JobUUID    string `gorm:"column:JobUUID;primaryKey;type:varchar(191)"`
	Generation int64  `gorm:"column:Generation;not null"`
}

func (priorRecurringRunReportState) TableName() string {
	return reportStateTableName
}

func seedTwoColumnJobsAndStates(t *testing.T, sqlDB *sql.DB, orm *gorm.DB, d dialect.DBDialect, store *storage.JobStore, driver string, fillerRows int) {
	t.Helper()
	q := d.QuoteIdentifier

	require.NoError(t, orm.Migrator().DropTable(&priorRecurringRunReportState{}))
	require.NoError(t, orm.Migrator().CreateTable(&priorRecurringRunReportState{}))

	seeded := []struct {
		id         string
		enabled    bool
		generation *int64
	}{
		{id: "gen-1", enabled: true, generation: int64Ptr(1)},
		{id: "gen-5", enabled: true, generation: int64Ptr(5)},
		{id: "deleted-fence", enabled: false, generation: int64Ptr(storage.DeletedScheduledWorkflowGeneration)},
		{id: "concurrent-write", enabled: true, generation: int64Ptr(2)},
		{id: "rollback-check", enabled: false, generation: int64Ptr(4)},
		{id: "no-report-row", enabled: true, generation: nil},
	}

	insertStateSQL := fmt.Sprintf(
		"INSERT INTO %s (%s, %s) VALUES (%s, %s)",
		q(reportStateTableName), q("JobUUID"), q("Generation"), placeholder(driver, 1), placeholder(driver, 2),
	)
	for _, entry := range seeded {
		_, err := store.CreateJob(&model.Job{
			UUID:        entry.id,
			DisplayName: entry.id,
			K8SName:     entry.id,
			Namespace:   "test",
			Enabled:     entry.enabled,
			PipelineSpec: model.PipelineSpec{
				RuntimeConfig: model.RuntimeConfig{Parameters: `{"input":"retained"}`, PipelineRoot: "s3://retained"},
			},
		})
		require.NoError(t, err)
		if entry.generation != nil {
			_, err = sqlDB.Exec(insertStateSQL, entry.id, *entry.generation)
			require.NoError(t, err)
		}
	}

	for i := range fillerRows {
		id := fmt.Sprintf("filler-%04d", i)
		_, err := sqlDB.Exec(insertStateSQL, id, int64(i%7+1))
		require.NoError(t, err)
	}
}

func verifyUpgradedReportStateBehavior(t *testing.T, sqlDB *sql.DB, store *storage.JobStore, d dialect.DBDialect, driver string, fillerRows int) {
	t.Helper()

	checkJob := func(id string, wantDesired int64) {
		job, err := store.GetJob(id)
		require.NoError(t, err)
		require.Equal(t, wantDesired, job.DesiredGeneration, "job %s DesiredGeneration mismatch", id)
		require.Zero(t, job.ObservedGeneration, "job %s must start unobserved", id)
		require.Nil(t, job.ObservedEnabled, "job %s ObservedEnabled must start nil", id)
	}

	checkJob("gen-1", 1)
	checkJob("gen-5", 5)
	checkJob("deleted-fence", storage.DeletedScheduledWorkflowGeneration)
	checkJob("no-report-row", 0)

	concurrentJob, err := store.GetJob("concurrent-write")
	require.NoError(t, err)
	require.GreaterOrEqual(t, concurrentJob.DesiredGeneration, int64(2))
	require.Zero(t, concurrentJob.ObservedGeneration)
	require.Nil(t, concurrentJob.ObservedEnabled)

	opts, err := list.NewOptions(&model.Job{}, 20, "", nil)
	require.NoError(t, err)
	listed, total, _, err := store.ListJobs(&model.FilterContext{
		ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: "test"},
	}, opts)
	require.NoError(t, err)
	require.Equal(t, 6, total)
	byID := make(map[string]*model.Job, len(listed))
	for _, job := range listed {
		byID[job.UUID] = job
	}
	require.Equal(t, int64(1), byID["gen-1"].DesiredGeneration)
	require.Equal(t, int64(5), byID["gen-5"].DesiredGeneration)
	require.Equal(t, storage.DeletedScheduledWorkflowGeneration, byID["deleted-fence"].DesiredGeneration)
	require.Zero(t, byID["gen-5"].ObservedGeneration)
	require.Nil(t, byID["gen-5"].ObservedEnabled)

	if fillerRows > 0 {
		q := d.QuoteIdentifier
		var count int
		require.NoError(t, sqlDB.QueryRow("SELECT COUNT(*) FROM "+q(reportStateTableName)+" WHERE "+q("JobUUID")+" LIKE 'filler-%'").Scan(&count))
		require.Equal(t, fillerRows, count)
	}

	// Verify API mode transition and controller status reporting work post-upgrade.
	require.NoError(t, store.ChangeJobModeAtGeneration("gen-1", false, 2))
	report := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		TypeMeta:   metav1.TypeMeta{APIVersion: "kubeflow.org/v2beta1", Kind: "ScheduledWorkflow"},
		ObjectMeta: metav1.ObjectMeta{UID: "gen-1", Name: "gen-1", Namespace: "test", Generation: 2},
		Spec:       swfapi.ScheduledWorkflowSpec{Enabled: false},
		Status:     swfapi.ScheduledWorkflowStatus{ObservedGeneration: 2},
	})
	require.NoError(t, store.UpdateJobStatus(report))
	updated, err := store.GetJob("gen-1")
	require.NoError(t, err)
	require.False(t, updated.Enabled)
	require.Equal(t, int64(2), updated.DesiredGeneration)
	require.Equal(t, int64(2), updated.ObservedGeneration)
	require.NotNil(t, updated.ObservedEnabled)
	require.False(t, *updated.ObservedEnabled)
}

func openReportStateUpgradeDatabases(t *testing.T, driver string) ([]*sql.DB, *gorm.DB, dialect.DBDialect) {
	t.Helper()
	env := "KFP_RECURRING_MYSQL_TEST_DSN"
	if driver == "pgx" {
		env = "KFP_RECURRING_POSTGRES_TEST_DSN"
	}
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skip("set " + env + " for production database upgrade coverage")
	}
	d := dialect.NewDBDialect(driver)
	q := d.QuoteIdentifier
	name := fmt.Sprintf("kfp_rrs_%d", time.Now().UnixNano())
	var admin *sql.DB
	var open func() *sql.DB
	var create, drop string

	if driver == "mysql" {
		config, err := mysqlDriver.ParseDSN(dsn)
		require.NoError(t, err)
		config.DBName = ""
		admin, err = sql.Open(driver, config.FormatDSN())
		require.NoError(t, err)
		create = "CREATE DATABASE " + q(name) + " CHARACTER SET utf8mb4"
		drop = "DROP DATABASE " + q(name)
		config.DBName = name
		open = func() *sql.DB {
			db, err := sql.Open(driver, config.FormatDSN())
			require.NoError(t, err)
			return db
		}
	} else {
		config, err := pgx.ParseConfig(dsn)
		require.NoError(t, err)
		admin = stdlib.OpenDB(*config)
		create = "CREATE SCHEMA " + q(name)
		drop = "DROP SCHEMA " + q(name) + " CASCADE"
		config.RuntimeParams["search_path"] = name
		open = func() *sql.DB { return stdlib.OpenDB(*config) }
	}
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	_, err := admin.Exec(create)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.Exec(drop)
		require.NoError(t, dropErr)
	})

	pools := make([]*sql.DB, 4)
	for i := range pools {
		pool := open()
		pool.SetMaxOpenConns(2)
		pool.SetMaxIdleConns(2)
		t.Cleanup(func() { require.NoError(t, pool.Close()) })
		require.NoError(t, pool.Ping())
		pools[i] = pool
	}
	orm := openReportStateORM(t, driver, pools[0], nil)
	return pools, orm, d
}

func openReportStateORM(t *testing.T, driver string, sqlDB *sql.DB, logInterface logger.Interface) *gorm.DB {
	t.Helper()
	var dialector gorm.Dialector
	if driver == "mysql" {
		dialector = mysql.New(mysql.Config{Conn: sqlDB, DefaultStringSize: 255})
	} else {
		dialector = postgres.New(postgres.Config{Conn: sqlDB})
	}
	cfg := &gorm.Config{}
	if logInterface != nil {
		cfg.Logger = logInterface
	}
	orm, err := gorm.Open(dialector, cfg)
	require.NoError(t, err)
	return orm
}

func reportStateTableIdentity(t *testing.T, db *sql.DB, driver string) uint64 {
	t.Helper()
	if driver == "mysql" {
		var version string
		require.NoError(t, db.QueryRow("SELECT VERSION()").Scan(&version))
		view := "INNODB_TABLES"
		if strings.Contains(strings.ToLower(version), "mariadb") {
			view = "INNODB_SYS_TABLES"
		}
		var id uint64
		require.NoError(t, db.QueryRow("SELECT TABLE_ID FROM information_schema."+view+" WHERE NAME=CONCAT(DATABASE(), '/"+reportStateTableName+"')").Scan(&id))
		return id
	}
	var filenode uint64
	require.NoError(t, db.QueryRow("SELECT pg_relation_filenode('"+reportStateTableName+"'::regclass)").Scan(&filenode))
	return filenode
}

func placeholder(driver string, index int) string {
	if driver == "pgx" {
		return fmt.Sprintf("$%d", index)
	}
	return "?"
}

func int64Ptr(v int64) *int64 {
	return &v
}
