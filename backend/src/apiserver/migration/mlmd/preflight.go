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
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"strings"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var collationIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func (dialect migrationDialect) qualifyCutoverCachingColumns(ctx context.Context, db *gorm.DB) error {
	if dialect != mysqlMigration {
		return nil
	}
	// The candidate API adds this column after the migration engine finishes.
	// Reject a known unsupported layout before the engine replaces legacy tasks.
	const query = `SELECT t.TABLE_NAME FROM information_schema.TABLES t
		WHERE t.TABLE_SCHEMA=DATABASE() AND t.TABLE_NAME IN ('jobs', 'run_details')
			AND t.ROW_FORMAT='Compressed'
			AND NOT EXISTS (
				SELECT 1 FROM information_schema.COLUMNS c
				WHERE c.TABLE_SCHEMA=t.TABLE_SCHEMA AND c.TABLE_NAME=t.TABLE_NAME
					AND c.COLUMN_NAME='EnableCaching'
			)
		ORDER BY t.TABLE_NAME LIMIT 1`
	var table string
	err := db.WithContext(ctx).Raw(query).Row().Scan(&table)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("inspect pending EnableCaching columns for MLMD cutover: %w", err)
	default:
		return fmt.Errorf("cannot add %s.EnableCaching with MySQL ALGORITHM=INSTANT on ROW_FORMAT=COMPRESSED; keep the legacy API on the current release until the table layout is supported", table)
	}
}

func (dialect migrationDialect) qualifyLegacyCutover(ctx context.Context, db *gorm.DB, legacyTable string) (string, error) {
	const query = `SELECT c.DATA_TYPE, COALESCE(c.CHARACTER_SET_NAME, ''), COALESCE(c.COLLATION_NAME, ''),
		COALESCE(t.ENGINE, ''), EXISTS (
			SELECT 1 FROM information_schema.STATISTICS s
			WHERE s.TABLE_SCHEMA=c.TABLE_SCHEMA AND s.TABLE_NAME=c.TABLE_NAME
				AND s.NON_UNIQUE=0
			GROUP BY s.INDEX_NAME
			HAVING COUNT(*)=1 AND MAX(s.COLUMN_NAME='UUID' AND s.SUB_PART IS NULL)=1
		)
		FROM information_schema.COLUMNS c
		JOIN information_schema.TABLES t ON t.TABLE_SCHEMA=c.TABLE_SCHEMA AND t.TABLE_NAME=c.TABLE_NAME
		WHERE c.TABLE_SCHEMA=DATABASE() AND c.TABLE_NAME='run_details' AND c.COLUMN_NAME='UUID'`
	var dataType, charset, collation, engine string
	var unique bool
	db = db.WithContext(ctx)
	err := db.Raw(query).Row().Scan(&dataType, &charset, &collation, &engine, &unique)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("run_details.UUID is missing; refusing unqualified schema")
	}
	if err != nil {
		return "", fmt.Errorf("inspect run_details.UUID for migration foreign keys: %w", err)
	}
	collationQualified := collation == mysqlMigrationCollation
	collationRequirement := "utf8mb4/" + mysqlMigrationCollation
	if dialect == mariaDBMigration {
		// The catalog supplies a SQL identifier used in the new foreign-key columns.
		collationQualified = collationIdentifier.MatchString(collation)
		collationRequirement = "an utf8mb4 collation"
	}
	if engine != "InnoDB" || (dataType != "char" && dataType != "varchar") ||
		charset != "utf8mb4" || !collationQualified || !unique {
		return "", fmt.Errorf("run_details.UUID has engine=%s type=%s charset=%s collation=%s unique_key=%t; native migration foreign keys require an InnoDB CHAR or VARCHAR with %s and a single-column unique key",
			engine, dataType, charset, collation, unique, collationRequirement)
	}
	if err := db.Raw("SELECT COALESCE(ENGINE, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?", legacyTable).Row().Scan(&engine); err != nil {
		return "", fmt.Errorf("inspect legacy %s storage engine: %w", legacyTable, err)
	}
	if engine != "InnoDB" {
		return "", fmt.Errorf("legacy %s uses storage engine %q; migration requires InnoDB", legacyTable, engine)
	}
	var checks bool
	if err := db.Raw("SELECT @@SESSION.foreign_key_checks").Row().Scan(&checks); err != nil {
		return "", fmt.Errorf("inspect migration session foreign_key_checks: %w", err)
	}
	if !checks {
		return "", fmt.Errorf("migration requires foreign_key_checks=ON")
	}
	if dialect == mariaDBMigration {
		if err := db.Raw("SELECT @@SESSION.check_constraint_checks").Row().Scan(&checks); err != nil {
			return "", fmt.Errorf("inspect migration session check_constraint_checks: %w", err)
		}
		if !checks {
			return "", fmt.Errorf("migration requires check_constraint_checks=ON")
		}
	}
	return collation, dialect.rejectInboundLegacyForeignKeys(ctx, db, legacyTable)
}

