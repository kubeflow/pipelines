// Copyright 2018-2025 The Kubeflow Authors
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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	mysqlStd "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/validation"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

// getTestSQLite returns an isolated in-memory sqlite DB for each test.
// We use a unique DSN per test to avoid "table already exists" collisions when tests reuse the same shared cache.
func getTestSQLite(t *testing.T) *gorm.DB {
	t.Helper()
	// sanitize test name to be a valid sqlite file identifier
	name := strings.ReplaceAll(t.Name(), "/", "_")
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", name)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	return db
}

func createOldExperimentSchema(t *testing.T, db *gorm.DB) {
	t.Helper()
	// Ensure a clean slate if a previous test already created it in the shared cache.
	require.NoError(t, db.Exec(`DROP TABLE IF EXISTS experiments`).Error)

	stmt := `
CREATE TABLE IF NOT EXISTS experiments (
  UUID TEXT NOT NULL,
  Name TEXT NOT NULL,
  Namespace TEXT NOT NULL,
  CreatedAtInSec INTEGER NOT NULL DEFAULT 0,
  LastRunCreatedAtInSec INTEGER NOT NULL DEFAULT 0,
  StorageState TEXT NOT NULL DEFAULT 'STORAGESTATE_AVAILABLE',
  PRIMARY KEY (UUID)
);`
	require.NoError(t, db.Exec(stmt).Error)
}

// insertTooLongExperimentName inserts one row whose Name exceeds 128 chars.
func insertTooLongExperimentName(t *testing.T, db *gorm.DB) {
	t.Helper()
	longName := strings.Repeat("x", 150)
	err := db.Exec(`
INSERT INTO experiments (UUID, Name, Namespace, CreatedAtInSec, LastRunCreatedAtInSec, StorageState)
VALUES (?, ?, 'ns', 0, 0, 'STORAGESTATE_AVAILABLE')`, "uuid-1", longName).Error
	require.NoError(t, err)
}

func TestRunPreflightLengthChecks_FailOnTooLong(t *testing.T) {
	db := getTestSQLite(t)

	createOldExperimentSchema(t, db)
	insertTooLongExperimentName(t, db)

	specs := []validation.ColLenSpec{
		{Model: &model.Experiment{}, Field: "Name", Max: 128},
	}

	dialect := dialect.NewDBDialect("sqlite")
	err := runPreflightLengthChecks(db, dialect, specs)
	t.Logf("FULL ERR:\n%+v", err)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Preflight")
}

func TestRunPreflightLengthChecks_PassWhenOK(t *testing.T) {
	db := getTestSQLite(t)

	createOldExperimentSchema(t, db)
	// no long rows

	dialect := dialect.NewDBDialect("sqlite")
	err := runPreflightLengthChecks(db, dialect, []validation.ColLenSpec{
		{Model: &model.Experiment{}, Field: "Name", Max: 128},
	})
	require.NoError(t, err)
}

func TestFieldMeta_TaskRunId(t *testing.T) {
	// FieldMeta only inspects schema; sqlite driver is sufficient.
	db := getTestSQLite(t)
	table, dbCol, err := FieldMeta(db, &model.Task{}, "RunUUID")
	require.NoError(t, err)
	assert.Equal(t, "tasks", table)
	assert.Equal(t, "RunUUID", dbCol)
}

// The legacy upgrade resolves every LengthSpecs entry before changing the
// schema, so a spec that names a renamed field stops every legacy upgrade.
func TestLengthSpecsResolveToModelFields(t *testing.T) {
	db := getTestSQLite(t)
	for _, spec := range validation.LengthSpecs {
		_, _, err := FieldMeta(db, spec.Model, spec.Field)
		assert.NoError(t, err, "LengthSpecs entry %T.%s", spec.Model, spec.Field)
	}

	require.NoError(t, autoMigrate(db))
	assert.NoError(t, runPreflightLengthChecks(db, dialect.NewDBDialect("sqlite"), validation.LengthSpecs))
}

func TestAutoMigrateCreatesTaskLogicalKeyUniqueIndex(t *testing.T) {
	db := getTestSQLite(t)

	require.NoError(t, autoMigrate(db))
	assert.True(t, db.Migrator().HasColumn(&model.Task{}, "LogicalKey"))
	assert.True(t, db.Migrator().HasIndex(&model.Task{}, "idx_tasks_logical_key"))
}

func TestAutoMigrateCreatesTaskUUIDRunUniqueIndex(t *testing.T) {
	db := getTestSQLite(t)

	require.NoError(t, autoMigrate(db))
	assert.True(t, db.Migrator().HasIndex(&model.Task{}, "idx_tasks_uuid_run"))
	assert.True(t, db.Migrator().HasIndex(&model.Artifact{}, "idx_artifact_identity"))
}

func TestNativeCacheColumnDefersOnCompressedMySQLTasks(t *testing.T) {
	db := getTestMySQL(t)
	require.NoError(t, autoMigrate(db))
	seedNativeCacheUpgradeTasks(t, db)
	require.True(t, db.Migrator().HasColumn(&model.Task{}, "CachedTaskUUID"))
	require.NoError(t, db.Exec("ALTER TABLE tasks DROP COLUMN CachedTaskUUID, ROW_FORMAT=COMPRESSED").Error)

	var before, after uint64
	const tableID = "SELECT TABLE_ID FROM information_schema.INNODB_TABLES WHERE NAME=CONCAT(DATABASE(), '/tasks')"
	require.NoError(t, db.Raw(tableID).Row().Scan(&before))
	require.NoError(t, autoMigrate(db))
	require.False(t, db.Migrator().HasColumn(&model.Task{}, "CachedTaskUUID"), "startup must defer when INSTANT is unsupported")
	require.NoError(t, db.Raw(tableID).Row().Scan(&after))
	require.Equal(t, before, after, "startup must preserve the existing InnoDB table")
}

