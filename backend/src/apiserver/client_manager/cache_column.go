// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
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
	"time"

	sqldrv "github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"gorm.io/gorm"
	"gorm.io/gorm/migrator"
	"gorm.io/gorm/schema"
)

const cachedTaskColumn = "CachedTaskUUID"

var errIncompatibleCacheColumn = errors.New("incompatible native cache column")

// nativeCacheColumnDialector keeps GORM's fresh table definitions intact and
// gives this file sole ownership of the column on existing task tables.
type nativeCacheColumnDialector struct {
	gorm.Dialector
}

func (d nativeCacheColumnDialector) Migrator(db *gorm.DB) gorm.Migrator {
	return nativeCacheColumnMigrator{Migrator: d.Dialector.Migrator(db), db: db}
}

type nativeCacheColumnMigrator struct {
	gorm.Migrator
	db *gorm.DB
}

func (m nativeCacheColumnMigrator) BuildIndexOptions(options []schema.IndexOption, stmt *gorm.Statement) []any {
	return m.Migrator.(migrator.BuildIndexOptionsInterface).BuildIndexOptions(options, stmt)
}

func (m nativeCacheColumnMigrator) AddColumn(table any, name string) error {
	if _, task := table.(*model.Task); task && name == cachedTaskColumn {
		return nil
	}
	return m.Migrator.AddColumn(table, name)
}

func (m nativeCacheColumnMigrator) MigrateColumn(table any, field *schema.Field, column gorm.ColumnType) error {
	if _, task := table.(*model.Task); task && field.DBName == cachedTaskColumn {
		return nil
	}
	return m.Migrator.MigrateColumn(table, field, column)
}

func (m nativeCacheColumnMigrator) ColumnTypes(table any) ([]gorm.ColumnType, error) {
	columns, err := m.Migrator.ColumnTypes(table)
	if _, task := table.(*model.Task); err != nil || !task || m.db.Name() != "postgres" {
		return columns, err
	}
	// PostgreSQL catalogs an explicit DEFAULT NULL as a typed expression.
	// GORM otherwise reconciles these equivalent defaults with ALTER TABLE.
	var names []string
	if err := m.db.Raw(`SELECT column_name FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='tasks' AND column_default LIKE 'NULL::%'`).Scan(&names).Error; err != nil {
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

func reconcileNativeCacheColumn(db *gorm.DB) error {
	var namespace string
	switch db.Name() {
	case "mysql":
		namespace = "DATABASE()"
	case "postgres":
		namespace = "current_schema()"
	default:
		return nil
	}

	ctx, cancel := context.WithTimeout(db.Statement.Context, 3*time.Second)
	defer cancel()
	db = db.WithContext(ctx)
	query := `SELECT DATA_TYPE, CHARACTER_MAXIMUM_LENGTH, IS_NULLABLE
		FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=` + namespace + `
		AND TABLE_NAME='tasks' AND COLUMN_NAME=?`
	hasColumn := func(conn *gorm.DB) (bool, error) {
		var columnType, nullable string
		var length sql.NullInt64
		err := conn.Raw(query, cachedTaskColumn).Row().Scan(&columnType, &length, &nullable)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if (columnType != "varchar" && columnType != "character varying") || length.Int64 != 191 || nullable != "YES" {
			return false, fmt.Errorf("%w: tasks.%s requires nullable varchar(191), found %s(%d), nullable=%s",
				errIncompatibleCacheColumn, cachedTaskColumn, columnType, length.Int64, nullable)
		}
		return true, nil
	}
	exists, err := hasColumn(db)
	if exists || err != nil {
		return err
	}

	// Legacy or interrupted MLMD upgrades get their column from the migrator.
	legacyQuery := `SELECT EXISTS (SELECT 1 FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=` + namespace + `
		AND TABLE_NAME='tasks' AND COLUMN_NAME='MLMDExecutionID') OR EXISTS (
		SELECT 1 FROM information_schema.TABLES WHERE TABLE_SCHEMA=` + namespace + `
		AND TABLE_NAME IN ('tasks_migration_tmp', 'tasks_pre_migration'))`
	var legacy bool
	if err := db.Raw(legacyQuery).Row().Scan(&legacy); err != nil || legacy {
		return err
	}

	if db.Name() == "mysql" {
		_, callerOwnsConnection := db.Statement.ConnPool.(*sql.Conn)
		return onPinnedConnection(db, func(conn *gorm.DB) error {
			physical := conn.Statement.ConnPool.(*sql.Conn)
			if callerOwnsConnection {
				// The caller's connection holds the startup migration lock, so
				// restore it instead of disposing of it.
				var previousLockWait int
				if err := conn.Raw("SELECT @@SESSION.lock_wait_timeout").Row().Scan(&previousLockWait); err != nil {
					return err
				}
				defer restoreCacheColumnSession(physical, previousLockWait)
			} else {
				// Dispose of the pinned connection even when a lock acquisition or
				// timeout is ambiguous. This also restores the pool's session defaults.
				defer physical.Raw(func(any) error { return driver.ErrBadConn })
			}
			var acquired bool
			if err := conn.Raw("SELECT GET_LOCK(CONCAT('kfp:cache-column:', LEFT(SHA2(DATABASE(), 256), 40)), 0)").Row().Scan(&acquired); err != nil {
				return err
			}
			if !acquired {
				return fmt.Errorf("another replica owns the cached task column upgrade")
			}
			if err := conn.Exec("SET SESSION lock_wait_timeout=1").Error; err != nil {
				return err
			}
			exists, err := hasColumn(conn)
			if exists || err != nil {
				return err
			}
			return conn.Exec("ALTER TABLE tasks ADD COLUMN CachedTaskUUID varchar(191) NULL, ALGORITHM=INSTANT").Error
		})
	}

	q := sqldrv.NewDBDialect("pgx").QuoteIdentifier
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout='250ms'").Error; err != nil {
			return err
		}
		if err := tx.Exec("LOCK TABLE " + q("tasks") + " IN ACCESS EXCLUSIVE MODE NOWAIT").Error; err != nil {
			return err
		}
		exists, err := hasColumn(tx)
		if exists || err != nil {
			return err
		}
		return tx.Exec("ALTER TABLE " + q("tasks") + " ADD COLUMN " + q(cachedTaskColumn) + " varchar(191) NULL").Error
	})
}

// restoreCacheColumnSession undoes the MySQL session changes of the cached task
// column upgrade. It discards the connection if it cannot restore them.
func restoreCacheColumnSession(connection *sql.Conn, previousLockWait int) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, restoreError := connection.ExecContext(ctx, fmt.Sprintf("SET SESSION lock_wait_timeout = %d", previousLockWait))
	var released sql.NullInt64
	releaseError := connection.QueryRowContext(ctx, "SELECT RELEASE_LOCK(CONCAT('kfp:cache-column:', LEFT(SHA2(DATABASE(), 256), 40)))").Scan(&released)
	if restoreError != nil || releaseError != nil {
		_ = connection.Raw(func(any) error { return driver.ErrBadConn })
	}
}
