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
	_ "embed"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

type migrationDialect uint8

const (
	mysqlMigration migrationDialect = iota
	mariaDBMigration
	mysqlMigrationCollation     = "utf8mb4_0900_ai_ci"
	mariaDBArtifactKeyCollation = "utf8mb4_unicode_nopad_ci"
)

func detectMigrationDialect(ctx context.Context, connection *sql.Conn) (migrationDialect, error) {
	var version string
	if err := connection.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		return mysqlMigration, fmt.Errorf("identify migration database engine: %w", err)
	}
	return migrationDialectForVersion(version)
}

func migrationDialectForVersion(version string) (migrationDialect, error) {
	if !strings.Contains(strings.ToLower(version), "mariadb") {
		return mysqlMigration, nil
	}
	var major, minor, patch int
	_, err := fmt.Sscanf(strings.TrimPrefix(version, "5.5.5-"), "%d.%d.%d", &major, &minor, &patch)
	if err != nil || major < 10 || major == 10 && (minor < 8 || minor == 8 && patch < 3) {
		return mariaDBMigration, fmt.Errorf("MariaDB %q lacks required migration capabilities: use MariaDB 10.8.3 or newer for descending indexes", version)
	}
	return mariaDBMigration, nil
}

//go:embed schema.sql
var schemaSQL string

func (dialect migrationDialect) schemaStatements(runCollation string) []string {
	schema := schemaSQL
	if dialect == mariaDBMigration {
		schema = strings.ReplaceAll(schema, mysqlMigrationCollation, "utf8mb4_unicode_ci")
		schema = strings.ReplaceAll(schema, "ENGINE=InnoDB DEFAULT", "ENGINE=InnoDB ROW_FORMAT=DYNAMIC DEFAULT")
		// These two columns reference run_details.UUID and each other.
		const runUUID = "`RunUUID` varchar(191) NOT NULL"
		schema = strings.ReplaceAll(schema, runUUID, "`RunUUID` varchar(191) COLLATE "+runCollation+" NOT NULL")
		// Preserve trailing spaces in the keys that distinguish artifact links.
		schema = strings.Replace(schema, "`ArtifactKey` varchar(191) NOT NULL", "`ArtifactKey` varchar(191) COLLATE "+mariaDBArtifactKeyCollation+" NOT NULL", 1)
	}
	parts := strings.Split(schema, ";")
	statements := make([]string, 0, len(parts))
	for _, part := range parts {
		if statement := strings.TrimSpace(part); statement != "" {
			statements = append(statements, statement)
		}
	}
	return statements
}

func (dialect migrationDialect) qualifyInnoDBPageSize(ctx context.Context, db *gorm.DB) error {
	if dialect != mariaDBMigration {
		return nil
	}
	var pageSize int
	if err := db.WithContext(ctx).Raw("SELECT @@innodb_page_size").Row().Scan(&pageSize); err != nil {
		return fmt.Errorf("read MariaDB InnoDB page size: %w", err)
	}
	// MariaDB may silently turn the long UniqueLink key into a hash index.
	if pageSize < 16<<10 {
		return fmt.Errorf("MariaDB InnoDB page size is %d bytes; restore the source to an instance with at least 16384-byte pages for BTREE indexes", pageSize)
	}
	return nil
}

func tableExists(ctx context.Context, db *gorm.DB, name string) (bool, error) {
	var count int64
	err := db.WithContext(ctx).Raw("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?", name).Scan(&count).Error
	return count != 0, err
}

func columnExists(ctx context.Context, db *gorm.DB, table, column string) (bool, error) {
	var count int64
	err := db.WithContext(ctx).Raw("SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND COLUMN_NAME=?", table, column).Scan(&count).Error
	return count != 0, err
}