func TestNativeCacheColumnAddsInstantlyOnMySQL(t *testing.T) {
	db := getTestMySQL(t)
	require.NoError(t, autoMigrate(db))
	seedNativeCacheUpgradeTasks(t, db)
	require.NoError(t, db.Exec("ALTER TABLE tasks DROP COLUMN CachedTaskUUID").Error)
	const tableID = "SELECT TABLE_ID FROM information_schema.INNODB_TABLES WHERE NAME=CONCAT(DATABASE(), '/tasks')"
	var before, after uint64
	require.NoError(t, db.Raw(tableID).Row().Scan(&before))
	require.NoError(t, autoMigrate(db))
	require.True(t, db.Migrator().HasColumn(&model.Task{}, "CachedTaskUUID"))
	require.NoError(t, db.Raw(tableID).Row().Scan(&after))
	require.Equal(t, before, after)
}

func seedNativeCacheUpgradeTasks(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Create(&model.Run{UUID: "cache-upgrade-run", ExperimentId: "exp"}).Error)
	for _, id := range []string{"cache-upgrade-blocker", "cache-upgrade-independent"} {
		require.NoError(t, db.Model(&model.Task{}).Create(map[string]any{
			"UUID": id, "RunUUID": "cache-upgrade-run", "Namespace": "ns",
			"pods": "[]", "TypeAttrs": "{}", "CreatedAtInSec": 1,
			"Fingerprint": "", "State": 1, "Type": 1,
		}).Error)
	}
}

func TestNativeCacheColumnBoundsMySQLMetadataWait(t *testing.T) {
	db := getTestMySQL(t)
	require.NoError(t, autoMigrate(db))
	seedNativeCacheUpgradeTasks(t, db)
	require.NoError(t, db.Exec("ALTER TABLE tasks DROP COLUMN CachedTaskUUID").Error)
	blocker := db.Begin()
	require.NoError(t, blocker.Error)
	defer blocker.Rollback()
	var id string
	require.NoError(t, blocker.Raw("SELECT UUID FROM tasks WHERE UUID='cache-upgrade-blocker'").Row().Scan(&id))

	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, autoMigrate(db.WithContext(ctx)))
	t.Logf("Native upgrade returned with the original read transaction open after %v", time.Since(started))
	require.False(t, db.Migrator().HasColumn(&model.Task{}, "CachedTaskUUID"))
	verifyIndependentNativeTaskIO(t, db)
}

func verifyIndependentNativeTaskIO(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	driverName := db.Name()
	if driverName == "postgres" {
		driverName = "pgx"
	}
	q := dialect.NewDBDialect(driverName).QuoteIdentifier
	started := time.Now()
	var id string
	where := " WHERE " + q("UUID") + "='cache-upgrade-independent'"
	require.NoError(t, db.WithContext(ctx).Raw("SELECT "+q("UUID")+" FROM tasks"+where).Row().Scan(&id))
	require.NoError(t, db.WithContext(ctx).Exec("UPDATE tasks SET "+q("State")+"=2"+where).Error)
	t.Logf("Independent read and write completed in %v", time.Since(started))
}

func TestNativeCacheColumnDefersOnContendedPostgreSQLTasks(t *testing.T) {
	dsn := os.Getenv("KFP_NATIVE_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("set KFP_NATIVE_POSTGRES_TEST_DSN to a disposable PostgreSQL server")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	schemaName := fmt.Sprintf("kfp_cache_column_%d", time.Now().UnixNano())
	quote := dialect.NewDBDialect("pgx").QuoteIdentifier
	_, err = admin.Exec("CREATE SCHEMA " + quote(schemaName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec("DROP SCHEMA " + quote(schemaName) + " CASCADE")
		require.NoError(t, err)
	})
	cfg.RuntimeParams["search_path"] = schemaName
	conn := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn}), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, autoMigrate(db))
	seedNativeCacheUpgradeTasks(t, db)
	require.NoError(t, db.Exec(`ALTER TABLE tasks DROP COLUMN "CachedTaskUUID"`).Error)

	blocker, err := conn.Begin()
	require.NoError(t, err)
	defer blocker.Rollback()
	var id string
	require.NoError(t, blocker.QueryRow(`SELECT "UUID" FROM tasks WHERE "UUID"='cache-upgrade-blocker'`).Scan(&id))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, autoMigrate(db.WithContext(ctx)), "startup should defer the addition")
	require.False(t, db.Migrator().HasColumn(&model.Task{}, "CachedTaskUUID"))
	verifyIndependentNativeTaskIO(t, db)
	require.NoError(t, blocker.Rollback())

	var before, after uint64
	const relation = "SELECT pg_relation_filenode('tasks'::regclass)"
	require.NoError(t, db.Raw(relation).Row().Scan(&before))
	require.NoError(t, autoMigrate(db))
	require.True(t, db.Migrator().HasColumn(&model.Task{}, "CachedTaskUUID"))
	require.NoError(t, db.Raw(relation).Row().Scan(&after))
	require.Equal(t, before, after)
}

