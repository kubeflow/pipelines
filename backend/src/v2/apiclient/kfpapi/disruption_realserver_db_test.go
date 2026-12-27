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

package kfpapi_test

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// dbDSNEnv names the variables that opt a driver in. CI already sets both.
var dbDSNEnv = map[string]string{
	"mysql": "KFP_RECURRING_MYSQL_TEST_DSN",
	"pgx":   "KFP_NATIVE_POSTGRES_TEST_DSN",
}

// newDBClientManager returns a client manager whose run, task and artifact
// stores use a private MySQL database or PostgreSQL schema, dropped on cleanup.
// It skips when the driver's DSN variable is unset.
func newDBClientManager(t *testing.T, driver string) *resource.FakeClientManager {
	t.Helper()
	dsn := os.Getenv(dbDSNEnv[driver])
	if dsn == "" {
		t.Skip("set " + dbDSNEnv[driver] + " to run against " + driver)
	}
	d := dialect.NewDBDialect(driver)
	name := fmt.Sprintf("kfp_runtime_%d", time.Now().UnixNano())
	var (
		admin        *sql.DB
		open         func() *sql.DB
		ormDialector func(*sql.DB) gorm.Dialector
		create, drop string
	)
	if driver == "mysql" {
		config, err := mysqldriver.ParseDSN(dsn)
		require.NoError(t, err)
		config.DBName = ""
		admin, err = sql.Open(driver, config.FormatDSN())
		require.NoError(t, err)
		create = "CREATE DATABASE " + d.QuoteIdentifier(name) + " CHARACTER SET utf8mb4"
		drop = "DROP DATABASE " + d.QuoteIdentifier(name)
		config.DBName = name
		open = func() *sql.DB {
			db, err := sql.Open(driver, config.FormatDSN())
			require.NoError(t, err)
			return db
		}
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
	t.Cleanup(func() {
		_, err := admin.Exec(drop)
		require.NoError(t, err)
	})
	db := open()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	orm, err := gorm.Open(ormDialector(db), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, orm.AutoMigrate(model.AllModels()...))

	// The experiment and resource-reference stores stay on SQLite: the run,
	// task and artifact paths under test never read them.
	clientManager := newRealClientManager(t)
	clock, uuid := clientManager.Time(), clientManager.UUID()
	clientManager.SetRunStore(storage.NewRunStore(db, clock, d))
	clientManager.SetTaskStore(storage.NewTaskStore(db, clock, uuid, d))
	clientManager.SetArtifactStore(storage.NewArtifactStore(db, clock, uuid, d))
	clientManager.SetArtifactTaskStore(storage.NewArtifactTaskStore(db, uuid, d))
	return clientManager
}

// backendFunc returns a fresh API server backend for one subtest.
type backendFunc func(t *testing.T) *resource.FakeClientManager

// eachBackend runs fn on the in-memory SQLite backend, then on MySQL and
// PostgreSQL when their DSN variables are set (see dbDSNEnv).
func eachBackend(t *testing.T, fn func(t *testing.T, backend backendFunc)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) { fn(t, newRealClientManager) })
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			fn(t, func(t *testing.T) *resource.FakeClientManager { return newDBClientManager(t, driver) })
		})
	}
}