func (dialect migrationDialect) qualifyTaskSchema(ctx context.Context, db *gorm.DB, table string, legacy, allowDeferredCacheColumn bool) error {
	if legacy {
		const query = `SELECT COLUMN_NAME, DATA_TYPE FROM information_schema.COLUMNS
			WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?`
		// This inventory matches the captured KFP 2.18.0 schema.
		// Unknown columns have no defined disposition when the backup is dropped.
		return qualifyCatalogEntries(ctx, db, table, "column", query, map[string]string{
			"UUID": "varchar", "RunUUID": "varchar", "Namespace": "varchar",
			"MLMDExecutionID": "varchar", "PipelineName": "varchar", "Fingerprint": "varchar",
			"PodName": "varchar", "Name": "varchar", "ParentTaskUUID": "varchar", "State": "varchar",
			"CreatedTimestamp": "bigint", "StartedTimestamp": "bigint", "FinishedTimestamp": "bigint",
			"StateHistory": "longtext", "MLMDInputs": "longtext", "MLMDOutputs": "longtext",
			"ChildrenPods": "longtext", "Payload": "longtext",
		}, true)
	}
	columns := map[string]string{
		"UUID": "varchar(191) NOT NULL", "Namespace": "varchar(63) NOT NULL", "RunUUID": "varchar(191) NOT NULL",
		"pods": "json NOT NULL", "CreatedAtInSec": "bigint NOT NULL", "StartedInSec": "bigint", "FinishedInSec": "bigint",
		"Fingerprint": "varchar(255) NOT NULL", "CachedTaskUUID": "varchar(191)", "Name": "varchar(128)",
		"DisplayName": "varchar(128)", "ParentTaskUUID": "varchar(191)", "State": "int NOT NULL",
		"StatusMetadata": "json", "StateHistory": "json", "InputParameters": "json", "OutputParameters": "json",
		"Type": "int NOT NULL", "TypeAttrs": "json NOT NULL", "ScopePath": "text", "LogicalKey": "varchar(64)",
		"LifecycleMessage": "longtext", "LifecycleCategory": "varchar(32)",
	}
	if allowDeferredCacheColumn {
		present, err := columnExists(ctx, db, table, "CachedTaskUUID")
		if err != nil {
			return err
		}
		if !present {
			delete(columns, "CachedTaskUUID")
		}
	}
	if err := dialect.qualifyColumns(ctx, db, table, columns); err != nil {
		return err
	}
	if err := dialect.qualifyIndexes(ctx, db, table, map[string]string{
		"PRIMARY": "0:UUID:A", "idx_tasks_uuid_run": "0:UUID:A,RunUUID:A",
		"idx_tasks_logical_key": "0:LogicalKey:A",
		"idx_task_cache_lookup": "1:Fingerprint:A,State:A,Namespace:A,CreatedAtInSec:D",
	}); err != nil {
		return err
	}
	return qualifyForeignKeys(ctx, db, table, map[string]string{
		"fk_run_details_tasks": "RunUUID:run_details.UUID/RESTRICT/RESTRICT",
		"fk_tasks_parent_task": "ParentTaskUUID:" + table + ".UUID/CASCADE/CASCADE",
	})
}

func (dialect migrationDialect) qualifyColumns(ctx context.Context, db *gorm.DB, table string, expected map[string]string) error {
	query := `SELECT COLUMN_NAME, CONCAT(COLUMN_TYPE, IF(IS_NULLABLE='NO', ' NOT NULL', ''))
		FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?`
	if dialect == mariaDBMigration {
		// MariaDB represents JSON as LONGTEXT with a column-level JSON_VALID check.
		query = `SELECT c.COLUMN_NAME, CONCAT(CASE
			WHEN c.COLUMN_TYPE REGEXP '^(int|bigint)[(][0-9]+[)]$' THEN c.DATA_TYPE
			WHEN c.DATA_TYPE='longtext' AND c.COLLATION_NAME='utf8mb4_bin' AND EXISTS (
				SELECT 1 FROM information_schema.CHECK_CONSTRAINTS chk
				WHERE chk.CONSTRAINT_SCHEMA=c.TABLE_SCHEMA AND chk.TABLE_NAME=c.TABLE_NAME
					AND chk.LEVEL='Column' AND chk.CONSTRAINT_NAME=c.COLUMN_NAME
					AND BINARY chk.CHECK_CLAUSE=BINARY CONCAT('json_valid(', CHAR(96), c.COLUMN_NAME, CHAR(96), ')')
			) THEN 'json'
			ELSE c.COLUMN_TYPE END, IF(c.IS_NULLABLE='NO', ' NOT NULL', ''))
			FROM information_schema.COLUMNS c WHERE c.TABLE_SCHEMA=DATABASE() AND c.TABLE_NAME=?`
	}
	return qualifyCatalogEntries(ctx, db, table, "column", query, expected, false)
}

