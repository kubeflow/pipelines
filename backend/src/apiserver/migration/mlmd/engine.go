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

// AcquireMigrationLock serializes cutover work for the selected MySQL database.
func AcquireMigrationLock(ctx context.Context, connection *sql.Conn) (func(), error) {
	lockName, err := migrationLockName(ctx, connection)
	if err != nil {
		return nil, err
	}
	var locked sql.NullInt64
	if err := connection.QueryRowContext(ctx, "SELECT GET_LOCK(?, 10)", lockName).Scan(&locked); err != nil {
		// The server may have acquired the lock before the reply was lost.
		_ = connection.Raw(func(any) error { return driver.ErrBadConn })
		return nil, fmt.Errorf("acquire MLMD migration lock: %w", err)
	}
	if locked.Valid && locked.Int64 == 0 {
		return nil, fmt.Errorf("MLMD migration already in progress")
	}
	if !locked.Valid || locked.Int64 != 1 {
		return nil, fmt.Errorf("could not acquire MySQL advisory lock for MLMD migration")
	}
	return func() { releaseMigrationLock(connection, lockName) }, nil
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

// BoundMetadataLockWait limits how long a migration's DDL can queue on its dedicated connection.
// The caller must defer the returned cleanup before returning the connection to its pool.
func BoundMetadataLockWait(ctx context.Context, connection *sql.Conn) (func(), error) {
	var lockWait int
	if err := connection.QueryRowContext(ctx, "SELECT @@SESSION.lock_wait_timeout").Scan(&lockWait); err != nil {
		return nil, err
	}
	if lockWait > 1 {
		if _, err := connection.ExecContext(ctx, "SET SESSION lock_wait_timeout=1"); err != nil {
			// The setting may have changed if the server's reply was lost.
			_ = connection.Raw(func(any) error { return driver.ErrBadConn })
			return nil, err
		}
		return func() {
			restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := connection.ExecContext(restoreCtx, fmt.Sprintf("SET SESSION lock_wait_timeout=%d", lockWait)); err != nil {
				_ = connection.Raw(func(any) error { return driver.ErrBadConn })
			}
		}, nil
	}
	return func() {}, nil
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
	return migrate(ctx, source, database, options, nil)
}

// MigrateFenced verifies the cluster's writer fence under the database lock before writing.
func MigrateFenced(ctx context.Context, source pb.MetadataStoreServiceClient, database *sql.DB, options MigrationOptions, gate DrainGate) (Report, error) {
	return migrate(ctx, source, database, options, &gate)
}

func migrate(ctx context.Context, source pb.MetadataStoreServiceClient, database *sql.DB, options MigrationOptions, gate *DrainGate) (report Report, err error) {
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
		report, err = migrateOnce(ctx, source, database, options, &startedAt, attempt+1, gate)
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

func migrateOnce(ctx context.Context, source pb.MetadataStoreServiceClient, database *sql.DB, options MigrationOptions, startedAt *int64, attempt int, gate *DrainGate) (report Report, err error) {
	phase := migrationPhase{attempt: attempt}
	phase.next("preflight")
	defer func() { phase.finish(err) }()
	connection, err := database.Conn(ctx)
	if err != nil {
		return report, err
	}
	defer connection.Close()
	releaseLock, err := AcquireMigrationLock(ctx, connection)
	if err != nil {
		return report, err
	}
	defer releaseLock()
	var lockAcquiredAt int64
	if err := connection.QueryRowContext(ctx, "SELECT UNIX_TIMESTAMP()").Scan(&lockAcquiredAt); err != nil {
		return report, err
	}
	if *startedAt == 0 {
		*startedAt = lockAcquiredAt
	}
	restoreLockWait, err := BoundMetadataLockWait(ctx, connection)
	if err != nil {
		return report, err
	}
	defer restoreLockWait()
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: connection, SkipInitializeWithVersion: true}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return report, err
	}
	dialect, err := detectMigrationDialect(ctx, connection)
	if err != nil {
		return report, err
	}
	catalog, err := classifyStartup(ctx, connection, "mysql")
	if err != nil {
		return report, err
	}
	schema, err := dialect.inspectMigrationSchema(ctx, db, catalog)
	if err != nil {
		return report, err
	}
	if catalog.state == Native {
		phase.next("validate")
		err = countNativeRows(ctx, db, &report)
		return report, err
	}
	checkFence := func() error {
		if gate != nil {
			gate.Database = connection
			if err := gate.Check(ctx); err != nil {
				return fmt.Errorf("migration refused: %w", err)
			}
		}
		return nil
	}
	if err := checkFence(); err != nil {
		return report, err
	}
	if catalog.state == CleanupPending {
		phase.next("verify_cleanup")
		evidenceErr := verifyRecordedCompletion(ctx, db, &report)
		switch {
		case evidenceErr == nil:
			phase.next("finalize")
			if err := checkFence(); err != nil {
				return report, err
			}
			if err := dialect.rejectInboundLegacyForeignKeys(ctx, db, schema.legacyTable); err != nil {
				return report, err
			}
			if err := db.WithContext(ctx).Exec("DROP TABLE tasks_pre_migration").Error; err != nil {
				return report, fmt.Errorf("%w: %w", errUnconfirmedBackupDrop, err)
			}
			return report, nil
		case !errors.Is(evidenceErr, errCleanupEvidence):
			return report, evidenceErr
		case source == nil:
			return report, fmt.Errorf("%w; tasks_pre_migration retained, retry with the original MLMD endpoint and disk measurements", evidenceErr)
		}
		phase.finish(evidenceErr)
		phase.name = ""
		log.Printf("MLMD migration: %v; revalidating against the original source", evidenceErr)
	}
	if options.DestinationModeUnspecified {
		return report, fmt.Errorf("specify the destination deployment mode with --multi-user=true or --multi-user=false")
	}
	legacyTable, legacySchema := schema.legacyTable, schema.legacy
	backupExists, nativeTablesPresent, temporaryExists := schema.backup, schema.nativeTables, schema.staging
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
	canVerifyCleanup := backupExists && nativeTablesPresent
	belowBaseline := errors.Is(capacityErr, errInsufficientDisk)
	cleanupOnly := belowBaseline && canVerifyCleanup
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
	if gate != nil && gate.SourceSingleUser {
		runs, err = loadRunNamespaces(ctx, connection, true)
		if err != nil {
			return report, err
		}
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
	if gate != nil {
		for _, task := range plan.Tasks {
			if task.Namespace == "" {
				return report, fmt.Errorf("cannot verify the persisted namespace of KFP run %s; resolve its Workflow ownership before migrating", task.RunUUID)
			}
		}
	}
	if !cleanupOnly && report.DiskCapacity != nil {
		capacityErr = dialect.checkSplitMetricCapacity(ctx, connection, report.DiskCapacity, plan)
		cleanupOnly = errors.Is(capacityErr, errInsufficientDisk) && canVerifyCleanup
		if capacityErr != nil && !cleanupOnly {
			return report, capacityErr
		}
	}
	if !cleanupOnly {
		if err := dialect.checkArtifactTransactionLimits(ctx, db, plan, nativeTablesPresent); err != nil {
			return report, err
		}
	}
	if err := checkFence(); err != nil {
		return report, err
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
	loadManifests := func(runIDs []string, visit func(string, string)) error {
		return loadWorkflowManifests(ctx, db, runIDs, visit)
	}
	report.CacheKeysVerified, err = backfillNativeCacheKeys(&plan, snapshot, legacy, cacheRuns, cutoff, loadManifests)
	if err != nil {
		return report, err
	}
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
		statements := dialect.schemaStatements(schema.runCollation)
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
			if err := checkFence(); err != nil {
				return report, err
			}
			if err := dialect.rejectInboundLegacyForeignKeys(ctx, db, "tasks"); err != nil {
				return report, err
			}
			if err := dialect.checkTaskSwapMetadataLocks(ctx, db); err != nil {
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
	if err := checkFence(); err != nil {
		return report, err
	}
	temporaryExists, err = tableExists(ctx, db, "tasks_migration_tmp")
	if err != nil {
		return report, err
	}
	if temporaryExists {
		return report, fmt.Errorf("tasks_migration_tmp remains after task cutover; inspect the partial migration before cleanup")
	}
	evidence, err := dialect.validateCompletion(ctx, db, plan, &report)
	if err != nil {
		if cleanupOnly {
			if belowBaseline {
				// If cleanup cannot finish, report the budget for retrying the copy.
				estimateErr := ctx.Err()
				if estimateErr == nil {
					estimateErr = dialect.checkSplitMetricCapacity(ctx, connection, report.DiskCapacity, plan)
				}
				switch {
				case errors.Is(estimateErr, errInsufficientDisk):
					capacityErr = estimateErr
				case estimateErr != nil:
					capacityErr = fmt.Errorf("%v (baseline only); split-metric reserve unavailable: %v", capacityErr, estimateErr)
				}
			}
			return report, fmt.Errorf("%v; cleanup requires a complete target: %w", capacityErr, err)
		}
		return report, err
	}
	phase.next("finalize")
	if err := checkFence(); err != nil {
		return report, err
	}
	if err := dialect.rejectInboundLegacyForeignKeys(ctx, db, "tasks_pre_migration"); err != nil {
		return report, err
	}
	if err := markMigrationComplete(ctx, db, evidence); err != nil {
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

type migrationSchema struct {
	legacyTable, runCollation             string
	legacy, backup, nativeTables, staging bool
}

func (dialect migrationDialect) inspectMigrationSchema(ctx context.Context, db *gorm.DB, catalog startupCatalog) (migrationSchema, error) {
	if catalog.state == Fresh {
		return migrationSchema{}, errors.New("KFP tasks table is missing. Verify the destination database. For a fresh installation, start the KFP API server to initialize the schema")
	}
	legacySchema := catalog.legacyTasks
	backupExists, temporaryExists := catalog.tables["tasks_pre_migration"], catalog.tables["tasks_migration_tmp"]
	if err := dialect.qualifyTaskSchema(ctx, db, "tasks", legacySchema, !legacySchema && !backupExists); err != nil {
		return migrationSchema{}, err
	}
	nativeTablesPresent := true
	for _, table := range []string{"artifacts", "artifact_tasks"} {
		present := catalog.tables[table]
		switch {
		case legacySchema && present:
			return migrationSchema{}, fmt.Errorf("legacy tasks coexist with %s; refusing unqualified partial schema", table)
		case present:
			if err := dialect.qualifyArtifactTable(ctx, db, table); err != nil {
				return migrationSchema{}, err
			}
			if table == "artifact_tasks" {
				if err := dialect.qualifyRunForeignKeyCollations(ctx, db, table); err != nil {
					return migrationSchema{}, err
				}
			}
		default:
			nativeTablesPresent = false
		}
	}
	if !legacySchema {
		if err := dialect.qualifyRunForeignKeyCollations(ctx, db, "tasks"); err != nil {
			return migrationSchema{}, err
		}
	}
	if catalog.state == Native {
		return migrationSchema{}, nil
	}
	if err := dialect.qualifyCutoverCachingColumns(ctx, db); err != nil {
		return migrationSchema{}, err
	}
	legacyTable := "tasks"
	if backupExists {
		legacyTable = "tasks_pre_migration"
		if err := dialect.qualifyTaskSchema(ctx, db, legacyTable, true, false); err != nil {
			return migrationSchema{}, err
		}
	}
	if temporaryExists {
		if err := dialect.qualifyTaskSchema(ctx, db, "tasks_migration_tmp", false, false); err != nil {
			return migrationSchema{}, err
		}
		if err := dialect.qualifyRunForeignKeyCollations(ctx, db, "tasks_migration_tmp"); err != nil {
			return migrationSchema{}, err
		}
	}
	runCollation, err := dialect.qualifyLegacyCutover(ctx, db, legacyTable)
	if err != nil {
		return migrationSchema{}, err
	}
	if legacySchema {
		// Verify visibility before downtime or staging. Only the check at the
		// rename acts on locks, which the live API can legitimately hold now.
		if _, err := dialect.findTaskSwapMetadataLock(ctx, db); err != nil {
			return migrationSchema{}, err
		}
	}
	return migrationSchema{legacyTable, runCollation, legacySchema, backupExists, nativeTablesPresent, temporaryExists}, nil
}

// ValidateSource qualifies the target SQL schema and verifies the configured MLMD endpoint.
func ValidateSource(ctx context.Context, database *sql.DB, source pb.MetadataStoreServiceClient) error {
	if source == nil {
		return fmt.Errorf("--mlmd-address is required for validation")
	}
	if err := validateMigrationCatalog(ctx, database); err != nil {
		return err
	}
	callContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := source.GetExecutionTypes(callContext, &pb.GetExecutionTypesRequest{}); err != nil {
		return fmt.Errorf("read MLMD execution types: %w", err)
	}
	return nil
}

func validateMigrationCatalog(ctx context.Context, database *sql.DB) error {
	connection, err := database.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect to KFP database: %w", err)
	}
	defer connection.Close()
	release, err := AcquireMigrationLock(ctx, connection)
	if err != nil {
		return err
	}
	defer release()
	dialect, err := detectMigrationDialect(ctx, connection)
	if err != nil {
		return err
	}
	catalog, err := classifyStartup(ctx, connection, "mysql")
	if err != nil {
		return err
	}
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: connection, SkipInitializeWithVersion: true}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return err
	}
	_, err = dialect.inspectMigrationSchema(ctx, db, catalog)
	return err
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
