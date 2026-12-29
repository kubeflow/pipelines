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
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	sqldrv "github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"gorm.io/gorm"
	"gorm.io/gorm/migrator"
	"gorm.io/gorm/schema"
)

const (
	reportStateTableName           = "recurring_run_report_states"
	observedGenerationColumn       = "ObservedGeneration"
	observedEnabledColumn          = "ObservedEnabled"
	reportStateColumnMigrationLock = "kfp:report-state-columns:"
	postgresReportStateLockKey     = "hashtext(current_database()), hashtext($1::text || current_schema())"
)

var errIncompatibleReportStateSchema = errors.New("incompatible recurring_run_report_states schema")

// reportStateColumnDialector keeps GORM's fresh table definitions intact and
// prevents AutoMigrate from issuing implicit or table-copying DDL for the
// observed reconciliation columns on existing tables.
type reportStateColumnDialector struct {
	gorm.Dialector
}

func (d reportStateColumnDialector) Migrator(db *gorm.DB) gorm.Migrator {
	return reportStateColumnMigrator{Migrator: d.Dialector.Migrator(db), db: db}
}

type reportStateColumnMigrator struct {
	gorm.Migrator
	db *gorm.DB
}

func (m reportStateColumnMigrator) BuildIndexOptions(options []schema.IndexOption, stmt *gorm.Statement) []any {
	return m.Migrator.(migrator.BuildIndexOptionsInterface).BuildIndexOptions(options, stmt)
}

func isReportStateTable(table any) bool {
	_, ok := table.(*model.RecurringRunReportState)
	return ok
}

func isManagedReportStateColumn(table any, name string) bool {
	if !isReportStateTable(table) {
		return false
	}
	return name == observedGenerationColumn || name == observedEnabledColumn
}

func (m reportStateColumnMigrator) AddColumn(table any, name string) error {
	if isManagedReportStateColumn(table, name) {
		return nil
	}
	return m.Migrator.AddColumn(table, name)
}

func (m reportStateColumnMigrator) MigrateColumn(table any, field *schema.Field, column gorm.ColumnType) error {
	// Never let AutoMigrate alter or copy an existing recurring_run_report_states table.
	if isReportStateTable(table) {
		return nil
	}
	return m.Migrator.MigrateColumn(table, field, column)
}

func (m reportStateColumnMigrator) ColumnTypes(table any) ([]gorm.ColumnType, error) {
	columns, err := m.Migrator.ColumnTypes(table)
	if _, ok := table.(*model.RecurringRunReportState); err != nil || !ok || m.db.Name() != "postgres" {
		return columns, err
	}
	var names []string
	if err := m.db.Raw(`SELECT column_name FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name=? AND column_default LIKE 'NULL::%'`, reportStateTableName).Scan(&names).Error; err != nil {
		return nil, err
	}
	for index, column := range columns {
		if slices.Contains(names, column.Name()) {
			normalized := *column.(*migrator.ColumnType)
			normalized.DefaultValueValue = sql.NullString{}
			columns[index] = &normalized
		}
	}
	return columns, nil
}

type reportStateColumnStatus struct {
	hasObservedGeneration bool
	hasObservedEnabled    bool
}

func (s reportStateColumnStatus) complete() bool {
	return s.hasObservedGeneration && s.hasObservedEnabled
}

// reconcileReportStateColumns ensures ObservedGeneration and ObservedEnabled exist
// on recurring_run_report_states using verified online DDL with bounded lock waits.
// Startup fails closed rather than falling back to blocking DDL or letting new
// queries reach an unmigrated schema.
func reconcileReportStateColumns(db *gorm.DB) error {
	baseCtx := context.Background()
	if db.Statement != nil && db.Statement.Context != nil {
		baseCtx = db.Statement.Context
	}
	ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
	defer cancel()

	switch db.Name() {
	case "sqlite":
		return reconcileReportStateColumnsSQLite(db.WithContext(ctx))
	case "mysql", "postgres":
		return reconcileReportStateColumnsProd(db, db.Name(), ctx)
	default:
		return fmt.Errorf("recurring_run_report_states online column migration does not support database %q", db.Name())
	}
}

