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

package mlmd

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var errUnconfirmedBackupDrop = errors.New("drop MySQL migration backup")

// Report contains the completed graph counts and auditable source omissions.
type Report struct {
	Tasks               int                       `json:"tasks"`
	Artifacts           int                       `json:"artifacts"`
	Links               int                       `json:"links"`
	CacheKeysVerified   int                       `json:"cache_keys_verified"`
	CacheKeysWritten    int                       `json:"cache_keys_written"`
	CacheKeysPreserved  int                       `json:"cache_keys_preserved"`
	MigratedByKind      map[string]int            `json:"migrated_by_kind,omitempty"`
	SkippedByKind       map[string]int            `json:"skipped_by_kind,omitempty"`
	SkippedByReason     map[string]map[string]int `json:"skipped_by_reason,omitempty"`
	Skipped             []Skip                    `json:"skipped"`
	Warnings            []string                  `json:"warnings"`
	DiskCapacity        *CapacityReport           `json:"disk_capacity,omitempty"`
	DiskCapacitySkipped bool                      `json:"disk_capacity_skipped,omitempty"`
}

func loadRuns(ctx context.Context, db *gorm.DB) (map[string]string, map[string]terminalRun, error) {
	rows, err := db.WithContext(ctx).Raw("SELECT r.UUID, COALESCE(NULLIF(NULLIF(r.Namespace, ''), '-'), NULLIF(e.Namespace, '-'), ''), r.State, r.Conditions, r.FinishedAtInSec FROM run_details r LEFT JOIN experiments e ON e.UUID=r.ExperimentUUID").Rows()
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	runs := map[string]string{}
	terminalRuns := map[string]terminalRun{}
	for rows.Next() {
		var id, namespace string
		var state, conditions sql.NullString
		var finished sql.NullInt64
		if err := rows.Scan(&id, &namespace, &state, &conditions, &finished); err != nil {
			return nil, nil, err
		}
		rawState := state.String
		if rawState == "" {
			rawState = conditions.String
		}
		effectiveState := model.RuntimeState(rawState).ToV2()
		switch effectiveState {
		case model.RuntimeStateSucceeded, model.RuntimeStateFailed, model.RuntimeStateSkipped, model.RuntimeStateCanceled:
			if !finished.Valid || finished.Int64 <= 0 {
				return nil, nil, fmt.Errorf("KFP run %s has no persisted finish time; wait for its final report before migration", id)
			}
		default:
			return nil, nil, fmt.Errorf("KFP run %s is not terminal (%q); drain runs before migration", id, rawState)
		}
		runs[id] = namespace
		terminalRuns[id] = terminalRun{state: effectiveState, finishedAt: finished.Int64}
	}
	return runs, terminalRuns, rows.Err()
}

func loadLegacyTasks(ctx context.Context, db *gorm.DB, table string) (map[int64][]LegacyTask, []Skip, error) {
	query := "SELECT UUID, MLMDExecutionID, RunUUID, Namespace, PodName, State, StateHistory, CreatedTimestamp, StartedTimestamp, FinishedTimestamp, Fingerprint, Name, ParentTaskUUID, PipelineName, MLMDInputs, MLMDOutputs, ChildrenPods, Payload FROM `" + table + "` WHERE MLMDExecutionID <> ''"
	rows, err := db.WithContext(ctx).Raw(query).Rows()
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	legacy := map[int64][]LegacyTask{}
	var skipped []Skip
	for rows.Next() {
		var row LegacyTask
		var idText string
		var state, history, name, parent, inputs, outputs, children, payload sql.NullString
		var started, finished sql.NullInt64
		if err := rows.Scan(&row.UUID, &idText, &row.RunUUID, &row.Namespace, &row.PodName,
			&state, &history, &row.CreatedAtInSec, &started, &finished,
			&row.Fingerprint, &name, &parent, &row.PipelineName, &inputs, &outputs, &children, &payload); err != nil {
			return nil, nil, err
		}
		row.StartedInSec, row.FinishedInSec = started.Int64, finished.Int64
		row.State, row.StateHistory, row.Name, row.ParentTaskUUID = state.String, history.String, name.String, parent.String
		row.MLMDInputs, row.MLMDOutputs, row.ChildrenPods, row.Payload = inputs.String, outputs.String, children.String, payload.String
		id, err := strconv.ParseInt(idText, 10, 64)
		if err != nil || id <= 0 {
			skipped = append(skipped, Skip{Kind: "legacy_cache_row", Source: row.UUID, Reason: "invalid MLMDExecutionID"})
			continue
		}
		row.ExecutionID = id
		legacy[id] = append(legacy[id], row)
	}
	return legacy, skipped, rows.Err()
}