func TestValidateRequiredConfig(t *testing.T) {
	tests := []struct {
		name        string
		bucketName  string
		host        string
		accessKey   string
		secretKey   string
		wantErr     bool
		errContains string
	}{
		{
			name:       "all fields provided",
			bucketName: "my-bucket",
			host:       "minio-service",
			accessKey:  "access",
			secretKey:  "secret",
			wantErr:    false,
		},
		{
			name:        "empty bucket name",
			bucketName:  "",
			host:        "minio-service",
			accessKey:   "access",
			secretKey:   "secret",
			wantErr:     true,
			errContains: "BucketName is required",
		},
		{
			name:        "empty host",
			bucketName:  "my-bucket",
			host:        "",
			accessKey:   "access",
			secretKey:   "secret",
			wantErr:     true,
			errContains: "Host is required",
		},
		{
			name:       "empty credentials for IRSA - should pass",
			bucketName: "my-bucket",
			host:       "s3.amazonaws.com",
			accessKey:  "",
			secretKey:  "",
			wantErr:    false,
		},
		{
			name:        "only accessKey provided - should fail",
			bucketName:  "my-bucket",
			host:        "s3.amazonaws.com",
			accessKey:   "access",
			secretKey:   "",
			wantErr:     true,
			errContains: "must both be set or both be empty",
		},
		{
			name:        "only secretKey provided - should fail",
			bucketName:  "my-bucket",
			host:        "s3.amazonaws.com",
			accessKey:   "",
			secretKey:   "secret",
			wantErr:     true,
			errContains: "must both be set or both be empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRequiredConfig(tt.bucketName, tt.host, tt.accessKey, tt.secretKey)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

type fakeS3Client struct {
	headErr         error
	createErr       error
	headCalls       int
	createCalls     int
	lastCreateInput *s3.CreateBucketInput
}

func TestAutoMigrateCreatesArtifactWriteIdentityTable(t *testing.T) {
	db := getTestSQLite(t)

	require.NoError(t, autoMigrate(db))
	assert.True(t, db.Migrator().HasTable(&model.ArtifactWriteIdentity{}))
}

func (f *fakeS3Client) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	f.headCalls++
	if f.headErr != nil {
		return nil, f.headErr
	}
	return &s3.HeadBucketOutput{}, nil
}

func (f *fakeS3Client) CreateBucket(_ context.Context, params *s3.CreateBucketInput, _ ...func(*s3.Options)) (*s3.CreateBucketOutput, error) {
	f.createCalls++
	f.lastCreateInput = params
	if f.createErr != nil {
		return nil, f.createErr
	}
	return &s3.CreateBucketOutput{}, nil
}

func TestEnsureBucketExistsWithClient_BucketAlreadyExists(t *testing.T) {
	client := &fakeS3Client{}
	cfg := &blobStorageConfig{bucketName: "existing", region: "us-east-1"}

	err := ensureBucketExistsWithClient(context.Background(), client, cfg)
	require.NoError(t, err)
	assert.Equal(t, 1, client.headCalls)
	assert.Equal(t, 0, client.createCalls)
}

func TestEnsureBucketExistsWithClient_CreatesBucket(t *testing.T) {
	client := &fakeS3Client{headErr: &s3types.NotFound{}}
	cfg := &blobStorageConfig{bucketName: "missing", region: "us-west-2"}

	err := ensureBucketExistsWithClient(context.Background(), client, cfg)
	require.NoError(t, err)
	assert.Equal(t, 1, client.headCalls)
	assert.Equal(t, 1, client.createCalls)
	require.NotNil(t, client.lastCreateInput.CreateBucketConfiguration)
	assert.Equal(t, s3types.BucketLocationConstraint("us-west-2"), client.lastCreateInput.CreateBucketConfiguration.LocationConstraint)
}

func TestEnsureBucketExistsWithClient_CreateBucketAlreadyOwned(t *testing.T) {
	client := &fakeS3Client{
		headErr:   &s3types.NotFound{},
		createErr: &s3types.BucketAlreadyOwnedByYou{},
	}
	cfg := &blobStorageConfig{bucketName: "missing", region: "us-east-1"}

	err := ensureBucketExistsWithClient(context.Background(), client, cfg)
	require.NoError(t, err)
	assert.Equal(t, 1, client.headCalls)
	assert.Equal(t, 1, client.createCalls)
}

func TestEnsureBucketExistsWithClient_CreateBucketAlreadyExistsForeignOwner(t *testing.T) {
	client := &fakeS3Client{
		headErr:   &s3types.NotFound{},
		createErr: &s3types.BucketAlreadyExists{},
	}
	cfg := &blobStorageConfig{bucketName: "foreign-bucket", region: "us-east-1"}

	err := ensureBucketExistsWithClient(context.Background(), client, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create object store bucket")
	assert.Equal(t, 1, client.headCalls)
	assert.Equal(t, 1, client.createCalls)
}

func TestEnsureBucketExistsWithClient_CreateBucketError(t *testing.T) {
	client := &fakeS3Client{
		headErr:   &s3types.NotFound{},
		createErr: errors.New("access denied"),
	}
	cfg := &blobStorageConfig{bucketName: "missing", region: "us-east-1"}

	err := ensureBucketExistsWithClient(context.Background(), client, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create object store bucket")
	assert.Equal(t, 1, client.headCalls)
	assert.Equal(t, 1, client.createCalls)
}

func TestEnsureBucketExistsWithClient_HeadBucketPermissionDenied(t *testing.T) {
	client := &fakeS3Client{
		headErr: errors.New("access denied"),
	}
	cfg := &blobStorageConfig{bucketName: "forbidden", region: "us-east-1"}

	err := ensureBucketExistsWithClient(context.Background(), client, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to check if bucket")
	assert.Equal(t, 1, client.headCalls)
	assert.Equal(t, 0, client.createCalls)
}

func TestBuildCreateBucketInput_DefaultRegion(t *testing.T) {
	input := buildCreateBucketInput(&blobStorageConfig{
		bucketName: "test",
		region:     "us-east-1",
	})

	assert.Nil(t, input.CreateBucketConfiguration)
}

type fakeS3HTTPServer struct {
	t       *testing.T
	server  *httptest.Server
	buckets map[string]bool
	log     []string
}

func newFakeS3HTTPServer(t *testing.T) *fakeS3HTTPServer {
	f := &fakeS3HTTPServer{
		t:       t,
		buckets: make(map[string]bool),
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeS3HTTPServer) endpoint() string {
	return strings.TrimPrefix(f.server.URL, "http://")
}

func (f *fakeS3HTTPServer) handle(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "missing bucket", http.StatusBadRequest)
		return
	}
	bucket := parts[0]

	switch r.Method {
	case http.MethodHead:
		f.log = append(f.log, "HEAD:"+bucket)
		if f.buckets[bucket] {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	case http.MethodPut:
		f.log = append(f.log, "PUT:"+bucket)
		if f.buckets[bucket] {
			// Simulate already existing bucket.
			http.Error(w, "BucketAlreadyOwnedByYou", http.StatusConflict)
			return
		}
		f.buckets[bucket] = true
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, "unsupported", http.StatusMethodNotAllowed)
	}
}

func (f *fakeS3HTTPServer) setBucket(name string) {
	f.buckets[name] = true
}

func (f *fakeS3HTTPServer) requestLog() []string {
	return f.log
}

func TestEnsureBucketExists_IntegrationCreatesBucket(t *testing.T) {
	server := newFakeS3HTTPServer(t)
	cfg := &blobStorageConfig{
		bucketName: "integration-bucket",
		endpoint:   server.endpoint(),
		region:     "us-west-2",
		secure:     false,
		accessKey:  "key",
		secretKey:  "secret",
	}

	err := ensureBucketExists(context.Background(), cfg)
	require.NoError(t, err)

	log := server.requestLog()
	require.Len(t, log, 2)
	assert.Equal(t, "HEAD:integration-bucket", log[0])
	assert.Equal(t, "PUT:integration-bucket", log[1])
}

func TestEnsureBucketExists_IntegrationBucketAlreadyExists(t *testing.T) {
	server := newFakeS3HTTPServer(t)
	server.setBucket("existing-bucket")

	cfg := &blobStorageConfig{
		bucketName: "existing-bucket",
		endpoint:   server.endpoint(),
		region:     "us-east-1",
		secure:     false,
		accessKey:  "key",
		secretKey:  "secret",
	}

	err := ensureBucketExists(context.Background(), cfg)
	require.NoError(t, err)

	log := server.requestLog()
	require.Len(t, log, 1)
	assert.Equal(t, "HEAD:existing-bucket", log[0])
}

func TestLoadAWSConfig_EmptyCredentials(t *testing.T) {
	cfg := &blobStorageConfig{
		region:    "us-west-2",
		accessKey: "",
		secretKey: "",
	}

	awsCfg, err := loadAWSConfig(context.Background(), cfg)
	require.NoError(t, err)
	assert.Equal(t, "us-west-2", awsCfg.Region)
	assert.Equal(t, awsv2.RequestChecksumCalculationWhenRequired, awsCfg.RequestChecksumCalculation)
	require.Equal(t, awsv2.ResponseChecksumValidationWhenRequired, awsCfg.ResponseChecksumValidation)
}

func TestResolveObjectStoreRegion(t *testing.T) {
	t.Run("configured region takes precedence", func(t *testing.T) {
		t.Setenv("AWS_REGION", "ap-southeast-1")
		t.Setenv("AWS_DEFAULT_REGION", "us-west-2")
		assert.Equal(t, "eu-central-1", resolveObjectStoreRegion("eu-central-1"))
	})

	t.Run("AWS_REGION is used when object store region is absent", func(t *testing.T) {
		t.Setenv("AWS_REGION", "ap-southeast-1")
		t.Setenv("AWS_DEFAULT_REGION", "us-west-2")
		assert.Equal(t, "ap-southeast-1", resolveObjectStoreRegion(""))
	})

	t.Run("AWS_DEFAULT_REGION is used when AWS_REGION is absent", func(t *testing.T) {
		t.Setenv("AWS_REGION", "")
		t.Setenv("AWS_DEFAULT_REGION", "us-west-2")
		assert.Equal(t, "us-west-2", resolveObjectStoreRegion(""))
	})

	t.Run("us-east-1 remains the final fallback", func(t *testing.T) {
		t.Setenv("AWS_REGION", "")
		t.Setenv("AWS_DEFAULT_REGION", "")
		assert.Equal(t, "us-east-1", resolveObjectStoreRegion(""))
	})
}

func TestLoadAWSConfig_WithCredentials(t *testing.T) {
	cfg := &blobStorageConfig{
		region:    "us-east-1",
		accessKey: "test-key",
		secretKey: "test-secret",
	}

	awsCfg, err := loadAWSConfig(context.Background(), cfg)
	require.NoError(t, err)
	assert.Equal(t, "us-east-1", awsCfg.Region)
	assert.Equal(t, awsv2.RequestChecksumCalculationWhenRequired, awsCfg.RequestChecksumCalculation)
	require.Equal(t, awsv2.ResponseChecksumValidationWhenRequired, awsCfg.ResponseChecksumValidation)

	creds, err := awsCfg.Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "test-key", creds.AccessKeyID)
	assert.Equal(t, "test-secret", creds.SecretAccessKey)
}

func TestAutoMigrateSucceeds(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))

	sqlDB, err := db.DB()
	require.NoError(t, err)

	assertColumnExists := func(table, column string) {
		t.Helper()
		rows, err := sqlDB.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()

		var found bool
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull int
			var dfltValue *string
			var pk int
			require.NoError(t, rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk))
			if name == column {
				found = true
				break
			}
		}
		require.True(t, found, "expected column %q on table %q after autoMigrate", column, table)
	}

	// Spot-check one column per table as a smoke test.
	// We don't verify every column. The goal is to confirm
	// that all models in AllModels() are migrated.
	assertColumnExists("db_statuses", "HaveSamplesLoaded")
	assertColumnExists("default_experiments", "DefaultExperimentId")
	assertColumnExists("experiments", "Name")
	assertColumnExists("pipelines", "UUID")
	assertColumnExists("pipeline_versions", "UUID")
	assertColumnExists("jobs", "PluginsInput")
	assertColumnExists("run_details", "PluginsInput")
	assertColumnExists("run_details", "PluginsOutput")
	assertColumnExists("run_metrics", "RunUUID")
	assertColumnExists("tasks", "RunUUID")
	assertColumnExists("resource_references", "ResourceUUID")
}