func reconcileReportStateColumnsSQLite(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var tableCount int64
		if err := tx.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, reportStateTableName).Scan(&tableCount).Error; err != nil {
			return err
		}
		if tableCount == 0 {
			return fmt.Errorf("%w: table %s does not exist", errIncompatibleReportStateSchema, reportStateTableName)
		}
		status, err := inspectSQLiteReportStateColumns(tx)
		if err != nil {
			return err
		}
		if status.complete() {
			return nil
		}
		q := sqldrv.NewDBDialect("sqlite").QuoteIdentifier
		if !status.hasObservedGeneration {
			if err := tx.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s integer NOT NULL DEFAULT 0", q(reportStateTableName), q(observedGenerationColumn))).Error; err != nil {
				return err
			}
		}
		if !status.hasObservedEnabled {
			if err := tx.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s numeric NULL", q(reportStateTableName), q(observedEnabledColumn))).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func inspectSQLiteReportStateColumns(db *gorm.DB) (reportStateColumnStatus, error) {
	rows, err := db.Raw(`SELECT name, LOWER(type), "notnull", dflt_value FROM pragma_table_info(?)`, reportStateTableName).Rows()
	if err != nil {
		return reportStateColumnStatus{}, err
	}
	defer rows.Close()
	var status reportStateColumnStatus
	for rows.Next() {
		var name, colType string
		var notNull int
		var dflt sql.NullString
		if err := rows.Scan(&name, &colType, &notNull, &dflt); err != nil {
			return reportStateColumnStatus{}, err
		}
		switch name {
		case observedGenerationColumn:
			if (!strings.Contains(colType, "int") && colType != "bigint") || notNull != 1 || !dflt.Valid || dflt.String != "0" {
				return reportStateColumnStatus{}, fmt.Errorf("%w: %s.%s requires NOT NULL integer/bigint DEFAULT 0, found type=%q notnull=%d default=%q",
					errIncompatibleReportStateSchema, reportStateTableName, observedGenerationColumn, colType, notNull, dflt.String)
			}
			status.hasObservedGeneration = true
		case observedEnabledColumn:
			if notNull != 0 || (colType != "" && colType != "numeric" && colType != "boolean" && !strings.Contains(colType, "int")) {
				return reportStateColumnStatus{}, fmt.Errorf("%w: %s.%s requires nullable boolean/numeric, found type=%q notnull=%d",
					errIncompatibleReportStateSchema, reportStateTableName, observedEnabledColumn, colType, notNull)
			}
			status.hasObservedEnabled = true
		}
	}
	return status, rows.Err()
}

func inspectProdReportStateColumns(db *gorm.DB, dialectName string) (reportStateColumnStatus, error) {
	schemaExpr := "DATABASE()"
	if dialectName == "postgres" {
		schemaExpr = "current_schema()"
	}
	var tableExists bool
	tableQuery := `SELECT EXISTS (SELECT 1 FROM information_schema.TABLES WHERE TABLE_SCHEMA=` + schemaExpr + ` AND TABLE_NAME=?)`
	if err := db.Raw(tableQuery, reportStateTableName).Row().Scan(&tableExists); err != nil {
		return reportStateColumnStatus{}, err
	}
	if !tableExists {
		return reportStateColumnStatus{}, fmt.Errorf("%w: table %s does not exist", errIncompatibleReportStateSchema, reportStateTableName)
	}

	colQuery := `SELECT COLUMN_NAME, LOWER(DATA_TYPE), IS_NULLABLE, COLUMN_DEFAULT
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA=` + schemaExpr + ` AND TABLE_NAME=? AND COLUMN_NAME IN (?, ?)`
	rows, err := db.Raw(colQuery, reportStateTableName, observedGenerationColumn, observedEnabledColumn).Rows()
	if err != nil {
		return reportStateColumnStatus{}, err
	}
	defer rows.Close()

	var status reportStateColumnStatus
	for rows.Next() {
		var name, dataType, isNullable string
		var colDefault sql.NullString
		if err := rows.Scan(&name, &dataType, &isNullable, &colDefault); err != nil {
			return reportStateColumnStatus{}, err
		}
		switch name {
		case observedGenerationColumn:
			normDefault := strings.Trim(strings.TrimSuffix(strings.TrimSpace(colDefault.String), "::bigint"), "'()")
			if dataType != "bigint" || isNullable != "NO" || !colDefault.Valid || normDefault != "0" {
				return reportStateColumnStatus{}, fmt.Errorf("%w: %s.%s requires bigint NOT NULL DEFAULT 0, found %s nullable=%s default=%q",
					errIncompatibleReportStateSchema, reportStateTableName, observedGenerationColumn, dataType, isNullable, colDefault.String)
			}
			status.hasObservedGeneration = true
		case observedEnabledColumn:
			validType := (dialectName == "mysql" && (dataType == "tinyint" || dataType == "boolean" || dataType == "bool")) ||
				(dialectName == "postgres" && dataType == "boolean")
			if !validType || isNullable != "YES" {
				return reportStateColumnStatus{}, fmt.Errorf("%w: %s.%s requires nullable boolean, found %s nullable=%s",
					errIncompatibleReportStateSchema, reportStateTableName, observedEnabledColumn, dataType, isNullable)
			}
			status.hasObservedEnabled = true
		}
	}
	return status, rows.Err()
}

