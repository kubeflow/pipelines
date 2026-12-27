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

func forEachDatabase(t *testing.T, test func(t *testing.T, cm *resource.FakeClientManager)) {
	t.Helper()
	for _, driver := range []string{"sqlite", "mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			cm := newRealClientManager(t)
			if driver != "sqlite" {
				useDatabase(t, cm, driver)
			}
			test(t, cm)
		})
	}
}

func useDatabase(t *testing.T, cm *resource.FakeClientManager, driver string) {
	t.Helper()
	env := "KFP_RECURRING_MYSQL_TEST_DSN"
	if driver == "pgx" {
		env = "KFP_NATIVE_POSTGRES_TEST_DSN"
	}
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skip("set " + env + " to a disposable database")
	}

	d := dialect.NewDBDialect(driver)
	name := fmt.Sprintf("kfp_disruption_%d", time.Now().UnixNano())
	var admin, db *sql.DB
	var dialector func() gorm.Dialector
	var create, drop string

	if driver == "mysql" {
		config, err := mysqldriver.ParseDSN(dsn)
		require.NoError(t, err)
		config.DBName = ""
		admin, err = sql.Open("mysql", config.FormatDSN())
		require.NoError(t, err)
		config.DBName = name
		db, err = sql.Open("mysql", config.FormatDSN())
		require.NoError(t, err)
		create = "CREATE DATABASE " + d.QuoteIdentifier(name) + " CHARACTER SET utf8mb4"
		drop = "DROP DATABASE " + d.QuoteIdentifier(name)
		dialector = func() gorm.Dialector { return mysql.New(mysql.Config{Conn: db}) }
	} else {
		config, err := pgx.ParseConfig(dsn)
		require.NoError(t, err)
		admin = stdlib.OpenDB(*config)
		config.RuntimeParams["search_path"] = name
		db = stdlib.OpenDB(*config)
		create = "CREATE SCHEMA " + d.QuoteIdentifier(name)
		drop = "DROP SCHEMA " + d.QuoteIdentifier(name) + " CASCADE"
		dialector = func() gorm.Dialector { return postgres.New(postgres.Config{Conn: db}) }
	}

	// Cleanups run last-in, first-out: close db, drop it, then close admin.
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	_, err := admin.Exec(create)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(drop)
		require.NoError(t, err)
	})
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	orm, err := gorm.Open(dialector(), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, orm.AutoMigrate(model.AllModels()...))

	cm.SetRunStore(storage.NewRunStore(db, cm.Time(), d))
	cm.SetTaskStore(storage.NewTaskStore(db, cm.Time(), cm.UUID(), d))
	cm.SetArtifactStore(storage.NewArtifactStore(db, cm.Time(), cm.UUID(), d))
	cm.SetArtifactTaskStore(storage.NewArtifactTaskStore(db, cm.UUID(), d))
}