func (dialect migrationDialect) rejectInboundLegacyForeignKeys(ctx context.Context, db *gorm.DB, legacyTable string) error {
	// KEY_COLUMN_USAGE can omit dependencies in child schemas the account cannot see.
	catalog := "INNODB_FOREIGN"
	if dialect == mariaDBMigration {
		catalog = "INNODB_SYS_FOREIGN"
	}
	query := `SELECT ID, FOR_NAME
		FROM information_schema.` + catalog + `
		WHERE BINARY REF_NAME=BINARY IF(@@lower_case_table_names=0,
			CONCAT(DATABASE(), '/', ?), LOWER(CONCAT(DATABASE(), '/', ?)))
			AND BINARY FOR_NAME<>BINARY REF_NAME
		ORDER BY ID LIMIT 1`
	var id, child string
	err := db.WithContext(ctx).Raw(query, legacyTable, legacyTable).Row().Scan(&id, &child)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("inspect inbound foreign keys to %s across schemas: use a migration account with PROCESS access to the InnoDB foreign-key catalog: %w", legacyTable, err)
	default:
		_, constraint, _ := strings.Cut(id, "/")
		return fmt.Errorf("legacy %s has inbound foreign key %s on %s; resolve the dependency before migration",
			legacyTable, constraint, strings.Replace(child, "/", ".", 1))
	}
}

func (dialect migrationDialect) checkTaskSwapMetadataLocks(ctx context.Context, db *gorm.DB) error {
	// MySQL can queue writes behind a waiting rename, including on the
	// foreign-key parent. Check immediately before DDL, with the bounded
	// metadata lock timeout still in place for locks acquired after the check.
	lockedTable, err := dialect.findTaskSwapMetadataLock(ctx, db)
	if err != nil {
		return err
	}
	if lockedTable != "" {
		return fmt.Errorf("conflicting MySQL metadata lock on %s; release the blocking database transaction before retrying the MLMD migration", lockedTable)
	}
	return nil
}

const taskSwapLockDiagnostic = `CONCAT(OBJECT_NAME, ' (owner_thread_id=', COALESCE(CAST(OWNER_THREAD_ID AS CHAR), 'unknown'),
			', type=', LOCK_TYPE, ', status=', LOCK_STATUS, ')')`