func (dialect migrationDialect) qualifyIndexes(ctx context.Context, db *gorm.DB, table string, expected map[string]string) error {
	visible := "IS_VISIBLE='YES'"
	if dialect == mariaDBMigration {
		visible = "IGNORED='NO' AND INDEX_TYPE='BTREE'"
	}
	query := `SELECT INDEX_NAME, CONCAT(NON_UNIQUE, ':',
		GROUP_CONCAT(CONCAT(COALESCE(COLUMN_NAME, '<expression>'), ':', COALESCE(COLLATION, ''),
			IF(SUB_PART IS NULL, '', CONCAT(':', SUB_PART)))
			ORDER BY SEQ_IN_INDEX SEPARATOR ','))
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND ` + visible + `
		GROUP BY INDEX_NAME, NON_UNIQUE`
	return qualifyCatalogEntries(ctx, db, table, "index", query, expected, false)
}

func qualifyForeignKeys(ctx context.Context, db *gorm.DB, table string, expected map[string]string) error {
	const query = `SELECT k.CONSTRAINT_NAME,
		CONCAT(GROUP_CONCAT(CONCAT(k.COLUMN_NAME, ':', k.REFERENCED_TABLE_NAME, '.', k.REFERENCED_COLUMN_NAME)
			ORDER BY k.ORDINAL_POSITION SEPARATOR ','), '/',
			IF(r.DELETE_RULE='NO ACTION', 'RESTRICT', r.DELETE_RULE), '/',
			IF(r.UPDATE_RULE='NO ACTION', 'RESTRICT', r.UPDATE_RULE))
		FROM information_schema.KEY_COLUMN_USAGE k
		JOIN information_schema.REFERENTIAL_CONSTRAINTS r ON k.CONSTRAINT_SCHEMA=r.CONSTRAINT_SCHEMA
			AND k.TABLE_NAME=r.TABLE_NAME AND k.CONSTRAINT_NAME=r.CONSTRAINT_NAME
		WHERE k.TABLE_SCHEMA=DATABASE() AND k.TABLE_NAME=? AND k.REFERENCED_TABLE_SCHEMA=DATABASE()
		GROUP BY k.CONSTRAINT_NAME, r.DELETE_RULE, r.UPDATE_RULE`
	return qualifyCatalogEntries(ctx, db, table, "foreign key", query, expected, false)
}

func qualifyCatalogEntries(ctx context.Context, db *gorm.DB, table, kind, query string, expected map[string]string, exact bool) error {
	rows, err := db.WithContext(ctx).Raw(query, table).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	actual := map[string]string{}
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			return err
		}
		if _, known := expected[name]; exact && !known {
			return fmt.Errorf("%s has unrecognized %s %s; refusing unqualified schema", table, kind, name)
		}
		actual[name] = definition
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for name, definition := range expected {
		if actual[name] != definition {
			return fmt.Errorf("%s %s %s has definition %q, expected %q; refusing unqualified schema", table, kind, name, actual[name], definition)
		}
	}
	return nil
}

