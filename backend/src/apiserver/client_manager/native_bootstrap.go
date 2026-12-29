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
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"gorm.io/gorm"
)

// The empty marker table records intent before the first native model DDL.
// Its existence survives MySQL's implicit DDL commits and process interruption.
const nativeBootstrapMarker = "kfp_native_bootstrap_pending"

func bootstrapNativeSchema(ctx context.Context, database *gorm.DB, dialect string) (bool, error) {
	bootstrapped := false
	err := onPinnedConnection(database.WithContext(ctx), func(db *gorm.DB) error {
		connection := db.Statement.ConnPool.(*sql.Conn)
		models := model.AllModels()
		ownedTables := make(map[string]bool, len(models))
		schemas := make([]*gorm.Statement, 0, len(models))
		for _, entry := range models {
			stmt := &gorm.Statement{DB: db}
			if err := stmt.Parse(entry); err != nil {
				return err
			}
			ownedTables[stmt.Schema.Table] = true
			schemas = append(schemas, stmt)
		}
		inspect := func() ([]string, bool, error) {
			tables, err := db.Migrator().GetTables()
			if err != nil {
				return nil, false, fmt.Errorf("inspect KFP bootstrap catalog: %w", err)
			}
			if slices.Contains(tables, nativeBootstrapMarker) {
				return tables, true, nil
			}
			for _, table := range tables {
				if !ownedTables[table] {
					continue
				}
				state, err := mlmd.ClassifyStartupOnConnection(ctx, connection, dialect)
				if err != nil || state != mlmd.Fresh {
					return tables, false, err
				}
				return nil, false, fmt.Errorf("unmarked KFP table %s prevents native bootstrap; use a new empty database or restore a verified backup", table)
			}
			return tables, true, nil
		}
		_, needed, err := inspect()
		if err != nil || !needed {
			return err
		}
		unlock, err := lockNativeBootstrap(ctx, connection, dialect)
		if err != nil {
			return err
		}
		defer unlock()
		boundLockWait := boundPostgreSQLBootstrapLockWait
		if dialect == "mysql" {
			boundLockWait = mlmd.BoundMetadataLockWait
		}
		restoreLockWait, err := boundLockWait(ctx, connection)
		if err != nil {
			return fmt.Errorf("bound KFP native bootstrap metadata-lock wait: %w", err)
		}
		defer restoreLockWait()
		tables, needed, err := inspect()
		if err != nil || !needed {
			return err
		}
		marked := slices.Contains(tables, nativeBootstrapMarker)
		for _, object := range []string{"tasks_pre_migration", "tasks_migration_tmp", "mlmd_migration_state",
			"mlmd_migration_complete", "transfer_identities_pre_migration", "transfer_identities_migration_tmp"} {
			if slices.Contains(tables, object) {
				return fmt.Errorf("existing KFP table %s prevents native bootstrap; inspect or restore the database", object)
			}
		}
		for i, stmt := range schemas {
			if !slices.Contains(tables, stmt.Schema.Table) {
				continue
			}
			// A CREATE TABLE in the bootstrap creates all model columns at once.
			// Index creation can be interrupted independently, so GORM repairs indexes.
			columns, err := db.Migrator().ColumnTypes(models[i])
			if err != nil {
				return err
			}
			if len(columns) != len(stmt.Schema.DBNames) {
				return fmt.Errorf("unexpected column count in native bootstrap table %s", stmt.Schema.Table)
			}
			for _, column := range columns {
				if !slices.Contains(stmt.Schema.DBNames, column.Name()) {
					return fmt.Errorf("unexpected column %s in native bootstrap table %s", column.Name(), stmt.Schema.Table)
				}
			}
		}
		if !marked {
			if err := db.Exec("CREATE TABLE " + nativeBootstrapMarker + " (id integer PRIMARY KEY)").Error; err != nil {
				return err
			}
		}
		if err := autoMigrate(db); err != nil {
			return err
		}
		state, err := mlmd.ClassifyStartupOnConnection(ctx, connection, dialect)
		if err != nil {
			return err
		}
		if state != mlmd.Native {
			return fmt.Errorf("native bootstrap did not produce a complete KFP schema")
		}
		if err := db.Exec("DROP TABLE " + nativeBootstrapMarker).Error; err != nil {
			return err
		}
		bootstrapped = true
		return nil
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return false, fmt.Errorf("KFP native bootstrap timed out acquiring a PostgreSQL lock; release the blocking transaction and retry startup: %w", err)
	}
	return bootstrapped, err
}

// onPinnedConnection runs migrate on the connection database is already bound
// to, such as the one holding the startup migration lock, or on one connection
// from the pool. Gorm's Connection method fails on a bound session.
func onPinnedConnection(database *gorm.DB, migrate func(db *gorm.DB) error) error {
	if _, pinned := database.Statement.ConnPool.(*sql.Conn); pinned {
		return migrate(database)
	}
	return database.Connection(migrate)
}

func boundPostgreSQLBootstrapLockWait(ctx context.Context, connection *sql.Conn) (func(), error) {
	const maximumMillis = 1000
	var previousMillis int
	if err := connection.QueryRowContext(ctx, "SELECT setting::integer FROM pg_settings WHERE name = 'lock_timeout'").Scan(&previousMillis); err != nil {
		return nil, err
	}
	// PostgreSQL treats zero as an unlimited wait.
	if previousMillis > 0 && previousMillis <= maximumMillis {
		return func() {}, nil
	}
	setTimeout := func(ctx context.Context, millis int) error {
		_, err := connection.ExecContext(ctx, "SELECT set_config('lock_timeout', $1, false)", fmt.Sprintf("%dms", millis))
		if err != nil {
			// The session setting may have changed if the server's reply was lost.
			_ = connection.Raw(func(any) error { return driver.ErrBadConn })
		}
		return err
	}
	if err := setTimeout(ctx, maximumMillis); err != nil {
		return nil, err
	}
	return func() {
		restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = setTimeout(restoreCtx, previousMillis)
	}, nil
}

func lockNativeBootstrap(ctx context.Context, connection *sql.Conn, dialect string) (func(), error) {
	var acquire, release string
	if dialect == "mysql" {
		const key = "SHA2(CONCAT('kfp_native_bootstrap:', DATABASE()), 256)"
		acquire = "SELECT GET_LOCK(" + key + ", 10) = 1"
		release = "SELECT RELEASE_LOCK(" + key + ") = 1"
	} else {
		const key = "hashtext(current_database()), hashtext('kfp_native_bootstrap:' || current_schema())"
		acquire = "SELECT pg_try_advisory_lock(" + key + ")"
		release = "SELECT pg_advisory_unlock(" + key + ")"
	}
	var locked sql.NullBool
	if err := connection.QueryRowContext(ctx, acquire).Scan(&locked); err != nil {
		_ = connection.Raw(func(any) error { return driver.ErrBadConn })
		return nil, fmt.Errorf("acquire KFP native bootstrap lock: %w", err)
	}
	if !locked.Bool {
		return nil, fmt.Errorf("another KFP replica is initializing the database; retry startup")
	}
	return func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var released sql.NullBool
		if err := connection.QueryRowContext(releaseCtx, release).Scan(&released); err != nil || !released.Bool {
			_ = connection.Raw(func(any) error { return driver.ErrBadConn })
		}
	}, nil
}