// Capture the owner in the same snapshot as the lock. A transient lock can
// vanish before a second query, and missing ownership must still block the swap.
func (dialect migrationDialect) findTaskSwapMetadataLock(ctx context.Context, db *gorm.DB) (string, error) {
	// InnoDB's purge and statistics threads open tables under a brief shared
	// lock that no client transaction owns, and the rename outwaits it within
	// its bounded timeout. A client HANDLER holds the same lock type and
	// duration, so tell them apart: MySQL by the data dictionary call site
	// recorded in SOURCE, MariaDB by the owning thread.
	currentThread := "PS_CURRENT_THREAD_ID()"
	innodbLock := `LOCK_TYPE='SHARED' AND LOCK_DURATION='EXPLICIT'
				AND SUBSTRING_INDEX(SOURCE, ':', 1) <=> 'dictionary_impl.cc'`
	if dialect == mariaDBMigration {
		currentThread = "(SELECT THREAD_ID FROM performance_schema.threads WHERE PROCESSLIST_ID=CONNECTION_ID())"
		innodbLock = `EXISTS (SELECT 1 FROM performance_schema.threads
				WHERE THREAD_ID=OWNER_THREAD_ID AND TYPE='BACKGROUND' AND NAME LIKE 'thread/innodb/%')`
	}
	query := `SELECT @@GLOBAL.performance_schema AND EXISTS (
		SELECT 1 FROM performance_schema.setup_instruments
		WHERE NAME='wait/lock/metadata/sql/mdl' AND ENABLED='YES'
	), (
		SELECT ` + taskSwapLockDiagnostic + `
		FROM performance_schema.metadata_locks
		WHERE OBJECT_TYPE='TABLE' AND OBJECT_SCHEMA=DATABASE()
			AND OBJECT_NAME IN ('tasks', 'tasks_migration_tmp', 'tasks_pre_migration', 'run_details')
			AND LOCK_STATUS IN ('GRANTED', 'PENDING')
			AND NOT (OWNER_THREAD_ID <=> ` + currentThread + `)
			AND NOT (` + innodbLock + `)
		ORDER BY OBJECT_NAME LIMIT 1
	)`
	var enabled bool
	var blocker sql.NullString
	if err := db.WithContext(ctx).Raw(query).Row().Scan(&enabled, &blocker); err != nil {
		return "", fmt.Errorf("check metadata locks before swapping tasks: the migration account needs SELECT on performance_schema.metadata_locks and performance_schema.setup_instruments (also performance_schema.threads on MariaDB): %w", err)
	}
	if !enabled {
		return "", errors.New("cannot check metadata locks before swapping tasks: enable Performance Schema metadata-lock instrumentation")
	}
	return logTaskSwapLock(blocker), nil
}

func logTaskSwapLock(blocker sql.NullString) string {
	if blocker.Valid {
		log.Printf("MLMD task swap observed metadata lock on %s", blocker.String)
	}
	table, _, _ := strings.Cut(blocker.String, " (")
	return table
}

// DiskBudget records operator measurements for the two database hosts.
// MeasuredLegacyTasksBytes supplies a MariaDB table size when the catalog
// cannot size the table independently of its tablespace.
type DiskBudget struct {
	AvailableBytes           uint64 `json:"available_bytes"`
	MLMDDatabaseBytes        uint64 `json:"mlmd_database_bytes"`
	MeasuredLegacyTasksBytes uint64 `json:"measured_legacy_tasks_bytes,omitempty"`
}

type CapacityReport struct {
	DiskBudget
	LegacyTasksBytes        uint64 `json:"legacy_tasks_bytes"`
	RequiredBytes           uint64 `json:"required_bytes"`
	SplitMetricReserveBytes uint64 `json:"split_metric_reserve_bytes,omitempty"`
	CleanupOnly             bool   `json:"cleanup_only,omitempty"`
}

var errInsufficientDisk = errors.New("insufficient MySQL disk capacity")

// CheckDiskCapacity checks the disk budget without changing either database.
func CheckDiskCapacity(ctx context.Context, database *sql.DB, budget DiskBudget) (CapacityReport, error) {
	connection, err := database.Conn(ctx)
	if err != nil {
		return CapacityReport{DiskBudget: budget}, fmt.Errorf("open MySQL connection for the disk capacity check: %w", err)
	}
	defer connection.Close()
	dialect, err := detectMigrationDialect(ctx, connection)
	if err != nil {
		return CapacityReport{DiskBudget: budget}, err
	}
	report, err := dialect.checkDiskCapacity(ctx, connection, budget)
	if !errors.Is(err, errInsufficientDisk) {
		return report, err
	}
	// A low copy budget can still suffice when only verified cleanup remains.
	verifyCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	release, lockErr := AcquireMigrationLock(verifyCtx, connection)
	if lockErr != nil {
		return report, errors.Join(err, lockErr)
	}
	defer release()
	catalog, catalogErr := classifyStartup(verifyCtx, connection, "mysql")
	if catalogErr != nil {
		return report, errors.Join(err, catalogErr)
	}
	if catalog.state == Native {
		return CapacityReport{DiskBudget: budget}, nil
	}
	if catalog.state != CleanupPending {
		return report, err
	}
	db, verifyErr := gorm.Open(mysql.New(mysql.Config{Conn: connection, SkipInitializeWithVersion: true}),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent), DisableAutomaticPing: true})
	if verifyErr != nil {
		return report, errors.Join(err, verifyErr)
	}
	if verifyErr := verifyRecordedCompletion(verifyCtx, db, &Report{}); verifyErr != nil {
		return report, errors.Join(err, verifyErr)
	}
	report.RequiredBytes = 0
	report.CleanupOnly = true
	return report, nil
}