func rejectInsertWarnings(tx *gorm.DB) error {
	var expected int
	if err := tx.Raw("SHOW COUNT(*) WARNINGS").Row().Scan(&expected); err != nil || expected == 0 {
		return err
	}
	rows, err := tx.Raw("SHOW WARNINGS").Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var level, message string
		var code int
		if err := rows.Scan(&level, &code, &message); err != nil {
			return err
		}
		if code != 1062 {
			return fmt.Errorf("MySQL INSERT IGNORE produced warning code %d (%s); source value was not preserved", code, level)
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if seen != expected {
		return fmt.Errorf("MySQL withheld INSERT IGNORE warning details (%d of %d visible)", seen, expected)
	}
	return nil
}

func parentUUIDLabel(parent sql.NullString) string {
	if !parent.Valid {
		return "NULL"
	}
	return strconv.Quote(parent.String)
}

func verifyParents(ctx context.Context, db *gorm.DB, plan Plan) error {
	expected := make(map[string]sql.NullString, len(plan.Tasks))
	ids := make([]string, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		ids = append(ids, task.UUID)
		var parent sql.NullString
		if task.ParentTaskUUID != nil {
			parent = sql.NullString{String: *task.ParentTaskUUID, Valid: true}
		}
		expected[task.UUID] = parent
	}
	for start := 0; start < len(ids); start += 100 {
		end := start + 100
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		args := make([]any, len(batch))
		for index, id := range batch {
			args[index] = id
		}
		query := "SELECT UUID,ParentTaskUUID FROM tasks WHERE UUID IN (" + strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",") + ")"
		rows, err := db.WithContext(ctx).Raw(query, args...).Rows()
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var parent sql.NullString
			if err := rows.Scan(&id, &parent); err != nil {
				rows.Close()
				return err
			}
			if parent != expected[id] {
				rows.Close()
				return fmt.Errorf("task %s for %s has a conflicting parent: expected parent %s, found %s",
					id, plan.sourceByUUID[id], parentUUIDLabel(expected[id]), parentUUIDLabel(parent))
			}
			delete(expected, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	for _, id := range ids {
		if parent, missing := expected[id]; missing {
			return fmt.Errorf("task %s for %s is missing during parent validation: expected parent %s",
				id, plan.sourceByUUID[id], parentUUIDLabel(parent))
		}
	}
	return nil
}

func transientMigrationError(err error) bool {
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, mysqlDriver.ErrInvalidConn) {
		return true
	}
	var networkError *net.OpError
	if errors.As(err, &networkError) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	}
	var mysqlError *mysqlDriver.MySQLError
	if errors.As(err, &mysqlError) {
		switch mysqlError.Number {
		case 1040, 1213, 2006, 2013:
			return true
		}
	}
	return false
}

