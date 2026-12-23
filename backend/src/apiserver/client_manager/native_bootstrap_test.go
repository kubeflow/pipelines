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
	"os"
	"reflect"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestMLMDNativeBootstrapRecoversInterruptedMySQL(t *testing.T) {
	dsn := os.Getenv("KFP_MLMD_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("set KFP_MLMD_MYSQL_TEST_DSN to a disposable MySQL service")
	}
	for _, prefix := range []struct {
		name  string
		model any
	}{
		{name: "after adoption receipts", model: &model.RecurringRunAdoption{}},
		{name: "before tasks", model: &model.Run{}},
		{name: "before artifact tasks", model: &model.Artifact{}},
	} {
		t.Run(prefix.name, func(t *testing.T) {
			ctx := context.Background()
			sqlDB, _ := releasedStartupDatabase(t, dsn)
			db, err := gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, DefaultStringSize: 255}), &gorm.Config{})
			require.NoError(t, err)
			applyNativeModelPrefix(t, db, prefix.model)
			_, err = bootstrapNativeSchema(ctx, db, "mysql")
			require.Error(t, err, "unmarked partial schema must fail closed")
			require.NoError(t, db.Exec("CREATE TABLE "+nativeBootstrapMarker+" (id integer PRIMARY KEY)").Error)
			type result struct {
				resumed bool
				err     error
			}
			results := make(chan result, 2)
			for range 2 {
				go func() {
					resumed, err := bootstrapNativeSchema(ctx, db, "mysql")
					results <- result{resumed: resumed, err: err}
				}()
			}
			first, second := <-results, <-results
			require.NoError(t, first.err)
			require.NoError(t, second.err)
			require.NotEqual(t, first.resumed, second.resumed, "only one replica may resume bootstrap")
			state, err := mlmd.ClassifyStartup(ctx, sqlDB, "mysql")
			require.NoError(t, err)
			require.Equal(t, mlmd.Native, state)
			require.False(t, db.Migrator().HasTable(nativeBootstrapMarker))
		})
	}
}

func applyNativeModelPrefix(t *testing.T, db *gorm.DB, lastModel any) {
	t.Helper()
	models := model.AllModels()
	for i, entry := range models {
		if reflect.TypeOf(entry) == reflect.TypeOf(lastModel) {
			require.NoError(t, db.AutoMigrate(models[:i+1]...))
			return
		}
	}
	t.Fatalf("missing bootstrap test model %T", lastModel)
}

func TestMySQLBootstrapBoundsMetadataLockWait(t *testing.T) {
	dsn := os.Getenv("KFP_MLMD_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("set KFP_MLMD_MYSQL_TEST_DSN to a disposable MySQL service")
	}
	ctx := context.Background()
	sqlDB, _ := releasedStartupDatabase(t, dsn)
	sqlDB.SetMaxOpenConns(2)
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, DefaultStringSize: 255}), &gorm.Config{})
	require.NoError(t, err)
	applyNativeModelPrefix(t, db, &model.Artifact{})
	const index = "idx_artifact_created_timestamp"
	require.NoError(t, db.Migrator().DropIndex(&model.Artifact{}, index))
	require.NoError(t, db.Exec("CREATE TABLE "+nativeBootstrapMarker+" (id integer PRIMARY KEY)").Error)
	blocker, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer blocker.Close()
	reader, err := blocker.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer reader.Rollback()
	var count int
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM artifacts").Scan(&count))
	// The reader holds one connection, leaving the other for bootstrap and the
	// subsequent session-setting check.
	_, err = sqlDB.Exec("SET SESSION lock_wait_timeout=8")
	require.NoError(t, err)
	bootCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	resumed, err := bootstrapNativeSchema(bootCtx, db, "mysql")
	require.False(t, resumed)
	var mysqlErr *mysqlDriver.MySQLError
	require.ErrorAs(t, err, &mysqlErr, "bootstrap must hit MySQL's metadata-lock timeout before the outer deadline")
	require.EqualValues(t, 1205, mysqlErr.Number)
	var lockWait int
	var lockFree bool
	require.NoError(t, sqlDB.QueryRow("SELECT @@SESSION.lock_wait_timeout, IS_FREE_LOCK(SHA2(CONCAT('kfp_native_bootstrap:', DATABASE()), 256))").Scan(&lockWait, &lockFree))
	require.Equal(t, 8, lockWait)
	require.True(t, lockFree)
	require.True(t, db.Migrator().HasTable(nativeBootstrapMarker))
	require.False(t, db.Migrator().HasIndex(&model.Artifact{}, index))
	require.NoError(t, reader.Rollback())
	resumed, err = bootstrapNativeSchema(ctx, db, "mysql")
	require.NoError(t, err)
	require.True(t, resumed)
	require.True(t, db.Migrator().HasIndex(&model.Artifact{}, index))
	require.False(t, db.Migrator().HasTable(nativeBootstrapMarker))
}

func TestNativeStartupRefusesMissingRunDetails(t *testing.T) {
	dsn := os.Getenv("KFP_MLMD_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("set KFP_MLMD_MYSQL_TEST_DSN to a disposable MySQL service")
	}
	sqlDB, settings := releasedStartupDatabase(t, dsn)
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, DefaultStringSize: 255}), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(model.AllModels()...))
	_, err = sqlDB.Exec(`SET FOREIGN_KEY_CHECKS=0;
		INSERT INTO tasks (UUID, Namespace, RunUUID, pods, CreatedAtInSec, Fingerprint, State, Type, TypeAttrs)
		VALUES ('retained-task', 'kubeflow', 'missing-run', JSON_ARRAY(), 0, '', 0, 0, JSON_OBJECT());
		DROP TABLE run_details;
		SET FOREIGN_KEY_CHECKS=1`)
	require.NoError(t, err)
	output, err := runReleasedStartup(t, settings, 30*time.Second, "GOTRACEBACK=none")
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "run_details table is missing from an existing KFP schema")
	require.False(t, db.Migrator().HasTable(&model.Run{}))
	var runID string
	require.NoError(t, sqlDB.QueryRow("SELECT RunUUID FROM tasks WHERE UUID='retained-task'").Scan(&runID))
	require.Equal(t, "missing-run", runID)
}
