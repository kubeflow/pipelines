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
	"math"
	"strings"
	"time"

	"gorm.io/gorm"
)

func qualifyLegacyCutover(ctx context.Context, db *gorm.DB, legacyTable string) error {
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
		return fmt.Errorf("run_details.UUID is missing; refusing unqualified schema")
	}
	if err != nil {
		return fmt.Errorf("inspect run_details.UUID for migration foreign keys: %w", err)
	}
	// The RunUUID foreign keys in schema.sql inherit this character set and collation.
	if engine != "InnoDB" || (dataType != "char" && dataType != "varchar") ||
		charset != "utf8mb4" || collation != "utf8mb4_0900_ai_ci" || !unique {
		return fmt.Errorf("run_details.UUID has engine=%s type=%s charset=%s collation=%s unique_key=%t; native migration foreign keys require an InnoDB CHAR or VARCHAR with utf8mb4/utf8mb4_0900_ai_ci and a single-column unique key",
			engine, dataType, charset, collation, unique)
	}
	if err := db.Raw("SELECT COALESCE(ENGINE, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?", legacyTable).Row().Scan(&engine); err != nil {
		return fmt.Errorf("inspect legacy %s storage engine: %w", legacyTable, err)
	}
	if engine != "InnoDB" {
		return fmt.Errorf("legacy %s uses storage engine %q; migration requires InnoDB", legacyTable, engine)
	}
	var checks bool
	if err := db.Raw("SELECT @@SESSION.foreign_key_checks").Row().Scan(&checks); err != nil {
		return fmt.Errorf("inspect migration session foreign_key_checks: %w", err)
	}
	if !checks {
		return fmt.Errorf("migration requires foreign_key_checks=ON")
	}
	return rejectInboundLegacyForeignKeys(ctx, db, legacyTable)
}

func rejectInboundLegacyForeignKeys(ctx context.Context, db *gorm.DB, legacyTable string) error {
	// KEY_COLUMN_USAGE can omit dependencies in child schemas the account cannot see.
	const query = `SELECT ID, FOR_NAME
		FROM information_schema.INNODB_FOREIGN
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

// DiskBudget records operator measurements for the two database hosts. MySQL
// provides table sizes, but a connection cannot measure free filesystem space.
type DiskBudget struct {
	AvailableBytes    uint64 `json:"available_bytes"`
	MLMDDatabaseBytes uint64 `json:"mlmd_database_bytes"`
}

type CapacityReport struct {
	DiskBudget
	LegacyTasksBytes uint64 `json:"legacy_tasks_bytes"`
	RequiredBytes    uint64 `json:"required_bytes"`
	CleanupOnly      bool   `json:"cleanup_only,omitempty"`
}

var errInsufficientDisk = errors.New("insufficient MySQL disk capacity")

// CheckDiskCapacity checks the disk budget without changing either database.
func CheckDiskCapacity(ctx context.Context, database *sql.DB, budget DiskBudget) (CapacityReport, error) {
	connection, err := database.Conn(ctx)
	if err != nil {
		return CapacityReport{DiskBudget: budget}, fmt.Errorf("open MySQL connection for the disk capacity check: %w", err)
	}
	defer connection.Close()
	return checkDiskCapacity(ctx, connection, budget)
}

func checkDiskCapacity(ctx context.Context, connection *sql.Conn, budget DiskBudget) (report CapacityReport, err error) {
	report.DiskBudget = budget
	var statsExpiry uint64
	if err := connection.QueryRowContext(ctx, "SELECT @@SESSION.information_schema_stats_expiry").Scan(&statsExpiry); err != nil {
		return report, fmt.Errorf("read MySQL table statistics expiry: %w", err)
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
			return report, fmt.Errorf("disable cached MySQL table statistics: %w", err)
		}
	}
	// The legacy rows live in tasks until the atomic rename, then in
	// tasks_pre_migration for the remainder of an interrupted upgrade.
	query := `SELECT COALESCE(t.DATA_LENGTH, 0) + COALESCE(t.INDEX_LENGTH, 0),
		t.TABLE_NAME = 'tasks_pre_migration' OR EXISTS (
			SELECT 1 FROM information_schema.COLUMNS c
			WHERE c.TABLE_SCHEMA = t.TABLE_SCHEMA AND c.TABLE_NAME = t.TABLE_NAME
			AND c.COLUMN_NAME = 'MLMDExecutionID')
		FROM information_schema.TABLES t
		WHERE t.TABLE_SCHEMA = DATABASE() AND t.TABLE_NAME IN ('tasks', 'tasks_pre_migration')
		ORDER BY t.TABLE_NAME = 'tasks_pre_migration' DESC LIMIT 1`
	var legacy bool
	err = connection.QueryRowContext(ctx, query).Scan(&report.LegacyTasksBytes, &legacy)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return report, fmt.Errorf("cannot check migration disk capacity: KFP tasks table is missing")
	case err != nil:
		return report, fmt.Errorf("read MySQL table size for the disk capacity check: %w", err)
	case !legacy:
		report.LegacyTasksBytes = 0
		return report, nil
	case budget.AvailableBytes == 0 || budget.MLMDDatabaseBytes == 0:
		return report, fmt.Errorf("measure the free bytes on the KFP MySQL data volume and the size of the MLMD database before migrating")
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
