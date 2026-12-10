// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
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
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// openSQLite runs the API server's database initialization against path.
func openSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	setConfig(t, map[string]interface{}{
		"DBDriverName":                     sqliteDriverName,
		sqlitePath:                         path,
		common.DBCredentialProviderEnabled: false,
	})
	db, _, dbDialect, _ := initDBClient(context.Background(), time.Second)
	require.Equal(t, sqliteDriverName, dbDialect.Name())
	t.Cleanup(func() { db.Close() })
	return db
}

func TestInitDBClient_SQLiteFileSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "metadata.sqlite")
	db := openSQLite(t, path)

	var journalMode string
	require.NoError(t, db.QueryRow("PRAGMA journal_mode").Scan(&journalMode))
	assert.Equal(t, "wal", journalMode)
	var foreignKeys, busyTimeout int
	require.NoError(t, db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys))
	assert.Equal(t, 1, foreignKeys)
	require.NoError(t, db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout))
	assert.Equal(t, int(sqliteBusyTimeout.Milliseconds()), busyTimeout)

	dbDialect := dialect.NewDBDialect(sqliteDriverName)
	experiments, err := storage.NewExperimentStore(db, util.NewRealTime(), util.NewUUIDGenerator(), dbDialect)
	require.NoError(t, err)
	created, err := experiments.CreateExperiment(&model.Experiment{Name: "Training", Namespace: "team"})
	require.NoError(t, err)

	// Names are unique regardless of case, as on MySQL and PostgreSQL.
	_, err = experiments.CreateExperiment(&model.Experiment{Name: "TRAINING", Namespace: "team"})
	require.Error(t, err)

	require.NoError(t, db.Close())

	// A second initialization stands in for an API server restart: it must
	// reconcile the existing schema rather than treat it as a legacy one.
	restarted := openSQLite(t, path)
	experiments, err = storage.NewExperimentStore(restarted, util.NewRealTime(), util.NewUUIDGenerator(), dbDialect)
	require.NoError(t, err)
	found, err := experiments.GetExperiment(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, "Training", found.Name)
}

func TestInitDBClient_SQLiteConcurrentWritersWait(t *testing.T) {
	db := openSQLite(t, filepath.Join(t.TempDir(), "metadata.sqlite"))
	experiments, err := storage.NewExperimentStore(db, util.NewRealTime(), util.NewUUIDGenerator(), dialect.NewDBDialect(sqliteDriverName))
	require.NoError(t, err)

	// Hold the write lock on one connection, as a worker's transaction would,
	// while other connections write. They must wait for it, not fail.
	holder, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	_, err = holder.Exec(`INSERT INTO "experiments" ("UUID", "Name", "Namespace", "CreatedAtInSec", "LastRunCreatedAtInSec", "StorageState", "Description") VALUES ('held', 'held', 'team', 0, 0, 'AVAILABLE', '')`)
	require.NoError(t, err)

	const writers = 8
	errs := make(chan error, writers)
	var waiting sync.WaitGroup
	for writer := range writers {
		waiting.Add(1)
		go func() {
			defer waiting.Done()
			_, err := experiments.CreateExperiment(&model.Experiment{Name: fmt.Sprintf("experiment-%d", writer), Namespace: "team"})
			errs <- err
		}()
	}
	time.Sleep(200 * time.Millisecond)
	require.Empty(t, errs, "writers must block behind the open transaction")
	require.NoError(t, holder.Commit())
	waiting.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM "experiments"`).Scan(&count))
	assert.Equal(t, writers+1, count)
}

func TestInitDBClient_SQLiteMarksPipelineRefBackfillApplied(t *testing.T) {
	setConfig(t, map[string]interface{}{
		"DBDriverName":                     sqliteDriverName,
		sqlitePath:                         filepath.Join(t.TempDir(), "metadata.sqlite"),
		common.DBCredentialProviderEnabled: false,
	})
	db, gormDB, dbDialect, _ := initDBClient(context.Background(), time.Second)
	t.Cleanup(func() { db.Close() })

	done, err := runPipelineRefBackfillAttempt(context.Background(), gormDB, dbDialect)
	require.NoError(t, err)
	assert.True(t, done)
	applied, err := migrationApplied(gormDB, backfillPipelineRefsMigration)
	require.NoError(t, err)
	assert.True(t, applied)
}

func TestSQLiteDataSourceName_RejectsRelativePath(t *testing.T) {
	_, err := sqliteDataSourceName("metadata.sqlite")
	require.ErrorContains(t, err, "is not an absolute path")
	_, err = sqliteDataSourceName("")
	require.ErrorContains(t, err, "is not an absolute path")
}

// A server and a worker of one installation are two processes that start on
// the same database, each with connections of its own.
func TestMigrateSQLiteSchema_TwoProcessesStartingOnOneDatabase(t *testing.T) {
	open := func(path string) *gorm.DB {
		dataSourceName, err := sqliteDataSourceName(path)
		require.NoError(t, err)
		db, err := gorm.Open(sqlite.Open(dataSourceName), &gorm.Config{})
		require.NoError(t, err)
		pool, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { pool.Close() })
		return db
	}
	for round := 0; round < 5; round++ {
		path := filepath.Join(t.TempDir(), "metadata.sqlite")
		starters := []*gorm.DB{open(path), open(path), open(path)}
		failures := make(chan error, len(starters))
		begin := make(chan struct{})
		for _, db := range starters {
			go func() {
				<-begin
				failures <- migrateSQLiteSchema(db)
			}()
		}
		close(begin)
		for range starters {
			require.NoError(t, <-failures, "round %d: a process failed to start because another was creating the schema", round)
		}
		assert.True(t, starters[0].Migrator().HasTable("run_details"))
	}
}