// insertLegacyRunWithPipelineRef writes a run the way v1 did, with the pipeline
// recorded only as a resource reference.
func insertLegacyRunWithPipelineRef(t *testing.T, db *gorm.DB, runID, pipelineID string) {
	t.Helper()
	require.NoError(t, db.Create(&model.Run{
		UUID:         runID,
		DisplayName:  runID,
		K8SName:      runID,
		Description:  "",
		Namespace:    "ns",
		ExperimentId: "exp-1",
		StorageState: model.StorageStateAvailable,
	}).Error)
	require.NoError(t, db.Create(&model.ResourceReference{
		ResourceUUID:  runID,
		ResourceType:  model.RunResourceType,
		ReferenceUUID: pipelineID,
		ReferenceName: pipelineID,
		ReferenceType: model.PipelineResourceType,
		Relationship:  model.OwnerRelationship,
		Payload:       "",
	}).Error)
	require.NoError(t, db.Create(&model.ResourceReference{
		ResourceUUID:  runID,
		ResourceType:  model.RunResourceType,
		ReferenceUUID: pipelineID + "-v1",
		ReferenceName: pipelineID + "-v1",
		ReferenceType: model.PipelineVersionResourceType,
		Relationship:  model.OwnerRelationship,
		Payload:       "",
	}).Error)
}