func (dialect migrationDialect) legacyTaskSize(ctx context.Context, connection *sql.Conn, measured uint64) (size uint64, legacy bool, err error) {
	// Only MySQL layers an information_schema statistics cache over the engine's estimates.
	if dialect == mysqlMigration {
		var statsExpiry uint64
		if err := connection.QueryRowContext(ctx, "SELECT @@SESSION.information_schema_stats_expiry").Scan(&statsExpiry); err != nil {
			return 0, false, fmt.Errorf("read MySQL table statistics expiry: %w", err)
		}
		if statsExpiry != 0 {
			// A failed SET can leave the setting changed if its reply was lost.
			defer func() {
				restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if _, restoreErr := connection.ExecContext(restoreCtx, "SET SESSION information_schema_stats_expiry = ?", statsExpiry); restoreErr != nil {
					_ = connection.Raw(func(any) error { return driver.ErrBadConn })
					// Cleanup-only recovery must not proceed on a discarded connection.
					err = fmt.Errorf("restore MySQL table statistics expiry: %w", restoreErr)
				}
			}()
			if _, err := connection.ExecContext(ctx, "SET SESSION information_schema_stats_expiry = 0"); err != nil {
				return 0, false, fmt.Errorf("disable cached MySQL table statistics: %w", err)
			}
		}
	}
	// The legacy rows live in tasks until the atomic rename, then in
	// tasks_pre_migration for the remainder of an interrupted upgrade.
	query := `SELECT t.TABLE_NAME, COALESCE(t.DATA_LENGTH, 0) + COALESCE(t.INDEX_LENGTH, 0),
		t.TABLE_NAME = 'tasks_pre_migration' OR EXISTS (
			SELECT 1 FROM information_schema.COLUMNS c
			WHERE c.TABLE_SCHEMA = t.TABLE_SCHEMA AND c.TABLE_NAME = t.TABLE_NAME
			AND c.COLUMN_NAME = 'MLMDExecutionID')
		FROM information_schema.TABLES t
		WHERE t.TABLE_SCHEMA = DATABASE() AND t.TABLE_NAME IN ('tasks', 'tasks_pre_migration')
		ORDER BY t.TABLE_NAME = 'tasks_pre_migration' DESC LIMIT 1`
	var table string
	if err := connection.QueryRowContext(ctx, query).Scan(&table, &size, &legacy); err != nil || !legacy || dialect != mariaDBMigration {
		return size, legacy, err
	}
	// Persistent row statistics can miss newly allocated off-page values.
	// Match the table to its own tablespace. Shared space cannot size one table.
	const allocationQuery = `SELECT GREATEST(COALESCE(s.FILE_SIZE, 0), COALESCE(s.ALLOCATED_SIZE, 0))
		FROM information_schema.INNODB_SYS_TABLES t
		JOIN information_schema.INNODB_SYS_TABLESPACES s ON s.SPACE=t.SPACE AND BINARY s.NAME=BINARY t.NAME
		WHERE BINARY t.NAME=BINARY CONCAT(DATABASE(), '/', ?) AND t.SPACE<>0`
	var allocated uint64
	if err := connection.QueryRowContext(ctx, allocationQuery, table).Scan(&allocated); err != nil && !errors.Is(err, sql.ErrNoRows) {
		const specificAccessDenied = 1227
		var mysqlErr *mysqlDriver.MySQLError
		if !errors.As(err, &mysqlErr) || mysqlErr.Number != specificAccessDenied {
			return size, true, fmt.Errorf("inspect allocated size of %s: %w", table, err)
		}
		if measured == 0 {
			return size, true, fmt.Errorf("inspect allocated size of %s: measure its size and pass --legacy-tasks-bytes, or use an account with PROCESS: %w", table, err)
		}
	}
	if allocated == 0 && measured == 0 {
		return size, true, fmt.Errorf("cannot measure MariaDB %s independently of its tablespace; measure its size and pass --legacy-tasks-bytes", table)
	}
	return max(size, allocated, measured), true, nil
}