func reconcileReportStateColumnsProd(db *gorm.DB, dialectName string, ctx context.Context) (result error) {
	// Fast lock-free catalog check for normal startups and fresh installs.
	status, err := inspectProdReportStateColumns(db.WithContext(ctx), dialectName)
	if err != nil || status.complete() {
		return err
	}

	conn, pinned := db.Statement.ConnPool.(*sql.Conn)
	if !pinned {
		pool, err := db.DB()
		if err != nil {
			return err
		}
		conn, err = pool.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
	}

	session := db.Session(&gorm.Session{NewDB: true}).WithContext(ctx)
	session.Statement.ConnPool = conn

	var cleanup func(context.Context) error
	defer func() {
		if cleanup == nil && pinned {
			return
		}
		var cleanupErr error
		if cleanup != nil {
			cleanupCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			cleanupErr = cleanup(cleanupCtx)
		}
		// Always discard unpinned connections or failed cleanups so modified session
		// timeouts or advisory locks never leak back into the pool.
		if !pinned || cleanupErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		if cleanupErr != nil {
			result = errors.Join(result, fmt.Errorf("cleanup recurring_run_report_states migration session: %w", cleanupErr))
		}
	}()

	if dialectName == "mysql" {
		cleanup = func(cctx context.Context) error {
			var released sql.NullInt64
			return conn.QueryRowContext(cctx, "SELECT RELEASE_LOCK(SHA2(CONCAT(?, DATABASE()), 256))", reportStateColumnMigrationLock).Scan(&released)
		}
		var acquired sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(SHA2(CONCAT(?, DATABASE()), 256), 0)", reportStateColumnMigrationLock).Scan(&acquired); err != nil {
			return fmt.Errorf("acquire recurring_run_report_states migration lock: %w", err)
		}
		if !acquired.Valid || acquired.Int64 != 1 {
			return fmt.Errorf("recurring_run_report_states column migration is owned by another API server replica; retry startup")
		}
		var previous int
		if err := conn.QueryRowContext(ctx, "SELECT @@SESSION.lock_wait_timeout").Scan(&previous); err != nil {
			return err
		}
		cleanup = func(cctx context.Context) error {
			_, restore := conn.ExecContext(cctx, fmt.Sprintf("SET SESSION lock_wait_timeout = %d", previous))
			var released sql.NullInt64
			release := conn.QueryRowContext(cctx, "SELECT RELEASE_LOCK(SHA2(CONCAT(?, DATABASE()), 256))", reportStateColumnMigrationLock).Scan(&released)
			return errors.Join(restore, release)
		}
		if _, err := conn.ExecContext(ctx, "SET SESSION lock_wait_timeout = 1"); err != nil {
			return err
		}

		status, err = inspectProdReportStateColumns(session, dialectName)
		if err != nil || status.complete() {
			return err
		}
		ddl := buildProdReportStateAlterSQL(dialectName, status)
		if err := session.Exec(ddl).Error; err != nil {
			return fmt.Errorf("online migration of %s with ALGORITHM=INSTANT failed (no table-copying or blocking fallback attempted; if caused by ROW_FORMAT=COMPRESSED or row-version limits, rebuild %s as ROW_FORMAT=DYNAMIC during maintenance, or resolve blocking metadata locks and restart): %w",
				reportStateTableName, reportStateTableName, err)
		}
		return nil
	}

	// PostgreSQL online metadata-only column addition with bounded lock_timeout.
	cleanup = func(cctx context.Context) error {
		var released bool
		return conn.QueryRowContext(cctx, "SELECT pg_advisory_unlock("+postgresReportStateLockKey+")", reportStateColumnMigrationLock).Scan(&released)
	}
	var acquired bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock("+postgresReportStateLockKey+")", reportStateColumnMigrationLock).Scan(&acquired); err != nil {
		return fmt.Errorf("acquire recurring_run_report_states migration lock: %w", err)
	}
	if !acquired {
		return fmt.Errorf("recurring_run_report_states column migration is owned by another API server replica; retry startup")
	}

	q := sqldrv.NewDBDialect("pgx").QuoteIdentifier
	err = session.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '250ms'").Error; err != nil {
			return err
		}
		if err := tx.Exec("LOCK TABLE " + q(reportStateTableName) + " IN ACCESS EXCLUSIVE MODE").Error; err != nil {
			return err
		}
		lockedStatus, err := inspectProdReportStateColumns(tx, dialectName)
		if err != nil || lockedStatus.complete() {
			return err
		}
		return tx.Exec(buildProdReportStateAlterSQL(dialectName, lockedStatus)).Error
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return fmt.Errorf("online migration of %s aborted after bounded 250ms lock_timeout (no unbounded DDL wait attempted; resolve long-running transactions on %s and retry startup): %w",
				reportStateTableName, reportStateTableName, err)
		}
		return fmt.Errorf("online migration of %s failed (no blocking wait attempted; inspect table definition and active transactions before retrying): %w", reportStateTableName, err)
	}
	return nil
}

func buildProdReportStateAlterSQL(dialectName string, status reportStateColumnStatus) string {
	driver := dialectName
	if driver == "postgres" {
		driver = "pgx"
	}
	q := sqldrv.NewDBDialect(driver).QuoteIdentifier
	var clauses []string
	if !status.hasObservedGeneration {
		clauses = append(clauses, "ADD COLUMN "+q(observedGenerationColumn)+" bigint NOT NULL DEFAULT 0")
	}
	if !status.hasObservedEnabled {
		clauses = append(clauses, "ADD COLUMN "+q(observedEnabledColumn)+" boolean NULL")
	}
	ddl := "ALTER TABLE " + q(reportStateTableName) + " " + strings.Join(clauses, ", ")
	if dialectName == "mysql" {
		ddl += ", ALGORITHM=INSTANT"
	}
	return ddl
}