func (dialect migrationDialect) qualifyArtifactTable(ctx context.Context, db *gorm.DB, table string) error {
	if table == "artifacts" {
		if err := dialect.qualifyColumns(ctx, db, table, map[string]string{
			"UUID": "varchar(191) NOT NULL", "Namespace": "varchar(63) NOT NULL", "Type": "int",
			"URI": "varchar(2048)", "URIHash": "varchar(64)", "Name": "varchar(128)", "Description": "text",
			"CreatedAtInSec": "bigint NOT NULL", "LastUpdateInSec": "bigint NOT NULL",
			"Metadata": "json", "NumberValue": "double", "IdentityKey": "varchar(64)",
		}); err != nil {
			return err
		}
		return dialect.qualifyIndexes(ctx, db, table, map[string]string{
			"PRIMARY": "0:UUID:A", "idx_artifact_identity": "0:Namespace:A,IdentityKey:A",
		})
	}
	if err := dialect.qualifyColumns(ctx, db, table, map[string]string{
		"UUID": "varchar(191) NOT NULL", "ArtifactID": "varchar(191) NOT NULL", "TaskID": "varchar(191) NOT NULL",
		"RunUUID": "varchar(191) NOT NULL", "Type": "int NOT NULL", "Iteration": "bigint NOT NULL",
		"Producer": "json", "ArtifactKey": "varchar(191) NOT NULL",
	}); err != nil {
		return err
	}
	if dialect == mariaDBMigration {
		var collation string
		if err := db.WithContext(ctx).Raw(`SELECT COLLATION_NAME FROM information_schema.COLUMNS
			WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='artifact_tasks' AND COLUMN_NAME='ArtifactKey'`).Row().Scan(&collation); err != nil {
			return fmt.Errorf("inspect artifact_tasks.ArtifactKey collation: %w", err)
		}
		if collation != mariaDBArtifactKeyCollation {
			return fmt.Errorf("artifact_tasks.ArtifactKey has collation %q, expected %s; restore the pre-migration database and retry", collation, mariaDBArtifactKeyCollation)
		}
	}
	if err := dialect.qualifyIndexes(ctx, db, table, map[string]string{
		"PRIMARY": "0:UUID:A", "UniqueLink": "0:ArtifactID:A,TaskID:A,Type:A,Iteration:A,ArtifactKey:A",
	}); err != nil {
		return err
	}
	return qualifyForeignKeys(ctx, db, table, map[string]string{
		"fk_artifact_tasks_artifacts": "ArtifactID:artifacts.UUID/CASCADE/CASCADE",
		"fk_artifact_tasks_runs":      "RunUUID:run_details.UUID/CASCADE/CASCADE",
		"fk_artifact_tasks_task_run":  "TaskID:tasks.UUID,RunUUID:tasks.RunUUID/CASCADE/CASCADE",
	})
}

func (dialect migrationDialect) qualifyRunForeignKeyCollations(ctx context.Context, db *gorm.DB, table string) error {
	if dialect != mariaDBMigration {
		return nil
	}
	const query = `SELECT child.COLLATION_NAME, parent.COLLATION_NAME
		FROM information_schema.COLUMNS child
		JOIN information_schema.COLUMNS parent ON parent.TABLE_SCHEMA=child.TABLE_SCHEMA
		WHERE child.TABLE_SCHEMA=DATABASE() AND child.TABLE_NAME=? AND child.COLUMN_NAME='RunUUID'
			AND parent.TABLE_NAME='run_details' AND parent.COLUMN_NAME='UUID'`
	var child, parent string
	if err := db.WithContext(ctx).Raw(query, table).Row().Scan(&child, &parent); err != nil {
		return fmt.Errorf("inspect %s.RunUUID and run_details.UUID collations: %w", table, err)
	}
	if child != parent {
		return fmt.Errorf("%s.RunUUID collation %q does not match run_details.UUID collation %q; restore compatible migration tables", table, child, parent)
	}
	return nil
}