// insertVersionOnlyRun writes a run whose only pipeline link is a
// PipelineVersion reference, with no direct run to pipeline reference.
func insertVersionOnlyRun(t *testing.T, db *gorm.DB, runID, versionID, parentPipelineID string) {
	t.Helper()
	require.NoError(t, db.Create(&model.Run{
		UUID:         runID,
		DisplayName:  runID,
		K8SName:      runID,
		Namespace:    "ns",
		ExperimentId: "exp-1",
		StorageState: model.StorageStateAvailable,
	}).Error)
	require.NoError(t, db.Create(&model.Pipeline{
		UUID:        parentPipelineID,
		Name:        parentPipelineID,
		DisplayName: parentPipelineID,
		Description: "",
		Status:      model.PipelineReady,
		Namespace:   "ns",
	}).Error)
	require.NoError(t, db.Create(&model.PipelineVersion{
		UUID:         versionID,
		Name:         versionID,
		DisplayName:  versionID,
		PipelineId:   parentPipelineID,
		Status:       model.PipelineVersionReady,
		PipelineSpec: "spec",
	}).Error)
	require.NoError(t, db.Create(&model.ResourceReference{
		ResourceUUID:  runID,
		ResourceType:  model.RunResourceType,
		ReferenceUUID: versionID,
		ReferenceName: versionID,
		ReferenceType: model.PipelineVersionResourceType,
		Relationship:  model.CreatorRelationship,
	}).Error)
}

func storedRunColumn(t *testing.T, db *gorm.DB, column, runID string) string {
	t.Helper()
	var got string
	require.NoError(t, db.Raw(
		`SELECT "`+column+`" FROM run_details WHERE "UUID" = ?`, runID,
	).Scan(&got).Error)
	return got
}

func TestBackfillPipelineRefsToRunTable(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))

	insertLegacyRunWithPipelineRef(t, db, "run-legacy", "pipeline-legacy")

	require.NoError(t, db.Create(&model.Run{
		UUID:         "run-no-ref",
		DisplayName:  "run-no-ref",
		K8SName:      "run-no-ref",
		Namespace:    "ns",
		ExperimentId: "exp-1",
		StorageState: model.StorageStateAvailable,
	}).Error)

	require.NoError(t, db.Create(&model.Run{
		UUID:         "run-modern",
		DisplayName:  "run-modern",
		K8SName:      "run-modern",
		Namespace:    "ns",
		ExperimentId: "exp-1",
		StorageState: model.StorageStateAvailable,
		PipelineSpec: model.PipelineSpec{PipelineId: "pipeline-current"},
	}).Error)
	require.NoError(t, db.Create(&model.ResourceReference{
		ResourceUUID:  "run-modern",
		ResourceType:  model.RunResourceType,
		ReferenceUUID: "pipeline-stale",
		ReferenceName: "pipeline-stale",
		ReferenceType: model.PipelineResourceType,
		Relationship:  model.OwnerRelationship,
	}).Error)

	require.NoError(t, backfillPipelineRefsToRunTable(db, dialect.NewDBDialect("sqlite")))

	assert.Equal(t, "pipeline-legacy", storedRunColumn(t, db, "PipelineId", "run-legacy"),
		"reference-only run must have its pipeline ID backfilled into the column the filter reads")
	assert.Equal(t, "", storedRunColumn(t, db, "PipelineId", "run-no-ref"),
		"run without a pipeline reference must be left empty, not nulled by a subquery that matched nothing")
	assert.Equal(t, "pipeline-current", storedRunColumn(t, db, "PipelineId", "run-modern"),
		"run that already stores a pipeline ID must not be overwritten by a stale reference")
	assert.Equal(t, "pipeline-legacy-v1", storedRunColumn(t, db, "PipelineVersionId", "run-legacy"),
		"pipeline-version reference must be backfilled alongside the pipeline reference")
}

func TestBackfillPipelineRefsToRunTable_Idempotent(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))
	insertLegacyRunWithPipelineRef(t, db, "run-legacy", "pipeline-legacy")

	dbDialect := dialect.NewDBDialect("sqlite")
	require.NoError(t, backfillPipelineRefsToRunTable(db, dbDialect))
	require.NoError(t, backfillPipelineRefsToRunTable(db, dbDialect))

	assert.Equal(t, "pipeline-legacy", storedRunColumn(t, db, "PipelineId", "run-legacy"))
}

func TestBackfillRefColumnSQL_QuotesPerDialect(t *testing.T) {
	tests := []struct {
		dialect string
		quoted  string
	}{
		{"mysql", "`PipelineId`"},
		{"pgx", `"PipelineId"`},
		{"sqlite", `"PipelineId"`},
	}
	for _, tt := range tests {
		t.Run(tt.dialect, func(t *testing.T) {
			sql := backfillRefColumnSQL(dialect.NewDBDialect(tt.dialect), "run_details", "PipelineId", model.PipelineResourceType).updateSQL

			assert.Contains(t, sql, tt.quoted)

			// PipelineResourceType is lower-case unlike the other resource types;
			// matching 'Pipeline' would silently backfill nothing.
			assert.Contains(t, sql, "= 'pipeline'")
			assert.Contains(t, sql, "= 'Run'")

			pvSQL := backfillRefColumnSQL(dialect.NewDBDialect(tt.dialect), "run_details", "PipelineVersionId", model.PipelineVersionResourceType).updateSQL
			assert.Contains(t, pvSQL, "= 'PipelineVersion'")
		})
	}
}

func TestBackfillPipelineRefs_VersionOnlyReference(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))
	insertVersionOnlyRun(t, db, "run-version-only", "pv-1", "pipeline-parent")

	require.NoError(t, backfillPipelineRefsToRunTable(db, dialect.NewDBDialect("sqlite")))

	assert.Equal(t, "pipeline-parent", storedRunColumn(t, db, "PipelineId", "run-version-only"),
		"a run linked only through a pipeline version must resolve its parent pipeline, "+
			"otherwise pipeline_id EQUALS parent omits it and NOT_EQUALS parent returns it")
	assert.Equal(t, "pv-1", storedRunColumn(t, db, "PipelineVersionId", "run-version-only"))
}