func migrationLockName(ctx context.Context, connection *sql.Conn) (string, error) {
	var database sql.NullString
	const query = "SELECT IF(@@lower_case_table_names = 0, DATABASE(), LOWER(DATABASE()))"
	if err := connection.QueryRowContext(ctx, query).Scan(&database); err != nil {
		return "", fmt.Errorf("identify destination MySQL database for MLMD migration: %w", err)
	}
	if !database.Valid || database.String == "" {
		return "", fmt.Errorf("select a destination MySQL database before migrating")
	}
	// A digest keeps the advisory lock name within MySQL's 64-character limit.
	sum := sha256.Sum256([]byte(database.String))
	return fmt.Sprintf("kfp:mlmd-migration:%x", sum[:20]), nil
}

func releaseMigrationLock(connection *sql.Conn, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var released sql.NullInt64
	err := connection.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", name).Scan(&released)
	if err != nil || !released.Valid || released.Int64 != 1 {
		_ = connection.Raw(func(any) error { return driver.ErrBadConn })
	}
}

// MigrationOptions holds the disk budget and deployment mode for the migration.
type MigrationOptions struct {
	DiskBudget DiskBudget
	MultiUser  bool
	// SkipCapacityCheck leaves independent capacity verification to the caller.
	SkipCapacityCheck bool
	// DestinationModeUnspecified marks an omitted mode from the standalone CLI.
	DestinationModeUnspecified bool
}

// Migrate copies a stable MLMD snapshot to the native MySQL schema. The caller
// is responsible for quiescing writers and backing up the KFP database first.
func Migrate(ctx context.Context, source pb.MetadataStoreServiceClient, database *sql.DB, options MigrationOptions) (report Report, err error) {
	if _, ok := database.Driver().(*mysqlDriver.MySQLDriver); !ok {
		return Report{}, fmt.Errorf("legacy MLMD migration requires MySQL; PostgreSQL upgrades are unsupported")
	}
	if options.SkipCapacityCheck && options.DiskBudget != (DiskBudget{}) {
		return Report{}, fmt.Errorf("skipping the disk capacity check cannot be combined with a disk budget")
	}
	defer func() {
		for _, skip := range report.Skipped {
			log.Printf("WARNING: skipped MLMD record kind=%s source_id=%d source=%q reason=%q",
				skip.Kind, skip.ID, skip.Source, skip.Reason)
		}
		if err == nil && report.MigratedByKind != nil {
			log.Printf("MLMD migration complete copied_tasks=%d copied_artifacts=%d copied_links=%d skipped_records=%d",
				report.Tasks, report.Artifacts, report.Links, len(report.Skipped))
		}
	}()
	var startedAt int64
	var pendingFinalReport *Report
	for attempt := 0; attempt < 3; attempt++ {
		report, err = migrateOnce(ctx, source, database, options, &startedAt, attempt+1)
		var mysqlError *mysqlDriver.MySQLError
		if errors.As(err, &mysqlError) && mysqlError.Number == 1205 {
			return report, fmt.Errorf("MySQL lock wait expired during MLMD migration; release the blocking database transaction before retrying: %w", err)
		}
		if err == nil {
			// The already-native path only reports counts. A validated
			// attempt may have completed when MySQL lost the DROP reply.
			if pendingFinalReport == nil || report.MigratedByKind != nil {
				return report, nil
			}
			if report.Tasks != pendingFinalReport.Tasks || report.Artifacts != pendingFinalReport.Artifacts || report.Links != pendingFinalReport.Links {
				return report, fmt.Errorf("native row counts changed after an unconfirmed migration backup drop")
			}
			return *pendingFinalReport, nil
		}
		if !transientMigrationError(err) {
			return report, err
		}
		if errors.Is(err, errUnconfirmedBackupDrop) {
			validated := report
			pendingFinalReport = &validated
		}
		if attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return report, ctx.Err()
		case <-time.After(time.Duration(200<<attempt) * time.Millisecond):
		}
	}
	return report, fmt.Errorf("migration exhausted connection retries: %w", err)
}

type migrationPhase struct {
	attempt int
	name    string
	started time.Time
}

func (p *migrationPhase) next(name string) {
	p.finish(nil)
	p.name, p.started = name, time.Now()
}