func (dialect migrationDialect) checkDiskCapacity(ctx context.Context, connection *sql.Conn, budget DiskBudget) (CapacityReport, error) {
	size, legacy, err := dialect.legacyTaskSize(ctx, connection, budget.MeasuredLegacyTasksBytes)
	report := CapacityReport{DiskBudget: budget, LegacyTasksBytes: size}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return report, fmt.Errorf("cannot check migration disk capacity: KFP tasks table is missing")
	case err != nil:
		return report, fmt.Errorf("read database table size for the disk capacity check: %w", err)
	case !legacy:
		report.LegacyTasksBytes = 0
		return report, nil
	case budget.AvailableBytes == 0 || budget.MLMDDatabaseBytes == 0:
		return report, fmt.Errorf("measure the free bytes on the KFP database data volume and the size of the MLMD database before migrating")
	case budget.MLMDDatabaseBytes > (math.MaxUint64-report.LegacyTasksBytes)/2:
		return report, fmt.Errorf("migration disk estimate exceeds the supported byte range")
	}

	// Reserve the estimated MLMD import footprint plus space for the
	// tasks copy and its indexes. Use the same conservative estimate on retry.
	report.RequiredBytes = 2*budget.MLMDDatabaseBytes + report.LegacyTasksBytes
	if budget.AvailableBytes < report.RequiredBytes {
		return report, fmt.Errorf("%w: %d bytes available, at least %d bytes required", errInsufficientDisk, budget.AvailableBytes, report.RequiredBytes)
	}
	return report, nil
}

func (dialect migrationDialect) checkSplitMetricCapacity(ctx context.Context, connection *sql.Conn, report *CapacityReport, plan Plan) error {
	// Allow for fixed row fields, record headers and secondary index entries.
	const rowAndIndexBytes = 2 << 10
	// Reserve an extra copy of the estimated bytes for write overhead.
	const writeFactor = 2
	required := report.RequiredBytes
	artifacts := plan.Artifacts
	for _, size := range plan.artifactSizes {
		rows := artifacts[:size]
		artifacts = artifacts[size:]
		if size < 2 {
			continue
		}
		// A multi-row group is a split metric artifact. All rows share the
		// primary row's metadata, but MySQL stores the JSON on each row.
		primary := rows[0]
		source := plan.sourceByUUID[primary.UUID]
		metadata, err := encodeMigrationJSON(primary.Metadata)
		if err != nil {
			return fmt.Errorf("encode metadata for %s disk estimate: %w", source, err)
		}
		// MariaDB stores JSON as UTF-8 text. MySQL uses a binary encoding.
		metadataBytes := uint64(len(metadata[0]))
		if dialect == mysqlMigration {
			if err := connection.QueryRowContext(ctx, "SELECT JSON_STORAGE_SIZE(CAST(? AS JSON))", metadata[0]).Scan(&metadataBytes); err != nil {
				return fmt.Errorf("size metadata for %s: %w", source, err)
			}
		}
		for _, row := range rows {
			rowBytes := uint64(rowAndIndexBytes + len(row.Name) + len(row.Description))
			if row.URI != nil {
				rowBytes += uint64(len(*row.URI))
			}
			if metadataBytes > math.MaxUint64-rowBytes || metadataBytes+rowBytes > (math.MaxUint64-required)/writeFactor {
				return fmt.Errorf("migration disk estimate exceeds the supported byte range while sizing %s", source)
			}
			required += writeFactor * (metadataBytes + rowBytes)
		}
	}
	report.SplitMetricReserveBytes = required - report.RequiredBytes
	report.RequiredBytes = required
	if report.AvailableBytes < required {
		return fmt.Errorf("%w: %d bytes available, at least %d bytes required including %d bytes reserved for split metrics",
			errInsufficientDisk, report.AvailableBytes, required, report.SplitMetricReserveBytes)
	}
	return nil
}