func TestBackfillPipelineRefs_DirectReferenceWinsOverVersionParent(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))
	insertVersionOnlyRun(t, db, "run-both", "pv-2", "pipeline-parent")
	require.NoError(t, db.Create(&model.ResourceReference{
		ResourceUUID:  "run-both",
		ResourceType:  model.RunResourceType,
		ReferenceUUID: "pipeline-direct",
		ReferenceName: "pipeline-direct",
		ReferenceType: model.PipelineResourceType,
		Relationship:  model.OwnerRelationship,
	}).Error)

	require.NoError(t, backfillPipelineRefsToRunTable(db, dialect.NewDBDialect("sqlite")))

	assert.Equal(t, "pipeline-direct", storedRunColumn(t, db, "PipelineId", "run-both"),
		"a direct pipeline reference must take precedence over the version's parent")
}

func TestBackfillPipelineRefs_RunsOnceThenSkips(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))
	dbDialect := dialect.NewDBDialect("sqlite")

	// On large installations with no legacy references, even a zero-row
	// locking UPDATE can stall live traffic. Only the marker should be written.
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("test:reject-target-update", func(tx *gorm.DB) {
		if strings.HasPrefix(strings.TrimSpace(tx.Statement.SQL.String()), "UPDATE ") {
			tx.AddError(errors.New("unexpected UPDATE with no candidates"))
		}
	}))
	require.NoError(t, backfillPipelineRefsToRunTable(db, dbDialect))

	applied, err := migrationApplied(db, backfillPipelineRefsMigration)
	require.NoError(t, err)
	assert.True(t, applied, "a completed backfill must be recorded so replicas do not rerun it")

	// A row inserted after the migration is recorded must be left alone: the
	// gate has to skip the scan entirely rather than run a zero-row UPDATE.
	insertLegacyRunWithPipelineRef(t, db, "run-after", "pipeline-after")
	require.NoError(t, backfillPipelineRefsToRunTable(db, dbDialect))
	assert.Equal(t, "", storedRunColumn(t, db, "PipelineId", "run-after"),
		"the second call must skip without touching run_details")
}

func TestClaimMigration_OnlyOneCallerWins(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))

	won, err := claimMigration(db, "m1")
	require.NoError(t, err)
	assert.True(t, won, "the first caller must win the claim and run the backfill")

	won, err = claimMigration(db, "m1")
	require.NoError(t, err)
	assert.False(t, won, "a replica that loses the claim must skip rather than rerun the scan")

	var count int64
	require.NoError(t, db.Model(&model.MigrationStatus{}).Where(map[string]any{"Name": "m1"}).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// getTestMySQL creates a MySQL database for the test and drops it afterwards.
// It skips the test unless KFP_MIGRATION_MYSQL_TEST_DSN names a MySQL server.
func getTestMySQL(t *testing.T) *gorm.DB {
	t.Helper()
	serverDSN := os.Getenv("KFP_MIGRATION_MYSQL_TEST_DSN")
	if serverDSN == "" {
		t.Skip("set KFP_MIGRATION_MYSQL_TEST_DSN to run against MySQL")
	}
	return newTestMySQL(t, serverDSN)
}

func newTestMySQL(t *testing.T, serverDSN string) *gorm.DB {
	t.Helper()
	mysqlConfig, parseError := mysqlStd.ParseDSN(serverDSN)
	require.NoError(t, parseError)
	mysqlConfig.DBName = ""
	server, openError := sql.Open("mysql", mysqlConfig.FormatDSN())
	require.NoError(t, openError)
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	quote := dialect.NewDBDialect("mysql").QuoteIdentifier
	databaseName := fmt.Sprintf("kfp_migration_test_%d", time.Now().UnixNano())
	_, createError := server.Exec("CREATE DATABASE " + quote(databaseName))
	require.NoError(t, createError)
	t.Cleanup(func() {
		_, dropError := server.Exec("DROP DATABASE " + quote(databaseName))
		require.NoError(t, dropError)
	})

	mysqlConfig.DBName = databaseName
	// initDBDriver connects with ClientFoundRows.
	mysqlConfig.ClientFoundRows = true
	db, gormError := gorm.Open(mysql.Open(mysqlConfig.FormatDSN()), &gorm.Config{})
	require.NoError(t, gormError)
	t.Cleanup(func() {
		connectionPool, poolError := db.DB()
		require.NoError(t, poolError)
		require.NoError(t, connectionPool.Close())
	})
	return db
}

// TestClaimMigration_MySQLClientFoundRows needs a MySQL server: the SQLite
// tests cannot catch a claim that trusts the affected-row count, because only
// MySQL with ClientFoundRows reports a matched row for a duplicate insert.
func TestClaimMigration_MySQLClientFoundRows(t *testing.T) {
	db := getTestMySQL(t)
	require.NoError(t, db.AutoMigrate(&model.MigrationStatus{}))

	won, claimError := claimMigration(db, "m1")
	require.NoError(t, claimError)
	assert.True(t, won)

	won, claimError = claimMigration(db, "m1")
	require.NoError(t, claimError)
	assert.False(t, won, "with ClientFoundRows a duplicate reports one matched row; the loser must still skip")
}

func TestBackfillExperimentIDToRunTable_MySQL(t *testing.T) {
	db := getTestMySQL(t)
	require.NoError(t, db.AutoMigrate(&model.Run{}, &model.ResourceReference{}))
	for _, run := range []struct{ runID, experimentID string }{
		{"run-legacy", ""},
		{"run-current", "experiment-current"},
		{"run-unreferenced", ""},
	} {
		require.NoError(t, db.Create(&model.Run{
			UUID: run.runID, DisplayName: run.runID, K8SName: run.runID, Namespace: "ns",
			ExperimentId: run.experimentID, StorageState: model.StorageStateAvailable,
		}).Error)
	}
	for _, runID := range []string{"run-legacy", "run-current"} {
		require.NoError(t, db.Create(&model.ResourceReference{
			ResourceUUID: runID, ResourceType: model.RunResourceType,
			ReferenceUUID: "experiment-legacy", ReferenceType: model.ExperimentResourceType,
			Relationship: model.OwnerRelationship,
		}).Error)
	}

	require.NoError(t, backfillExperimentIDToRunTable(db, dialect.NewDBDialect("mysql")))

	assert.Equal(t, "experiment-legacy", storedRunExperimentID(t, db, "run-legacy"),
		"a legacy run must take its experiment from its resource reference")
	assert.Equal(t, "experiment-current", storedRunExperimentID(t, db, "run-current"))
	assert.Equal(t, "", storedRunExperimentID(t, db, "run-unreferenced"))
}

func storedRunExperimentID(t *testing.T, db *gorm.DB, runID string) string {
	t.Helper()
	var run model.Run
	require.NoError(t, db.Where(map[string]any{"UUID": runID}).First(&run).Error)
	return run.ExperimentId
}

func TestBackfillPipelineRefs_VersionIdColumnWithoutReference(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))
	require.NoError(t, db.Create(&model.Pipeline{
		UUID: "pipe-parent", Name: "pp", DisplayName: "pp",
		Description: "", Status: model.PipelineReady, Namespace: "ns",
	}).Error)
	require.NoError(t, db.Create(&model.PipelineVersion{
		UUID: "pv-col", Name: "pvcol", DisplayName: "pvcol", PipelineId: "pipe-parent",
		Status: model.PipelineVersionReady, PipelineSpec: "s",
	}).Error)
	require.NoError(t, db.Create(&model.Run{
		UUID: "run-col", DisplayName: "run-col", K8SName: "run-col", Namespace: "ns",
		ExperimentId: "exp-1", StorageState: model.StorageStateAvailable,
		PipelineSpec: model.PipelineSpec{PipelineVersionId: "pv-col"},
	}).Error)

	require.NoError(t, backfillPipelineRefsToRunTable(db, dialect.NewDBDialect("sqlite")))

	assert.Equal(t, "pipe-parent", storedRunColumn(t, db, "PipelineId", "run-col"),
		"a run that stores only a version id must still resolve its parent pipeline")
}