func (p *migrationPhase) finish(err error) {
	if p.name == "" {
		return
	}
	outcome := "success"
	if err != nil {
		outcome = "failure"
	}
	log.Printf("MLMD migration phase=%s attempt=%d outcome=%s elapsed=%s", p.name, p.attempt, outcome, time.Since(p.started))
}

func migrateOnce(ctx context.Context, source pb.MetadataStoreServiceClient, database *sql.DB, options MigrationOptions, startedAt *int64, attempt int) (report Report, err error) {
	phase := migrationPhase{attempt: attempt}
	phase.next("preflight")
	defer func() { phase.finish(err) }()
	connection, err := database.Conn(ctx)
	if err != nil {
		return report, err
	}
	defer connection.Close()
	lockName, err := migrationLockName(ctx, connection)
	if err != nil {
		return report, err
	}
	var locked sql.NullInt64
	if err := connection.QueryRowContext(ctx, "SELECT GET_LOCK(?, 10)", lockName).Scan(&locked); err != nil {
		// The server may have acquired the lock before the reply was lost.
		_ = connection.Raw(func(any) error { return driver.ErrBadConn })
		return report, fmt.Errorf("acquire MLMD migration lock: %w", err)
	}
	if locked.Valid && locked.Int64 == 0 {
		return report, fmt.Errorf("MLMD migration already in progress")
	}
	if !locked.Valid || locked.Int64 != 1 {
		return report, fmt.Errorf("could not acquire MySQL advisory lock for MLMD migration")
	}
	defer releaseMigrationLock(connection, lockName)
	var lockWait int
	var lockAcquiredAt int64
	if err := connection.QueryRowContext(ctx, "SELECT @@SESSION.lock_wait_timeout, UNIX_TIMESTAMP()").Scan(&lockWait, &lockAcquiredAt); err != nil {
		return report, err
	}
	if *startedAt == 0 {
		*startedAt = lockAcquiredAt
	}
	if lockWait > 10 {
		if _, err := connection.ExecContext(ctx, "SET SESSION lock_wait_timeout=10"); err != nil {
			return report, err
		}
		defer func() {
			restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := connection.ExecContext(restoreCtx, fmt.Sprintf("SET SESSION lock_wait_timeout=%d", lockWait)); err != nil {
				_ = connection.Raw(func(any) error { return driver.ErrBadConn })
			}
		}()
	}
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: connection, SkipInitializeWithVersion: true}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return report, err
	}
	dialect, err := detectMigrationDialect(ctx, connection)
	if err != nil {
		return report, err
	}
	exists, err := tableExists(ctx, db, "tasks")
	if err != nil {
		return report, err
	}
	if !exists {
		return report, fmt.Errorf("KFP tasks table is missing; select the database of a released KFP installation on MySQL or MariaDB")
	}
	legacySchema, err := columnExists(ctx, db, "tasks", "MLMDExecutionID")
	if err != nil {
		return report, err
	}
	backupExists, err := tableExists(ctx, db, "tasks_pre_migration")
	if err != nil {
		return report, err
	}
	if err := dialect.qualifyTaskSchema(ctx, db, "tasks", legacySchema, !legacySchema && !backupExists); err != nil {
		return report, err
	}
	if legacySchema && backupExists {
		return report, fmt.Errorf("both legacy tasks and tasks_pre_migration exist; restore the backup before retrying")
	}
	nativeTablesPresent := true
	for _, table := range []string{"artifacts", "artifact_tasks"} {
		present, err := tableExists(ctx, db, table)
		if err != nil {
			return report, err
		}
		switch {
		case legacySchema && present:
			return report, fmt.Errorf("legacy tasks coexist with %s; refusing unqualified partial schema", table)
		case present:
			if err := dialect.qualifyArtifactTable(ctx, db, table); err != nil {
				return report, err
			}
			if table == "artifact_tasks" {
				if err := dialect.qualifyRunForeignKeyCollations(ctx, db, table); err != nil {
					return report, err
				}
			}
		case !legacySchema && !backupExists:
			return report, fmt.Errorf("native tasks has no %s table and no legacy backup", table)
		default:
			nativeTablesPresent = false
		}
	}
	if !legacySchema {
		if err := dialect.qualifyRunForeignKeyCollations(ctx, db, "tasks"); err != nil {
			return report, err
		}
	}
	if !legacySchema && !backupExists {
		temporaryExists, err := tableExists(ctx, db, "tasks_migration_tmp")
		if err != nil {
			return report, err
		}
		if temporaryExists {
			return report, fmt.Errorf("native tasks still has a staging table and no legacy backup")
		}
		phase.next("validate")
		err = countNativeRows(ctx, db, &report)
		return report, err
	}
	if options.DestinationModeUnspecified {
		return report, fmt.Errorf("specify the destination deployment mode with --multi-user=true or --multi-user=false")
	}
	legacyTable := "tasks"
	if backupExists {
		legacyTable = "tasks_pre_migration"
		if err := dialect.qualifyTaskSchema(ctx, db, legacyTable, true, false); err != nil {
			return report, err
		}
	}
	temporaryExists, err := tableExists(ctx, db, "tasks_migration_tmp")
	if err != nil {
		return report, err
	}
	if temporaryExists {
		if !legacySchema {
			return report, fmt.Errorf("native tasks and the staging table coexist; refusing unqualified partial schema")
		}
		if err := dialect.qualifyTaskSchema(ctx, db, "tasks_migration_tmp", false, false); err != nil {
			return report, err
		}
		if err := dialect.qualifyRunForeignKeyCollations(ctx, db, "tasks_migration_tmp"); err != nil {
			return report, err
		}
	}
	runCollation, err := dialect.qualifyLegacyCutover(ctx, db, legacyTable)
	if err != nil {
		return report, err
	}
	var capacityErr error
	if options.SkipCapacityCheck {
		log.Print("WARNING: disk capacity check skipped; verify available space on the destination database volume")
		report.DiskCapacitySkipped = true
	} else {
		if options.DiskBudget.AvailableBytes == 0 || options.DiskBudget.MLMDDatabaseBytes == 0 {
			return report, fmt.Errorf("supply positive values for both --available-disk-bytes and --mlmd-database-bytes, or verify capacity independently and pass --skip-capacity-check")
		}
		var capacity CapacityReport
		capacity, capacityErr = dialect.checkDiskCapacity(ctx, connection, options.DiskBudget)
		report.DiskCapacity = &capacity
	}
	cleanupOnly := errors.Is(capacityErr, errInsufficientDisk) && backupExists && nativeTablesPresent
	if capacityErr != nil && !cleanupOnly {
		return report, capacityErr
	}
	if !cleanupOnly {
		if err := dialect.qualifyInnoDBPageSize(ctx, db); err != nil {
			return report, err
		}
	}
	phase.next("read_source")
	runs, terminalRuns, err := loadRuns(ctx, db)
	if err != nil {
		return report, err
	}
	legacyCandidates, skippedLegacy, err := loadLegacyTasks(ctx, db, legacyTable)
	if err != nil {
		return report, err
	}
	if source == nil {
		return report, fmt.Errorf("incomplete MLMD migration requires the installation's source metadata store")
	}
	snapshot, err := ReadSnapshot(ctx, source)
	if err != nil {
		return report, err
	}
	ownership := resolveExecutionOwnership(snapshot, runs)
	legacy, skippedCandidates, err := reconcileLegacyTasks(runs, ownership, legacyCandidates)
	if err != nil {
		return report, err
	}
	var cacheRuns map[string]*cacheRun
	loadRunPayloads := func(runIDs []string) (map[string]*cacheRun, error) {
		payloads, err := loadCacheRuns(ctx, db, runIDs)
		cacheRuns = payloads
		return payloads, err
	}
	phase.next("plan")
	plan, err := buildPlanWithArtifactLookup(snapshot, runs, ownership, legacy, terminalRuns, loadRunPayloads, options.MultiUser, newArtifactContextLookup(ctx, source))
	if err != nil {
		return report, err
	}
	plan.Skipped = append(plan.Skipped, skippedLegacy...)
	plan.Skipped = append(plan.Skipped, skippedCandidates...)
	projectParameterOrigins(plan.Tasks, cacheRuns)
	if !cleanupOnly {
		if err := dialect.checkArtifactTransactionLimits(ctx, db, plan, nativeTablesPresent); err != nil {
			return report, err
		}
	}
	var cutoff int64
	if cleanupOnly {
		cutoff, err = readCacheCutoff(ctx, db)
		if err != nil {
			return report, fmt.Errorf("%v; verify persisted cutoff before cleanup: %w", capacityErr, err)
		}
		if cutoff <= 0 {
			return report, fmt.Errorf("%v; cleanup requires a valid persisted cutoff", capacityErr)
		}
	} else {
		cutoff, err = cacheCutoff(ctx, db, *startedAt)
		if err != nil {
			return report, err
		}
	}
	report.CacheKeysVerified = backfillNativeCacheKeys(&plan, snapshot, legacy, cacheRuns, cutoff)
	sort.Slice(plan.Skipped, func(i, j int) bool {
		left, right := plan.Skipped[i], plan.Skipped[j]
		switch {
		case left.Kind != right.Kind:
			return left.Kind < right.Kind
		case left.ID != right.ID:
			return left.ID < right.ID
		case left.Source != right.Source:
			return left.Source < right.Source
		default:
			return left.Reason < right.Reason
		}
	})
	sort.Strings(plan.Warnings)
	report.Skipped = plan.Skipped
	report.Warnings = plan.Warnings
	report.SkippedByKind = map[string]int{}
	report.SkippedByReason = map[string]map[string]int{}
	for _, skip := range plan.Skipped {
		report.SkippedByKind[skip.Kind]++
		if report.SkippedByReason[skip.Kind] == nil {
			report.SkippedByReason[skip.Kind] = map[string]int{}
		}
		report.SkippedByReason[skip.Kind][skip.Reason]++
	}
	if !cleanupOnly {
		phase.next("copy_tasks")
		statements := dialect.schemaStatements(runCollation)
		if len(statements) != 3 {
			return report, fmt.Errorf("migration schema has %d statements, want three", len(statements))
		}
		if legacySchema {
			if !temporaryExists {
				taskSQL := strings.ReplaceAll(statements[0], "`tasks`", "`tasks_migration_tmp`")
				if err := db.WithContext(ctx).Exec(taskSQL).Error; err != nil {
					return report, err
				}
			}
			if err := dialect.syncTasks(ctx, db, "tasks_migration_tmp", plan, false); err != nil {
				return report, err
			}
			var staged int
			if err := db.WithContext(ctx).Raw("SELECT COUNT(*) FROM tasks_migration_tmp").Row().Scan(&staged); err != nil {
				return report, err
			}
			if staged != len(plan.Tasks) {
				return report, fmt.Errorf("staged task count %d does not match %d verified source tasks", staged, len(plan.Tasks))
			}
			if err := dialect.rejectInboundLegacyForeignKeys(ctx, db, "tasks"); err != nil {
				return report, err
			}
			if err := db.WithContext(ctx).Exec("RENAME TABLE tasks TO tasks_pre_migration, tasks_migration_tmp TO tasks").Error; err != nil {
				return report, err
			}
		} else if err := dialect.syncTasks(ctx, db, "tasks", plan, false); err != nil {
			return report, err
		}
		phase.next("copy_lineage")
		for _, statement := range statements[1:] {
			name := "artifacts"
			if strings.Contains(statement, "CREATE TABLE `artifact_tasks`") {
				name = "artifact_tasks"
			}
			present, err := tableExists(ctx, db, name)
			if err != nil {
				return report, err
			}
			if !present {
				if err := db.WithContext(ctx).Exec(statement).Error; err != nil {
					return report, err
				}
			}
		}
		if err := dialect.syncArtifacts(ctx, db, plan, false); err != nil {
			return report, err
		}
		if err := dialect.syncLinks(ctx, db, plan, false); err != nil {
			return report, err
		}
		phase.next("fix_task_parents")
		for _, task := range plan.Tasks {
			if task.ParentTaskUUID != nil {
				if err := db.WithContext(ctx).Exec("UPDATE tasks SET ParentTaskUUID=? WHERE UUID=? AND ParentTaskUUID IS NULL", *task.ParentTaskUUID, task.UUID).Error; err != nil {
					return report, err
				}
			}
		}
		phase.next("backfill_cache")
		report.CacheKeysWritten, err = writeNativeCacheKeys(ctx, db, plan.Tasks)
		if err != nil {
			return report, err
		}
	}
	report.CacheKeysPreserved = report.CacheKeysVerified - report.CacheKeysWritten
	phase.next("validate")
	if err := dialect.verifyMigratedFields(ctx, db, plan); err != nil {
		if cleanupOnly {
			return report, fmt.Errorf("%v; cleanup requires a complete target: %w", capacityErr, err)
		}
		return report, err
	}
	if err := verifyParents(ctx, db, plan); err != nil {
		return report, err
	}
	temporaryExists, err = tableExists(ctx, db, "tasks_migration_tmp")
	if err != nil {
		return report, err
	}
	if temporaryExists {
		return report, fmt.Errorf("tasks_migration_tmp remains after task cutover; inspect the partial migration before cleanup")
	}
	if err := countNativeRows(ctx, db, &report); err != nil {
		return report, err
	}
	if report.Tasks != len(plan.Tasks) || report.Artifacts != len(plan.Artifacts) || report.Links != len(plan.Links) {
		return report, fmt.Errorf("migrated table counts do not match the verified source graph")
	}
	phase.next("finalize")
	if err := dialect.rejectInboundLegacyForeignKeys(ctx, db, "tasks_pre_migration"); err != nil {
		return report, err
	}
	if cleanupOnly {
		report.DiskCapacity.CleanupOnly = true
	}
	report.MigratedByKind = map[string]int{"execution": report.Tasks, "artifact": len(plan.artifactSizes), "event": report.Links}
	if err := db.WithContext(ctx).Exec("DROP TABLE tasks_pre_migration").Error; err != nil {
		return report, fmt.Errorf("%w: %w", errUnconfirmedBackupDrop, err)
	}
	return report, nil
}

func (dialect migrationDialect) verifyMigratedFields(ctx context.Context, db *gorm.DB, plan Plan) error {
	if err := dialect.syncTasks(ctx, db, "tasks", plan, true); err != nil {
		return err
	}
	if err := dialect.syncArtifacts(ctx, db, plan, true); err != nil {
		return err
	}
	if err := dialect.syncLinks(ctx, db, plan, true); err != nil {
		return err
	}
	for tasks := range slices.Chunk(plan.Tasks, 100) {
		if err := verifyNativeCacheKeys(db.WithContext(ctx), tasks); err != nil {
			return err
		}
	}
	return nil
}

func countNativeRows(ctx context.Context, db *gorm.DB, report *Report) error {
	for _, count := range []struct {
		table string
		value *int
	}{{"tasks", &report.Tasks}, {"artifacts", &report.Artifacts}, {"artifact_tasks", &report.Links}} {
		if err := db.WithContext(ctx).Raw("SELECT COUNT(*) FROM `" + count.table + "`").Row().Scan(count.value); err != nil {
			return err
		}
	}
	return nil
}