func storedJobColumn(t *testing.T, db *gorm.DB, column, jobID string) string {
	t.Helper()
	var got string
	require.NoError(t, db.Raw(
		`SELECT "`+column+`" FROM jobs WHERE "UUID" = ?`, jobID,
	).Scan(&got).Error)
	return got
}

func TestBackfillPipelineRefs_LegacyJobs(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))
	require.NoError(t, db.Create(&model.Pipeline{
		UUID: "pipe-parent", Name: "pp", DisplayName: "pp",
		Status: model.PipelineReady, Namespace: "ns",
	}).Error)
	require.NoError(t, db.Create(&model.PipelineVersion{
		UUID: "pv-job", Name: "pvjob", DisplayName: "pvjob", PipelineId: "pipe-parent",
		Status: model.PipelineVersionReady, PipelineSpec: "s",
	}).Error)

	require.NoError(t, db.Create(&model.Job{
		UUID: "job-ref", DisplayName: "job-ref", K8SName: "job-ref",
		Namespace: "ns", Enabled: true,
	}).Error)
	require.NoError(t, db.Create(&model.ResourceReference{
		ResourceUUID: "job-ref", ResourceType: model.JobResourceType,
		ReferenceUUID: "pipe-direct", ReferenceName: "pipe-direct",
		ReferenceType: model.PipelineResourceType, Relationship: model.CreatorRelationship,
	}).Error)

	require.NoError(t, db.Create(&model.Job{
		UUID: "job-vonly", DisplayName: "job-vonly", K8SName: "job-vonly",
		Namespace: "ns", Enabled: true,
		PipelineSpec: model.PipelineSpec{PipelineVersionId: "pv-job"},
	}).Error)

	require.NoError(t, backfillPipelineRefsToRunTable(db, dialect.NewDBDialect("sqlite")))

	assert.Equal(t, "pipe-direct", storedJobColumn(t, db, "PipelineId", "job-ref"),
		"a job linked by resource reference must be repaired like a run")
	assert.Equal(t, "pipe-parent", storedJobColumn(t, db, "PipelineId", "job-vonly"),
		"a job linked only through a pipeline version must resolve its parent, "+
			"otherwise every run it later creates inherits an empty pipeline id")
}

func TestBackfillRefColumnSQL_JobsUseJobResourceType(t *testing.T) {
	// Job references use ResourceType 'Job'; matching 'Run' would backfill nothing.
	sql := backfillRefColumnSQL(dialect.NewDBDialect("sqlite"), "jobs", "PipelineId", model.PipelineResourceType).updateSQL
	assert.Contains(t, sql, "= 'Job'")
	assert.Contains(t, sql, "UPDATE jobs")
	assert.NotContains(t, sql, "= 'Run'")
}

func TestExpressionIndexStatements_UseConcurrently(t *testing.T) {
	d := dialect.NewDBDialect("pgx")

	tests := []struct {
		spec       expressionIndexSpec
		wantCreate string
		wantDrop   string
	}{
		{
			spec:       expressionIndexSpec{name: "idx_experiments_lower_name", table: "experiments", column: "Name"},
			wantCreate: `CREATE INDEX CONCURRENTLY IF NOT EXISTS "idx_experiments_lower_name" ON "experiments" (LOWER("Name"))`,
			wantDrop:   `DROP INDEX CONCURRENTLY IF EXISTS "idx_experiments_lower_name"`,
		},
		{
			spec:       expressionIndexSpec{name: "idx_pipelines_lower_name", table: "pipelines", column: "Name"},
			wantCreate: `CREATE INDEX CONCURRENTLY IF NOT EXISTS "idx_pipelines_lower_name" ON "pipelines" (LOWER("Name"))`,
			wantDrop:   `DROP INDEX CONCURRENTLY IF EXISTS "idx_pipelines_lower_name"`,
		},
		{
			spec:       expressionIndexSpec{name: "idx_pipeline_versions_lower_name", table: "pipeline_versions", column: "Name"},
			wantCreate: `CREATE INDEX CONCURRENTLY IF NOT EXISTS "idx_pipeline_versions_lower_name" ON "pipeline_versions" (LOWER("Name"))`,
			wantDrop:   `DROP INDEX CONCURRENTLY IF EXISTS "idx_pipeline_versions_lower_name"`,
		},
		{
			spec:       expressionIndexSpec{name: "idx_experiments_lower_name_namespace_uniq", table: "experiments", column: "Name", scopeColumn: "Namespace", unique: true},
			wantCreate: `CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS "idx_experiments_lower_name_namespace_uniq" ON "experiments" (LOWER("Name"), "Namespace")`,
			wantDrop:   `DROP INDEX CONCURRENTLY IF EXISTS "idx_experiments_lower_name_namespace_uniq"`,
		},
		{
			spec:       expressionIndexSpec{name: "idx_pipelines_lower_name_namespace_uniq", table: "pipelines", column: "Name", scopeColumn: "Namespace", unique: true},
			wantCreate: `CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS "idx_pipelines_lower_name_namespace_uniq" ON "pipelines" (LOWER("Name"), "Namespace")`,
			wantDrop:   `DROP INDEX CONCURRENTLY IF EXISTS "idx_pipelines_lower_name_namespace_uniq"`,
		},
		{
			spec:       expressionIndexSpec{name: "idx_pipeline_versions_lower_name_pipelineid_uniq", table: "pipeline_versions", column: "Name", scopeColumn: "PipelineId", unique: true},
			wantCreate: `CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS "idx_pipeline_versions_lower_name_pipelineid_uniq" ON "pipeline_versions" (LOWER("Name"), "PipelineId")`,
			wantDrop:   `DROP INDEX CONCURRENTLY IF EXISTS "idx_pipeline_versions_lower_name_pipelineid_uniq"`,
		},
	}

	for _, tc := range tests {
		assert.Equal(t, tc.wantCreate, expressionIndexCreateStmt(d, tc.spec))
		assert.Equal(t, tc.wantDrop, expressionIndexDropStmt(d, tc.spec))
	}

	// Guards the exact regression this test exists for: a plain CREATE/DROP
	// INDEX (without CONCURRENTLY) takes a SHARE lock that blocks writes for
	// the duration of the index build.
	for _, spec := range expressionIndexes {
		assert.Contains(t, expressionIndexCreateStmt(d, spec), "CONCURRENTLY")
		assert.Contains(t, expressionIndexDropStmt(d, spec), "CONCURRENTLY")
	}
}

func TestCreateExpressionIndexes_MySQLNoop(t *testing.T) {
	// The handle has no tables: any statement would fail.
	db := getTestSQLite(t)
	assert.NotPanics(t, func() {
		createExpressionIndexes(db, dialect.NewDBDialect("mysql"))
	})
}

func TestExpressionIndexCreateStmt_SQLiteOmitsConcurrently(t *testing.T) {
	d := dialect.NewDBDialect("sqlite")
	assert.Equal(t,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_experiments_lower_name_namespace_uniq" ON "experiments" (LOWER("Name"), "Namespace")`,
		expressionIndexCreateStmt(d, expressionIndexes[3]))
}

func TestBackfillPipelineRefs_RestartsAfterPartialCommit(t *testing.T) {
	db := getTestSQLite(t)
	require.NoError(t, autoMigrate(db))
	insertBackfillCandidates(t, db, pipelineRefBatchSize+1)
	interrupted := errors.New("interrupted second batch")
	updates := 0
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("test:interrupt", func(tx *gorm.DB) {
		if isRunBackfillWrite(tx) {
			updates++
			if updates == 2 {
				tx.AddError(interrupted)
			}
		}
	}))
	d := dialect.NewDBDialect("sqlite")
	require.ErrorIs(t, backfillPipelineRefsToRunTable(db, d), interrupted)
	countRepaired := func() int64 {
		var count int64
		require.NoError(t, db.Model(&model.Run{}).Where(map[string]any{"PipelineId": "pipeline"}).Count(&count).Error)
		return count
	}
	require.EqualValues(t, pipelineRefBatchSize, countRepaired())
	applied, err := migrationApplied(db, backfillPipelineRefsMigration)
	require.NoError(t, err)
	require.False(t, applied)
	require.NoError(t, backfillPipelineRefsToRunTable(db, d))
	require.EqualValues(t, pipelineRefBatchSize+1, countRepaired())
	applied, err = migrationApplied(db, backfillPipelineRefsMigration)
	require.NoError(t, err)
	require.True(t, applied)
}

func TestLogClientParameters(t *testing.T) {
	setConfig(t, map[string]interface{}{clientQPS: 12, clientBurst: 25})
	defaults := kubernetesClientParameters()
	check := func(prefix string, qps float64, burst int) {
		t.Helper()
		got, err := logClientParameters(prefix, defaults)
		require.NoError(t, err)
		assert.Equal(t, util.ClientParameters{QPS: qps, Burst: burst}, got)
	}
	check("KFP_LOG_POD_CLIENT", 12, 25)
	check("KFP_LOG_SAR_CLIENT", 12, 25)

	setConfig(t, map[string]interface{}{
		"KFP_LOG_POD_CLIENT_QPS":   "30.5",
		"KFP_LOG_SAR_CLIENT_BURST": "40",
	})
	check("KFP_LOG_POD_CLIENT", 30.5, 25)
	check("KFP_LOG_SAR_CLIENT", 12, 40)

	setConfig(t, map[string]interface{}{
		"KFP_LOG_POD_CLIENT_BURST": 32,
		"KFP_LOG_SAR_CLIENT_QPS":   20,
	})
	check("KFP_LOG_POD_CLIENT", 30.5, 32)
	check("KFP_LOG_SAR_CLIENT", 20, 40)
	assert.Equal(t, defaults, kubernetesClientParameters())
}

func TestLogClientParametersInvalid(t *testing.T) {
	for suffix, values := range map[string][]string{
		"QPS":   {"", "bad", "0", "-1", "NaN", "Inf", "1e50", "1e-60"},
		"BURST": {"", "bad", "0", "-1", "1.5"},
	} {
		for _, value := range values {
			key := "KFP_LOG_POD_CLIENT_" + suffix
			t.Run(key+"="+value, func(t *testing.T) {
				setConfig(t, map[string]interface{}{key: value})
				_, err := logClientParameters("KFP_LOG_POD_CLIENT", kubernetesClientParameters())
				require.ErrorContains(t, err, key)
			})
		}
	}
}
