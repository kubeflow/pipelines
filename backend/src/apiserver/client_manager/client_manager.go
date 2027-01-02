// Copyright 2018-2023 The Kubeflow Authors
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
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awsv2cfg "github.com/aws/aws-sdk-go-v2/config"
	awsv2creds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/cenkalti/backoff"
	mysqlStd "github.com/go-sql-driver/mysql"
	"github.com/golang/glog"
	"github.com/google/uuid"
	pgxStd "github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/kubeflow/pipelines/backend/src/apiserver/archive"
	"github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	commonsql "github.com/kubeflow/pipelines/backend/src/apiserver/common/sql"
	sqldrv "github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/apiserver/transfer"
	"github.com/kubeflow/pipelines/backend/src/apiserver/validation"
	"github.com/kubeflow/pipelines/backend/src/common/dbcreds"
	"github.com/kubeflow/pipelines/backend/src/common/s3bucket"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	k8sapi "github.com/kubeflow/pipelines/backend/src/crd/kubernetes/v2beta1"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/spf13/viper"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"gocloud.dev/blob"
	_ "gocloud.dev/blob/gcsblob"
)

const (
	mysqlServiceHost       = "DBConfig.MySQLConfig.Host"
	mysqlServicePort       = "DBConfig.MySQLConfig.Port"
	mysqlUser              = "DBConfig.MySQLConfig.User"
	mysqlPassword          = "DBConfig.MySQLConfig.Password"
	mysqlDBName            = "DBConfig.MySQLConfig.DBName"
	mysqlGroupConcatMaxLen = "DBConfig.MySQLConfig.GroupConcatMaxLen"
	mysqlExtraParams       = "DBConfig.MySQLConfig.ExtraParams"

	postgresHost        = "DBConfig.PostgreSQLConfig.Host"
	postgresPort        = "DBConfig.PostgreSQLConfig.Port"
	postgresUser        = "DBConfig.PostgreSQLConfig.User"
	postgresPassword    = "DBConfig.PostgreSQLConfig.Password"
	postgresDBName      = "DBConfig.PostgreSQLConfig.DBName"
	postgresExtraParams = "DBConfig.PostgreSQLConfig.ExtraParams"

	archiveLogFileName   = "ARCHIVE_CONFIG_LOG_FILE_NAME"
	archiveLogPathPrefix = "ARCHIVE_CONFIG_LOG_PATH_PREFIX"
	dbConMaxLifeTime     = "DBConfig.ConMaxLifeTime"

	initConnectionTimeout = "InitConnectionTimeout"

	clientQPS   = "ClientQPS"
	clientBurst = "ClientBurst"
)

var scheme *runtime.Scheme

func init() {
	scheme = runtime.NewScheme()

	err := k8sapi.AddToScheme(scheme)
	if err != nil {
		// Panic is okay here because it means there's a code issue and so the package shouldn't initialize.
		panic(fmt.Sprintf("Failed to initialize the Kubernetes API scheme: %v", err))
	}
}

// Ensure that ClientManager implements the resource.ClientManagerInterface interface.
var _ resource.ClientManagerInterface = &ClientManager{}

// ClientManager Container for all service clients.
type ClientManager struct {
	db                        *sql.DB
	backfillDB                *gorm.DB
	runtimeStore              *storage.RuntimeStore
	dbDialect                 sqldrv.DBDialect
	experimentStore           storage.ExperimentStoreInterface
	pipelineStore             storage.PipelineStoreInterface
	jobStore                  storage.JobStoreInterface
	runStore                  storage.RunStoreInterface
	taskStore                 storage.TaskStoreInterface
	artifactStore             storage.ArtifactStoreInterface
	artifactTaskStore         storage.ArtifactTaskStoreInterface
	resourceReferenceStore    storage.ResourceReferenceStoreInterface
	dBStatusStore             storage.DBStatusStoreInterface
	defaultExperimentStore    storage.DefaultExperimentStoreInterface
	objectStore               storage.ObjectStore
	execClient                util.ExecutionClient
	swfClient                 client.SwfClientInterface
	k8sCoreClient             client.KubernetesCoreInterface
	subjectAccessReviewClient client.SubjectAccessReviewInterface
	tokenReviewClient         client.TokenReviewInterface
	logArchive                archive.LogArchiveInterface
	time                      util.TimeInterface
	uuid                      util.UUIDGeneratorInterface
	authenticators            []auth.Authenticator
	artifactAuthenticators    []auth.Authenticator
	controllerClient          ctrlclient.Client
	controllerClientNoCache   ctrlclient.Client
	gcIndexChecker            func() bool
}

// Options to pass to Client Manager initialization
type Options struct {
	UsePipelineKubernetesStorage bool
	GlobalKubernetesWebhookMode  bool
	Context                      context.Context
	WaitGroup                    *sync.WaitGroup
}

// GarbageCollectorIndexChecker returns a function that re-validates the GC
// lifecycle index against the database catalog. The GC loop calls it on every
// collection tick, so an operator can apply (or roll back) the index
// migration without restarting the API server.
func (c *ClientManager) GarbageCollectorIndexChecker() func() bool {
	return c.gcIndexChecker
}

func (c *ClientManager) TaskStore() storage.TaskStoreInterface {
	return c.taskStore
}

func (c *ClientManager) ControllerClient(cacheEnabled bool) ctrlclient.Client {
	if cacheEnabled {
		return c.controllerClient
	}

	return c.controllerClientNoCache
}

func (c *ClientManager) ExperimentStore() storage.ExperimentStoreInterface {
	return c.experimentStore
}

func (c *ClientManager) PipelineStore() storage.PipelineStoreInterface {
	return c.pipelineStore
}

func (c *ClientManager) JobStore() storage.JobStoreInterface {
	return c.jobStore
}

func (c *ClientManager) RunStore() storage.RunStoreInterface {
	return c.runStore
}

func (c *ClientManager) ArtifactStore() storage.ArtifactStoreInterface {
	return c.artifactStore
}

func (c *ClientManager) ArtifactTaskStore() storage.ArtifactTaskStoreInterface {
	return c.artifactTaskStore
}

func (c *ClientManager) ResourceReferenceStore() storage.ResourceReferenceStoreInterface {
	return c.resourceReferenceStore
}

func (c *ClientManager) DBStatusStore() storage.DBStatusStoreInterface {
	return c.dBStatusStore
}

func (c *ClientManager) DefaultExperimentStore() storage.DefaultExperimentStoreInterface {
	return c.defaultExperimentStore
}

// RuntimeStore returns the coordination state of the KFP runtime. Its tables
// may not exist; see RuntimeStore.HasTables.
func (c *ClientManager) RuntimeStore() *storage.RuntimeStore {
	return c.runtimeStore
}

func (c *ClientManager) ObjectStore() storage.ObjectStore {
	return c.objectStore
}

func (c *ClientManager) ExecClient() util.ExecutionClient {
	return c.execClient
}

func (c *ClientManager) SwfClient() client.SwfClientInterface {
	return c.swfClient
}

func (c *ClientManager) KubernetesCoreClient() client.KubernetesCoreInterface {
	return c.k8sCoreClient
}

func (c *ClientManager) SubjectAccessReviewClient() client.SubjectAccessReviewInterface {
	return c.subjectAccessReviewClient
}

func (c *ClientManager) TokenReviewClient() client.TokenReviewInterface {
	return c.tokenReviewClient
}

func (c *ClientManager) LogArchive() archive.LogArchiveInterface {
	return c.logArchive
}

func (c *ClientManager) Time() util.TimeInterface {
	return c.time
}

func (c *ClientManager) UUID() util.UUIDGeneratorInterface {
	return c.uuid
}

func (c *ClientManager) Authenticators() []auth.Authenticator {
	return c.authenticators
}

// ArtifactAuthenticators keeps artifact TokenReviews off the main API rate limiter.
func (c *ClientManager) ArtifactAuthenticators() []auth.Authenticator {
	return c.artifactAuthenticators
}

func (c *ClientManager) init(options *Options) error {
	// time
	c.time = util.NewRealTime()

	// UUID generator
	c.uuid = util.NewUUIDGenerator()

	var pipelineStoreForRef storage.PipelineStoreInterface

	if err := validateKFPRuntimeOptions(options); err != nil {
		return err
	}

	if options.UsePipelineKubernetesStorage || options.GlobalKubernetesWebhookMode {
		glog.Info("Initializing controller client...")
		restConfig, err := util.GetKubernetesConfig()
		if err != nil {
			return err
		}

		var cacheConfig map[string]cache.Config

		if !common.IsMultiUserMode() && common.GetPodNamespace() != "" && !options.GlobalKubernetesWebhookMode {
			cacheConfig = map[string]cache.Config{common.GetPodNamespace(): {}}
		}

		k8sAPICache, err := cache.New(restConfig,
			cache.Options{
				DefaultNamespaces: cacheConfig,
				Scheme:            scheme,
			},
		)
		if err != nil {
			return err
		}

		options.WaitGroup.Add(1)
		go func() {
			defer options.WaitGroup.Done()

			err := k8sAPICache.Start(options.Context)
			if err != nil {
				panic(fmt.Sprintf("Failed to start the cache to the cluster: %v", err))
			}
		}()

		controllerClient, err := ctrlclient.New(
			restConfig, ctrlclient.Options{Scheme: scheme, Cache: &ctrlclient.CacheOptions{Reader: k8sAPICache}},
		)
		if err != nil {
			return fmt.Errorf("failed to initialize the controller client: %w", err)
		}

		controllerClientNoCache, err := ctrlclient.New(restConfig, ctrlclient.Options{Scheme: scheme})
		if err != nil {
			return fmt.Errorf("failed to initialize the no cache controller client: %w", err)
		}

		glog.Info("Controller client initialized successfully.")

		c.controllerClient = controllerClient
		c.controllerClientNoCache = controllerClientNoCache
		if options.GlobalKubernetesWebhookMode {
			return nil
		}

		c.pipelineStore = storage.NewPipelineStoreKubernetes(controllerClient, controllerClientNoCache)
		pipelineStoreForRef = c.pipelineStore
	}
	glog.Info("Initializing client manager")
	glog.Info("Initializing DB client...")
	db, backfillDB, dbDialect, gcIndexChecker := initDBClient(options.Context, common.GetDurationConfig(initConnectionTimeout))
	db.SetConnMaxLifetime(common.GetDurationConfig(dbConMaxLifeTime))
	c.dbDialect = dbDialect
	glog.Info("DB client initialized successfully")

	c.db = db
	c.backfillDB = backfillDB
	c.gcIndexChecker = gcIndexChecker
	if !options.UsePipelineKubernetesStorage {
		c.pipelineStore = storage.NewPipelineStore(db, c.time, c.uuid, c.dbDialect)
	}
	experimentStore, err := storage.NewExperimentStore(db, c.time, c.uuid, c.dbDialect)
	if err != nil {
		glog.Fatalf("Failed to initialize experiment store: %v", err)
	}
	c.experimentStore = experimentStore
	jobStore := storage.NewJobStore(db, c.time, pipelineStoreForRef, c.dbDialect)
	c.jobStore = jobStore
	if common.IsMultiUserMode() {
		if err := reportRecurringRunMigration(jobStore, glog.Warningf); err != nil {
			glog.Errorf("recurring_run_migration inventory_failed: %v; verify 2.18 SQL adoption as described in docs/operator-guides/upgrade-3.0-schedules.md", err)
		}
	}
	c.taskStore = storage.NewTaskStore(db, c.time, c.uuid, c.dbDialect)
	c.resourceReferenceStore = storage.NewResourceReferenceStore(db, pipelineStoreForRef, c.dbDialect)
	dBStatusStore, err := storage.NewDBStatusStore(db, c.dbDialect)
	if err != nil {
		glog.Fatalf("Failed to initialize DB status store: %v", err)
	}
	c.dBStatusStore = dBStatusStore
	defaultExperimentStore, err := storage.NewDefaultExperimentStore(db, c.dbDialect)
	if err != nil {
		glog.Fatalf("Failed to initialize default experiment store: %v", err)
	}
	c.defaultExperimentStore = defaultExperimentStore

	// The centralized driver adds KFP API requests to register driver-log metadata
	// for every invocation. In multi-user mode, each request also requires Kubernetes
	// authentication and authorization, so client-go's 5 QPS / 10 burst defaults are
	// insufficient for highly parallel workloads.
	clientParams := kubernetesClientParameters()

	// The KFP runtime has no cluster. These clients stay nil; the API rejects
	// operations that need them.
	if !common.UsesKFPRuntime() {
		c.execClient = util.NewExecutionClientOrFatal(util.CurrentExecutionType(), common.GetDurationConfig(initConnectionTimeout), clientParams)

		c.swfClient = client.NewScheduledWorkflowClientOrFatal(common.GetDurationConfig(initConnectionTimeout), clientParams)

		c.k8sCoreClient = client.CreateKubernetesCoreOrFatal(common.GetDurationConfig(initConnectionTimeout), clientParams)
	}

	glog.Info("Initializing Object store client...")
	objectStore, err := initBlobObjectStore(options.Context, common.GetDurationConfig(initConnectionTimeout))
	if err != nil {
		return fmt.Errorf("failed to initialize object store: %w", err)
	}
	c.objectStore = objectStore
	glog.Info("Object store client initialized successfully")

	// On either engine: a database that the KFP runtime has used keeps its
	// safeguards on a server that runs Argo Workflows.
	c.runtimeStore = storage.NewRuntimeStore(backfillDB)
	c.runStore = storage.NewRunStore(db, c.time, c.dbDialect).WithRuntimeTablesIn(c.runtimeStore)
	c.artifactStore = storage.NewArtifactStore(db, c.time, c.uuid, c.dbDialect)
	c.artifactTaskStore = storage.NewArtifactTaskStore(db, c.uuid, c.dbDialect)

	// Log archive
	c.logArchive = initLogArchive()

	if common.IsMultiUserMode() {
		timeout := common.GetDurationConfig(initConnectionTimeout)
		c.subjectAccessReviewClient = client.CreateSubjectAccessReviewClientOrFatal(timeout, clientParams)
		c.tokenReviewClient = client.CreateTokenReviewClientOrFatal(timeout, clientParams)
		c.authenticators = auth.GetAuthenticators(c.tokenReviewClient)
		c.artifactAuthenticators = auth.GetAuthenticators(client.CreateTokenReviewClientOrFatal(timeout, clientParams))
	}
	glog.Infof("Client manager initialized successfully")

	return nil
}

func kubernetesClientParameters() util.ClientParameters {
	return util.ClientParameters{
		QPS:   common.GetFloat64ConfigWithDefault(clientQPS, 10),
		Burst: common.GetIntConfigWithDefault(clientBurst, 20),
	}
}

func logClientParameters(prefix string, defaults util.ClientParameters) (util.ClientParameters, error) {
	qpsKey, burstKey := prefix+"_QPS", prefix+"_BURST"
	if viper.IsSet(qpsKey) {
		// client-go consumes float32. Reject overflow and values that round to zero.
		qps, err := strconv.ParseFloat(strings.TrimSpace(viper.GetString(qpsKey)), 32)
		if err != nil || qps <= 0 || math.IsNaN(qps) || math.IsInf(qps, 0) {
			return util.ClientParameters{}, fmt.Errorf("%s must be a positive finite number", qpsKey)
		}
		defaults.QPS = qps
	}
	if viper.IsSet(burstKey) {
		burst, err := strconv.Atoi(strings.TrimSpace(viper.GetString(burstKey)))
		if err != nil || burst <= 0 {
			return util.ClientParameters{}, fmt.Errorf("%s must be a positive integer", burstKey)
		}
		defaults.Burst = burst
	}
	return defaults, nil
}

// LogResourceManager reserves the ordinary API clients for non-log traffic.
func (c *ClientManager) LogResourceManager() *resource.ResourceManager {
	timeout := common.GetDurationConfig(initConnectionTimeout)
	defaults := kubernetesClientParameters()
	podParams, err := logClientParameters("KFP_LOG_POD_CLIENT", defaults)
	if err != nil {
		glog.Fatalf("Invalid log Pod client configuration: %v", err)
	}
	// Stays nil on the KFP runtime, which has no cluster.
	var core client.KubernetesCoreInterface
	if !common.UsesKFPRuntime() {
		core = client.CreateKubernetesCoreOrFatal(timeout, podParams)
	}
	var sar client.SubjectAccessReviewInterface
	var authenticators []auth.Authenticator
	if common.IsMultiUserMode() {
		sarParams, err := logClientParameters("KFP_LOG_SAR_CLIENT", defaults)
		if err != nil {
			glog.Fatalf("Invalid log authorization client configuration: %v", err)
		}
		sar = client.CreateSubjectAccessReviewClientOrFatal(timeout, sarParams)
		authenticators = auth.GetAuthenticators(client.CreateTokenReviewClientOrFatal(timeout, defaults))
	}
	manager := resource.NewLogResourceManager(c, core, sar, authenticators)
	manager.SetLogPoolBudget(c.db.Stats().MaxOpenConnections)
	return manager
}

// validateKFPRuntimeOptions rejects settings that need a cluster before
// migrations run.
func validateKFPRuntimeOptions(options *Options) error {
	if !common.UsesKFPRuntime() {
		return nil
	}
	if common.IsMultiUserMode() {
		return fmt.Errorf("%s=%s does not support multi-user mode; disable multi-user mode or unset %s", common.RuntimeEngine, common.RuntimeEngineKFP, common.RuntimeEngine)
	}
	if options.UsePipelineKubernetesStorage || options.GlobalKubernetesWebhookMode {
		return fmt.Errorf("%s=%s cannot store pipelines in Kubernetes or serve Kubernetes webhooks; use the database pipeline store", common.RuntimeEngine, common.RuntimeEngineKFP)
	}
	return nil
}

func (c *ClientManager) Close() {
	c.db.Close()
}

const garbageCollectorTableName = "run_details"

// garbageCollectorIndexSpec names one index the run GC requires and the exact
// column list it must have.
type garbageCollectorIndexSpec struct {
	name    string
	columns string
}

// garbageCollectorRequiredIndexes are all indexes the run GC needs: the
// lifecycle index drives the archive pass and the legacy delete predicate
// (rows archived before ArchivedAtInSec existed); the archived index drives
// the delete pass's archival-time predicate.
var garbageCollectorRequiredIndexes = []garbageCollectorIndexSpec{
	{name: "idx_run_gc_lifecycle", columns: "StorageState,FinishedAtInSec"},
	{name: "idx_run_gc_archived", columns: "StorageState,ArchivedAtInSec"},
}

type garbageCollectorIndexStatus struct {
	currentSchema string
	tableSchema   string
	tableName     string
	indexName     string
	columns       string
	valid         bool
	ready         bool
	unconditional bool
}

func (status garbageCollectorIndexStatus) isReady(spec garbageCollectorIndexSpec) bool {
	return status.currentSchema != "" &&
		status.tableSchema == status.currentSchema &&
		status.tableName == garbageCollectorTableName &&
		status.indexName == spec.name &&
		status.columns == spec.columns &&
		status.valid && status.ready && status.unconditional
}

// validateGarbageCollectorIndexes only reads database catalog metadata. Index
// preparation runs separately from startup and collection. All required indexes
// must be present and usable before retention can process runs.
func validateGarbageCollectorIndexes(db *gorm.DB, dialect sqldrv.DBDialect) (bool, error) {
	for _, spec := range garbageCollectorRequiredIndexes {
		ready, err := validateGarbageCollectorIndex(db, dialect, spec)
		if err != nil {
			return false, err
		}
		if !ready {
			return false, nil
		}
	}
	return true, nil
}

func validateGarbageCollectorIndex(db *gorm.DB, dialect sqldrv.DBDialect, spec garbageCollectorIndexSpec) (bool, error) {
	var status garbageCollectorIndexStatus
	var row *sql.Row

	switch dialect.Name() {
	case "pgx":
		row = db.Raw(`
			SELECT current_schema(), table_namespace.nspname, table_class.relname,
			       index_class.relname,
			       string_agg(attribute.attname, ',' ORDER BY index_key.ordinality),
			       index_metadata.indisvalid, index_metadata.indisready,
			       bool_and(index_metadata.indpred IS NULL AND access_method.amname = 'btree')
			FROM pg_index AS index_metadata
			JOIN pg_class AS index_class
			  ON index_class.oid = index_metadata.indexrelid
			JOIN pg_class AS table_class
			  ON table_class.oid = index_metadata.indrelid
			JOIN pg_namespace AS table_namespace
			  ON table_namespace.oid = table_class.relnamespace
			JOIN pg_namespace AS index_namespace
			  ON index_namespace.oid = index_class.relnamespace
			JOIN pg_am AS access_method
			  ON access_method.oid = index_class.relam
			CROSS JOIN LATERAL unnest(index_metadata.indkey::smallint[])
			  WITH ORDINALITY AS index_key(attnum, ordinality)
			JOIN pg_attribute AS attribute
			  ON attribute.attrelid = table_class.oid
			 AND attribute.attnum = index_key.attnum
			WHERE table_namespace.nspname = current_schema()
			  AND index_namespace.nspname = table_namespace.nspname
			  AND table_class.relname = ?
			  AND index_class.relname = ?
			  AND index_metadata.indexprs IS NULL
			GROUP BY table_namespace.nspname, table_class.relname, index_class.relname,
			         index_metadata.indisvalid, index_metadata.indisready`, garbageCollectorTableName, spec.name).Row()
	case "mysql":
		var version string
		if err := db.Raw("SELECT VERSION()").Row().Scan(&version); err != nil {
			return false, fmt.Errorf("read retention database version: %w", err)
		}
		visibility := "IS_VISIBLE = 'YES'"
		if strings.Contains(strings.ToLower(version), "mariadb") {
			visibility = "IGNORED = 'NO'"
		}
		row = db.Raw(`
			SELECT DATABASE(), TABLE_SCHEMA, TABLE_NAME, INDEX_NAME,
			       GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX SEPARATOR ','),
			       TRUE, TRUE,
			       SUM(SUB_PART IS NULL AND INDEX_TYPE = 'BTREE' AND `+visibility+`) = COUNT(*)
			FROM information_schema.STATISTICS
			WHERE TABLE_SCHEMA = DATABASE()
			  AND TABLE_NAME = ?
			  AND INDEX_NAME = ?
			GROUP BY TABLE_SCHEMA, TABLE_NAME, INDEX_NAME`, garbageCollectorTableName, spec.name).Row()
	default:
		return false, fmt.Errorf("garbage collector index validation is not supported for dialect %q", dialect.Name())
	}

	err := row.Scan(
		&status.currentSchema,
		&status.tableSchema,
		&status.tableName,
		&status.indexName,
		&status.columns,
		&status.valid,
		&status.ready,
		&status.unconditional,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("query garbage collector index metadata: %w", err)
	}

	return status.isReady(spec), nil
}

func InitDBClient(initConnectionTimeout time.Duration) (*sql.DB, sqldrv.DBDialect, func() bool) {
	pool, _, dbDialect, gcIndexChecker := initDBClient(context.Background(), initConnectionTimeout)
	return pool, dbDialect, gcIndexChecker
}

func initDBClient(ctx context.Context, initConnectionTimeout time.Duration) (*sql.DB, *gorm.DB, sqldrv.DBDialect, func() bool) {
	return initDBClientWithMigration(ctx, initConnectionTimeout, mlmd.CutoverEnabled)
}

func initDBClientWithMigration(ctx context.Context, initConnectionTimeout time.Duration, allowCutover bool) (*sql.DB, *gorm.DB, sqldrv.DBDialect, func() bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Allowed driverName values:
	// 1) To use MySQL, use `mysql`
	// 2) To use PostgreSQL, use `pgx`
	// 3) To use a SQLite file on a single host, use `sqlite`
	driverName := common.GetStringConfig("DBDriverName")

	settings := dbSettings()
	util.TerminateIfError(settings.Validate())
	if warning := settings.IgnoredProviderWarning(); warning != "" {
		glog.Warning(warning)
	}
	if warning := settings.IgnoredTLSWarning(); warning != "" {
		glog.Warning(warning)
	}
	glog.Info(settings.Describe(driverName))

	var dialector gorm.Dialector
	switch {
	case driverName == sqliteDriverName:
		if settings.Enabled {
			glog.Fatalf("The database credential provider is not supported with the %q driver; disable it or use \"mysql\" or \"pgx\"", sqliteDriverName)
		}
		dataSourceName, err := sqliteDataSourceName(common.GetStringConfigWithDefault(sqlitePath, ""))
		util.TerminateIfError(err)
		dialector = sqlite.Open(dataSourceName)
	case settings.Enabled:
		dialector = initDBDriverWithProvider(driverName, settings, initConnectionTimeout)
	default:
		arg := initDBDriver(driverName, initConnectionTimeout)
		switch driverName {
		case "mysql":
			// DefaultStringSize dictates non-indexable string fields map to VARCHAR(255) for backward compatibility with GORM v1.
			dialector = mysql.New(mysql.Config{
				DSN:               arg,
				DefaultStringSize: 255,
			})
		case "pgx":
			dialector = postgres.Open(arg)
		default:
			glog.Fatalf("Unsupported driver %v", driverName)
		}
	}

	// db is safe for concurrent use by multiple goroutines
	// and maintains its own pool of idle connections.
	db, err := gorm.Open(dialector, &gorm.Config{})
	util.TerminateIfError(err)
	dbDialect := sqldrv.NewDBDialect(driverName)

	util.TerminateIfError(migrateDatabaseOnStartup(ctx, db, driverName, dbDialect, allowCutover, common.IsMultiUserMode()))

	// gcIndexChecker re-reads the catalog on demand; the gorm handle shares
	// the connection pool with the returned *sql.DB. The GC loop calls
	// this on every tick, so index migrations take effect without a restart.
	gcIndexChecker := func() bool {
		ready, indexValidationError := validateGarbageCollectorIndexes(db, dbDialect)
		if indexValidationError != nil {
			glog.Errorf("Failed to validate GC lifecycle index: %v", indexValidationError)
			return false
		}
		return ready
	}
	if (common.GetRunsRetentionTime() > 0 || common.GetArchivedRunsRetentionTime() > 0) && !gcIndexChecker() {
		glog.Warning("Run GC paused: idx_run_gc_lifecycle and/or idx_run_gc_archived is missing or incompatible. " +
			"The background index preparer will create missing indexes online; " +
			"GC remains paused until preparation succeeds. See docs/agents/development.md for recovery guidance.")
	}

	newdb, err := db.DB()
	if err != nil {
		glog.Fatalf("Failed to retrieve *sql.DB from gorm.DB. Error: %v", err)
	}
	return newdb, db, dbDialect, gcIndexChecker
}

// Check the upgrade source before any schema or data migration, including
// the native bootstrap and MLMD cutover. A failed check must leave SQL intact.
// The check only reads, so it runs before taking the startup migration lock.
func migrateDatabaseOnStartup(ctx context.Context, db *gorm.DB, driverName string, dbDialect sqldrv.DBDialect, allowCutover, multiUser bool) error {
	if multiUser {
		if err := requireCompletedRecurringRunAdoption(db.WithContext(ctx)); err != nil {
			return err
		}
	}
	if driverName == sqliteDriverName {
		// SQLite databases have no legacy schema, and the lock and the steps
		// under it need a server's session locks and information_schema.
		if err := migrateSQLiteSchema(db); err != nil {
			return err
		}
		return finishStartupMigrations(db, dbDialect)
	}
	connectionPool, err := db.DB()
	if err != nil {
		return err
	}
	return withStartupMigrationLock(db, dbDialect, startupMigrationLockWaitTimeout, func(lockedSession *gorm.DB) error {
		return runStartupMigrations(ctx, lockedSession, connectionPool, driverName, dbDialect, allowCutover)
	})
}

// runStartupMigrations brings the schema up to date on lockedSession, which
// holds the startup migration lock. Only the MLMD cutover, which has its own
// lock, uses connectionPool.
func runStartupMigrations(ctx context.Context, lockedSession *gorm.DB, connectionPool *sql.DB, driverName string, dbDialect sqldrv.DBDialect, allowCutover bool) error {
	bootstrapped, err := bootstrapNativeSchema(ctx, lockedSession, driverName)
	if err != nil {
		return err
	}
	if !bootstrapped {
		lockedConnection, pinned := lockedSession.Statement.ConnPool.(*sql.Conn)
		if !pinned {
			return fmt.Errorf("startup migrations require the session that holds the startup migration lock")
		}
		if err := migrateMLMDOnStartup(ctx, lockedConnection, connectionPool, driverName, allowCutover); err != nil {
			return err
		}
		legacy, err := isLegacySchema(lockedSession)
		if err != nil {
			return fmt.Errorf("failed to detect schema version: %w", err)
		}
		if legacy {
			err = runLegacyUpgradeFlow(lockedSession, dbDialect)
		} else {
			err = autoMigrate(lockedSession)
		}
		if err != nil {
			return err
		}
	}
	return finishStartupMigrations(lockedSession, dbDialect)
}

// finishStartupMigrations runs the migrations that every database needs once
// its schema is current.
func finishStartupMigrations(db *gorm.DB, dbDialect sqldrv.DBDialect) error {
	createExpressionIndexes(db, dbDialect)
	if common.UsesKFPRuntime() {
		return migrateRuntimeTables(db)
	}
	return nil
}

func configuredPostgresPort() (int, error) {
	// Viper's GetInt interprets leading zeros as octal. Ports are decimal.
	value := common.GetStringConfigWithDefault(postgresPort, "5432")
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid PostgreSQL port: %w", err)
	}
	if port == 0 {
		return 0, fmt.Errorf("PostgreSQL port %q must be between 1 and 65535", value)
	}
	return int(port), nil
}

const (
	sqliteDriverName = "sqlite"
	sqlitePath       = "DBConfig.SQLiteConfig.Path"
	// sqliteBusyTimeout bounds the wait for another connection's write lock.
	sqliteBusyTimeout = 10 * time.Second
)

// sqliteDataSourceName returns the connection string for path, creating its
// directory if needed.
func sqliteDataSourceName(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s %q is not an absolute path; specify the absolute path of the database file", sqlitePath, path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("failed to create the directory of %s %q; check its permissions: %w", sqlitePath, path, err)
	}
	parameters := url.Values{}
	// WAL lets readers proceed while one connection writes.
	parameters.Set("_journal_mode", "WAL")
	parameters.Set("_busy_timeout", strconv.FormatInt(sqliteBusyTimeout.Milliseconds(), 10))
	parameters.Set("_foreign_keys", "on")
	// A read transaction that starts writing fails at once if there is another
	// writer, ignoring the busy timeout. Locking at BEGIN waits instead.
	parameters.Set("_txlock", "immediate")
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: parameters.Encode()}).String(), nil
}

// Initializes Database driver. Use `driverName` to indicate which type of DB to use:
// 1) "mysql" for MySQL
// 2) "pgx" for PostgreSQL
func initDBDriver(driverName string, initConnectionTimeout time.Duration) string {
	var sqlConfig, dbName string
	var mysqlConfig *mysqlStd.Config
	var pgxConfig *pgxStd.ConnConfig
	var port int
	switch driverName {
	case "mysql":
		mysqlConfig = commonsql.CreateMySQLConfig(
			common.GetStringConfigWithDefault(mysqlUser, "root"),
			common.GetStringConfigWithDefault(mysqlPassword, ""),
			common.GetStringConfigWithDefault(mysqlServiceHost, "mysql"),
			common.GetStringConfigWithDefault(mysqlServicePort, "3306"),
			"",
			common.GetStringConfigWithDefault(mysqlGroupConcatMaxLen, "1024"),
			common.GetMapConfig(mysqlExtraParams),
		)
		sqlConfig = mysqlConfig.FormatDSN()
		dbName = common.GetStringConfig(mysqlDBName)
	case "pgx":
		var pgxConfigErr error
		port, pgxConfigErr = configuredPostgresPort()
		if pgxConfigErr != nil {
			glog.Fatalf("Failed to create PostgreSQL config: %v", pgxConfigErr)
		}
		pgxConfig, _, pgxConfigErr = commonsql.CreatePostgreSQLConfig(
			common.GetStringConfigWithDefault(postgresUser, "user"),
			common.GetStringConfigWithDefault(postgresPassword, "password"),
			common.GetStringConfigWithDefault(postgresHost, "postgresql"),
			"postgres",
			port,
			common.GetMapConfig(postgresExtraParams),
		)
		if pgxConfigErr != nil {
			glog.Fatalf("Failed to create PostgreSQL config: %v", pgxConfigErr)
		}
		sqlConfig = pgxConfig.ConnString()
		dbName = common.GetStringConfig(postgresDBName)
	default:
		glog.Fatalf("Driver %v is not supported, use \"mysql\" for MySQL, or \"pgx\" for PostgreSQL", driverName)
	}

	var db *sql.DB
	var err error
	operation := func() error {
		db, err = sql.Open(driverName, sqlConfig)
		if err != nil {
			return err
		}
		return nil
	}
	b := backoff.NewExponentialBackOff()
	b.MaxElapsedTime = initConnectionTimeout
	err = backoff.RetryNotify(operation, b, func(e error, duration time.Duration) {
		glog.Errorf("%v", e)
	})

	defer db.Close()
	util.TerminateIfError(err)

	// Create database if not exist
	// TODO:1.Move DB creation out of the client manager and into the deployment/init phase (i.e. add a manifests/kustomize/third-party/postgresql/base/pg-init-configmap.yaml)
	// 2.Introduce a dedicated restricted user for KFP components, limited to the mlpipeline database
	// Refer to manifests/kustomize/third-party/postgresql/base/pg-secret.yaml
	drvDialect := sqldrv.NewDBDialect(driverName)
	operation = func() error {
		err = dbcreds.CreateDatabaseIfMissing(context.Background(), db, driverName, dbName, drvDialect.QuoteIdentifier(dbName))
		if ignoreAlreadyExistError(drvDialect, err) != nil {
			return err
		}
		return nil
	}
	b = backoff.NewExponentialBackOff()
	b.MaxElapsedTime = initConnectionTimeout
	err = backoff.Retry(operation, b)

	util.TerminateIfError(err)

	switch driverName {
	case "mysql":
		mysqlConfig.DBName = dbName
		// When updating, return rows matched instead of rows affected. This counts rows that are being
		// set as the same values as before. If updating using a primary key and rows matched is 0, then
		// it means this row is not found.
		// Config reference: https://github.com/go-sql-driver/mysql#clientfoundrows
		mysqlConfig.ClientFoundRows = true
		sqlConfig = mysqlConfig.FormatDSN()
	case "pgx":
		// Note: postgreSQL does not have the option `ClientFoundRows`
		// Config reference: https://www.postgresql.org/docs/current/libpq-connect.html
		pgxCfg, _, pgxCfgErr := commonsql.CreatePostgreSQLConfig(
			common.GetStringConfigWithDefault(postgresUser, "user"),
			common.GetStringConfigWithDefault(postgresPassword, "password"),
			common.GetStringConfigWithDefault(postgresHost, "postgresql"),
			dbName,
			port,
			common.GetMapConfig(postgresExtraParams),
		)
		if pgxCfgErr != nil {
			glog.Fatalf("Failed to create PostgreSQL config: %v", pgxCfgErr)
		}
		sqlConfig = pgxCfg.ConnString()
	default:
		glog.Fatalf("Driver %v is not supported, use \"mysql\" for MySQL, or \"pgx\" for PostgreSQL", driverName)
	}
	return sqlConfig
}

// dbSettings resolves the credential-provider configuration from viper. It is
// the only binary-specific part; everything downstream of it is dbcreds.
func dbSettings() dbcreds.Settings {
	return dbcreds.Settings{
		Enabled:          dbcreds.ParseEnabled(common.GetDBCredentialProviderRaw()),
		ProviderName:     common.GetDBCredentialProvider(),
		CABundlePath:     common.GetDBTLSCAPath(),
		ProviderSettings: common.GetDBCredentialProviderSettings(),
	}
}

// initDBDriverWithProvider is the opt-in counterpart of initDBDriver. It obtains
// the connection from a credential provider, which allows a credential that is
// regenerated per connection and a verified TLS connection.
//
// The connection lifecycle itself is dbcreds.Bootstrap. What stays here is what
// is specific to the API server: which viper keys the configuration comes
// from, glog, and the GORM dialector.
func initDBDriverWithProvider(driverName string, settings dbcreds.Settings, initConnectionTimeout time.Duration) gorm.Dialector {
	var dbName, password string
	var target dbcreds.Target
	switch driverName {
	case dbcreds.DriverMySQL:
		dbName = common.GetStringConfig(mysqlDBName)
		password = common.GetStringConfigWithDefault(mysqlPassword, "")
		target = mysqlTargetFromConfig(settings)
	case dbcreds.DriverPostgreSQL:
		dbName = common.GetStringConfig(postgresDBName)
		password = common.GetStringConfigWithDefault(postgresPassword, "password")
		var err error
		target, err = postgresTargetFromConfig(settings)
		if err != nil {
			glog.Fatalf("Failed to create PostgreSQL config: %v", err)
		}
	default:
		glog.Fatalf("Driver %v is not supported, use \"mysql\" for MySQL, or \"pgx\" for PostgreSQL", driverName)
		return nil
	}

	provider, ctx := newDBCredentialProvider(settings, password)
	dialect := sqldrv.NewDBDialect(driverName)

	db, warning, err := dbcreds.Bootstrap(ctx, provider, target, dbcreds.BootstrapOptions{
		DBName:          dbName,
		QuoteIdentifier: dialect.QuoteIdentifier,
		Tolerate:        func(err error) error { return ignoreAlreadyExistError(dialect, err) },
		Timeout:         initConnectionTimeout,
	})
	util.TerminateIfError(err)
	if warning != "" {
		glog.Warning(warning)
	}

	switch driverName {
	case dbcreds.DriverMySQL:
		// DefaultStringSize dictates non-indexable string fields map to VARCHAR(255) for backward compatibility with GORM v1.
		return mysql.New(mysql.Config{Conn: db, DefaultStringSize: 255})
	default:
		return postgres.New(postgres.Config{Conn: db})
	}
}

// mysqlTargetFromConfig describes the MySQL endpoint to connect to. The
// resulting parameters match those the API server has always used, so the
// connection is configured identically whichever provider supplies the
// credential.
func mysqlTargetFromConfig(settings dbcreds.Settings) dbcreds.Target {
	params := map[string]string{
		"group_concat_max_len": common.GetStringConfigWithDefault(mysqlGroupConcatMaxLen, "1024"),
	}
	for key, value := range common.GetMapConfig(mysqlExtraParams) {
		params[key] = value
	}

	return dbcreds.Target{
		Driver: dbcreds.DriverMySQL,
		Host:   common.GetStringConfigWithDefault(mysqlServiceHost, "mysql"),
		Port:   common.GetStringConfigWithDefault(mysqlServicePort, "3306"),
		User:   common.GetStringConfigWithDefault(mysqlUser, "root"),
		Params: params,
		TLS:    settings.TLSOptions(),
	}
}

// postgresTargetFromConfig describes the PostgreSQL endpoint to connect to.
func postgresTargetFromConfig(settings dbcreds.Settings) (dbcreds.Target, error) {
	port, err := configuredPostgresPort()
	if err != nil {
		return dbcreds.Target{}, err
	}
	params := map[string]string{}
	for key, value := range common.GetMapConfig(postgresExtraParams) {
		params[key] = value
	}

	return dbcreds.Target{
		Driver: dbcreds.DriverPostgreSQL,
		Host:   common.GetStringConfigWithDefault(postgresHost, "postgresql"),
		Port:   strconv.Itoa(port),
		User:   common.GetStringConfigWithDefault(postgresUser, "user"),
		Params: params,
		TLS:    settings.TLSOptions(),
	}, nil
}

// newDBCredentialProvider builds the configured provider and reports a password
// that will not be used. The password is the caller's, because which one
// applies depends on the engine it has already resolved.
func newDBCredentialProvider(settings dbcreds.Settings, password string) (dbcreds.Provider, context.Context) {
	if warning := settings.IgnoredPasswordWarning(password); warning != "" {
		glog.Warning(warning)
	}

	provider, err := settings.NewProvider(password)
	util.TerminateIfError(err)
	return provider, context.Background()
}

func isLegacySchema(db *gorm.DB) (bool, error) {
	if !db.Migrator().HasTable(&model.Pipeline{}) {
		glog.Infof("Pipelines table not found. Assuming fresh install.")
		return false, nil
	}
	length, ok, err := getColumnLength(db, &model.Pipeline{}, "UUID")
	if err != nil {
		return false, fmt.Errorf("detect schema version: %w", err)
	}
	return !ok || length > 64, nil
}

func runLegacyUpgradeFlow(db *gorm.DB, dialect sqldrv.DBDialect) error {
	glog.Infof("Detected legacy schema. Running upgrade flow.")
	// Step 1: decide whether to backfill pipeline_versions
	// If pipeline_versions table is introduced into DB for the first time,
	// it needs initialization or data backfill.
	var tableNames []string
	initializePipelineVersions := true
	db.Raw(`show tables`).Pluck("Tables_in_mlpipeline", &tableNames)
	for _, tableName := range tableNames {
		if tableName == "pipeline_versions" {
			initializePipelineVersions = false
			break
		}
	}
	// Step 2: block upgrade if legacy data too long
	if err := runPreflightLengthChecks(db, dialect, validation.LengthSpecs); err != nil {
		return fmt.Errorf("preflight length check failed: %w", err)
	}

	// Step 3: drop all foreign key constraints which can block shrinking columns
	if err := dropAllFKConstraints(db, dialect.Name()); err != nil {
		return fmt.Errorf("drop foreign key constraints failed: %w", err)
	}

	if err := dropLegacyIndexes(db, dialect); err != nil {
		return fmt.Errorf("drop legacy indexes failed: %w", err)
	}

	// Step 4: shrink fields to meet new length constraints
	// NOTE: In GORM v2, AutoMigrate performs full reconciliation for most fields,
	// including type, size, and nullability. However, it will silently skip
	// primary key columns due to database constraints.
	//
	// Therefore, shrinkColumns() is retained to ensure primary key fields like UUID
	// are explicitly resized. While redundant for non-primary fields, shrinkColumns()
	// shares a common metadata source (LengthSpecs) with API-layer validation,
	// which helps avoid drift between schema and runtime logic.

	if err := shrinkColumns(db, validation.LengthSpecs); err != nil {
		return fmt.Errorf("shrink columns failed: %w", err)
	}

	// Step 5-1: Data backfill in pipelines table for DisplayName column
	// Backfilling DisplayName column must be done before automigrate
	// to comply with the NOT NULL constraint
	if db.Migrator().HasTable(&model.Pipeline{}) {
		if !db.Migrator().HasColumn(&model.Pipeline{}, "DisplayName") {
			if err := addDisplayNameColumn(db, &model.Pipeline{}, dialect); err != nil {
				return fmt.Errorf("failed to add DisplayName column to the %s table: %w", model.Pipeline{}.TableName(), err)
			}
		}
	}
	// Step5-2: Data backfill in pipeline_versions table for DisplayName column
	if db.Migrator().HasTable(&model.PipelineVersion{}) {
		if !db.Migrator().HasColumn(&model.PipelineVersion{}, "DisplayName") {
			if err := addDisplayNameColumn(db, &model.PipelineVersion{}, dialect); err != nil {
				return fmt.Errorf("failed to add DisplayName column to the %s table: %w", model.PipelineVersion{}.TableName(), err)
			}
		}
	}

	// Step 6: Run autoMigrate to add any missing FKs/constraints/columns/indexes and
	// to reconcile field definitions (size/precision/nullability) where permitted by
	// the DB. Primary-key length shrink is already handled in Step 4 (shrinkColumns),
	// because AutoMigrate intentionally avoids altering primary keys.
	if err := autoMigrate(db); err != nil {
		return err
	}

	// Step 7: Data backfill for pipeline_versions if this is the first time for
	// pipeline_versions to enter mlpipeline DB.
	if initializePipelineVersions {
		initPipelineVersionsFromPipelines(db)
	}
	err := backfillExperimentIDToRunTable(db, dialect)
	if err != nil {
		return fmt.Errorf("failed to backfill experiment UUID in run_details table: %s", err)
	}

	return nil
}

// migrateSQLiteSchema creates or updates the schema in one transaction, so that
// a server and a worker starting together do not both create a table.
func migrateSQLiteSchema(db *gorm.DB) error {
	return db.Transaction(autoMigrate)
}

// migrateRuntimeTables creates or updates the KFP runtime's tables. Servers on
// Argo Workflows do not call it.
func migrateRuntimeTables(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.AutoMigrate(model.RuntimeModels()...); err != nil {
			return fmt.Errorf("failed to create the tables of the KFP runtime: %w", err)
		}
		return nil
	})
}

// autoMigrate runs the standard reconciliation for non-legacy schemas:
// it is used for first-time installs on >=2.15 and for upgrades between
// >=2.15 versions. Legacy upgrades call this after cleanup/shrinks.
func autoMigrate(db *gorm.DB) error {
	glog.Infof("Running AutoMigrate.")

	if err := createTaskLogHistory(db); err != nil {
		return err
	}
	reconcileDB := db.Session(&gorm.Session{})
	reconcileDB.Dialector = reportStateColumnDialector{nativeCacheColumnDialector{db.Dialector}}
	// The immutable history table uses its own create-only migration.
	models := slices.DeleteFunc(model.AllModels(), func(entry any) bool {
		_, history := entry.(*model.TaskLogHistory)
		return history
	})
	if db.Name() == "mysql" {
		layout, err := transfer.InspectMySQLReceiptLayout(db)
		if err != nil {
			return err
		}
		if layout.SourceWidth != 0 {
			// Both receipt layouts are usable. Reconciliation can rebuild the
			// released table solely to match the native model's Source width.
			models = slices.DeleteFunc(models, func(entry any) bool {
				_, receipt := entry.(*model.TransferReceipt)
				return receipt
			})
		}
	}
	if err := reconcileDB.AutoMigrate(models...); err != nil {
		return fmt.Errorf("AutoMigrate failed: %w", err)
	}
	if err := reconcileReportStateColumns(db); err != nil {
		return err
	}
	if err := reconcileNativeCacheColumn(db); err != nil {
		if errors.Is(err, errIncompatibleCacheColumn) {
			return err
		}
		glog.Warningf("Native cached task column upgrade deferred: %v", err)
	}

	return nil
}

// getColumnLength returns the declared length for a column using GORM ColumnTypes.
// If the dialect/type doesn't report a length (e.g., TEXT), ok=false.
func getColumnLength(db *gorm.DB, mdl interface{}, column string) (length int64, ok bool, err error) {
	colTypes, err := db.Migrator().ColumnTypes(mdl)
	if err != nil {
		return 0, false, err
	}
	for _, ct := range colTypes {
		if strings.EqualFold(ct.Name(), column) {
			l, okLen := ct.Length()
			return l, okLen, nil
		}
	}
	return 0, false, nil
}

// runPreflightLengthChecks scans existing data and aborts upgrade if any row exceeds the new Max length.
// It must be called BEFORE AutoMigrate/DDL that shrinks column definitions.
func runPreflightLengthChecks(db *gorm.DB, dialect sqldrv.DBDialect, specs []validation.ColLenSpec) error {
	quote := dialect.QuoteIdentifier

	for _, s := range specs {
		if !db.Migrator().HasTable(s.Model) {
			continue
		}
		tableName, dbCol, err := FieldMeta(db, s.Model, s.Field)
		if err != nil {
			return fmt.Errorf("failed to resolve meta for %T.%s: %w", s.Model, s.Field, err)
		}

		var cnt int64
		lengthFn := dialect.LengthFunc()
		where := fmt.Sprintf("%s(%s) > ?", lengthFn, quote(dbCol))
		if err := db.Table(tableName).Where(where, s.Max).Count(&cnt).Error; err != nil {
			return fmt.Errorf("preflight length check failed for %s.%s (count): %w", tableName, dbCol, err)
		}
		if cnt == 0 {
			continue
		}

		type rowSample struct {
			Val string
		}
		var samples []rowSample
		if err := db.Table(tableName).
			Select(dbCol+" as Val").
			Where(where, s.Max).
			Limit(5).
			Scan(&samples).Error; err != nil {
			return fmt.Errorf("preflight length check failed for %s.%s (sample): %w", tableName, dbCol, err)
		}

		var preview []string
		for _, sm := range samples {
			if len(sm.Val) > 50 {
				preview = append(preview, sm.Val[:50]+"…")
			} else {
				preview = append(preview, sm.Val)
			}
		}

		return fmt.Errorf(`[Preflight] %s.%s has %d rows with length > %d.
		Reason: This column must stay indexable (e.g. MySQL utf8mb4 index key ≤ 767 bytes).Thus, KFP enforces a max of %d chars.
		Action: Shorten these values before upgrading.
		Find offenders with:
		SELECT UUID, CHAR_LENGTH(%[2]s) AS L FROM %[1]s WHERE CHAR_LENGTH(%[2]s) > %[3]d;
		Examples: %v`,
			tableName, dbCol, cnt, s.Max, s.Max, preview)
	}
	return nil
}

// FieldMeta returns the table name and DB column name for the given model+field.
func FieldMeta(db *gorm.DB, mdl interface{}, field string) (table string, dbCol string, err error) {
	stmt := &gorm.Statement{DB: db}
	if err = stmt.Parse(mdl); err != nil {
		return "", "", err
	}
	f, ok := stmt.Schema.FieldsByName[field]
	if !ok {
		return stmt.Table, "", fmt.Errorf("field %s not found in %T", field, mdl)
	}
	return stmt.Table, f.DBName, nil
}

// dropAllFKConstraints drops all foreign key constraints from all tables for the given driver.
// This is the minimal set of DDL needed to safely shrink indexed columns in legacy upgrades.
func dropAllFKConstraints(db *gorm.DB, driverName string) error {
	switch driverName {
	case "mysql":
		return dropAllMySQLFKConstraints(db)
	case "pgx":
		// PostgreSQL legacy path not implemented; no-op for now.
		return nil
	default:
		return fmt.Errorf("DropAllFKConstraints not supported for driver: %s", driverName)
	}
}

// dropAllMySQLFKConstraints drops all foreign key constraints from all tables in the current MySQL database.
func dropAllMySQLFKConstraints(db *gorm.DB) error {
	tables := []string{}
	if err := db.Raw("SHOW TABLES").Scan(&tables).Error; err != nil {
		return fmt.Errorf("failed to list tables: %w", err)
	}

	for _, table := range tables {
		var foreignKeys []struct {
			ConstraintName string `gorm:"column:CONSTRAINT_NAME"`
		}
		err := db.Raw(fmt.Sprintf(`
			SELECT CONSTRAINT_NAME
			FROM information_schema.TABLE_CONSTRAINTS
			WHERE TABLE_SCHEMA = DATABASE()
			  AND TABLE_NAME = '%s'
			  AND CONSTRAINT_TYPE = 'FOREIGN KEY'`, table)).
			Scan(&foreignKeys).Error
		if err != nil {
			glog.Warningf("failed to list foreign keys for table %s: %v", table, err)
			continue
		}

		for _, fk := range foreignKeys {
			glog.Infof("Dropping foreign key %s on table %s", fk.ConstraintName, table)
			if err := db.Exec(fmt.Sprintf(
				"ALTER TABLE `%s` DROP FOREIGN KEY `%s`", table, fk.ConstraintName,
			)).Error; err != nil {
				return fmt.Errorf("failed to drop foreign key %s on table %s: %w", fk.ConstraintName, table, err)
			}
		}
	}
	return nil
}

// dropLegacyIndexes removes a small, explicit set of legacy indexes that
// conflict/duplicate with GORM tag definitions. MySQL only; PostgreSQL is no-op.
func dropLegacyIndexes(db *gorm.DB, dialect sqldrv.DBDialect) error {
	switch dialect.Name() {
	case "mysql":
		return dropLegacyIndexesMySQL(db)
	case "pgx":
		// No legacy cleanup needed for PostgreSQL per upstream note.
		return nil
	default:
		return fmt.Errorf("dropLegacyIndexes: unsupported dialect %q", dialect.Name())
	}
}

// dropLegacyIndexesMySQL removes a small, explicit set of legacy indexes on MySQL:
// See https://github.com/kubeflow/pipelines/pull/12013
// The function is idempotent: it queries information_schema/SHOW INDEX first and only drops/renames when needed.
func dropLegacyIndexesMySQL(db *gorm.DB) error {
	ixLogPrefix := "[legacy-index-cleanup] "

	type idxRow struct {
		IndexName string `gorm:"column:INDEX_NAME"`
	}

	// --- Rules 1 & 2: drop single-column unique index on Name for experiments/pipelines ---
	for _, table := range []string{"experiments", "pipelines"} {
		var rows []idxRow
		// Find indexes that are UNIQUE, non-PRIMARY, and exactly one column which is Name.
		q := fmt.Sprintf(`
			SELECT INDEX_NAME
			FROM information_schema.STATISTICS
			WHERE TABLE_SCHEMA = DATABASE()
			  AND TABLE_NAME = '%s'
			GROUP BY INDEX_NAME
			HAVING
			  COUNT(*) = 1
			  AND SUM(CASE WHEN COLUMN_NAME='Name' THEN 1 ELSE 0 END) = 1
			  AND MAX(NON_UNIQUE) = 0
			  AND MAX(INDEX_NAME <> 'PRIMARY') = 1;
		`, table)

		if err := db.Raw(q).Scan(&rows).Error; err != nil {
			return fmt.Errorf("query single-column unique Name indexes on %s failed: %w", table, err)
		}
		for _, r := range rows {
			glog.Infof("%s dropping single-column unique index %q on %s(Name)", ixLogPrefix, r.IndexName, table)
			stmt := fmt.Sprintf("DROP INDEX `%s` ON `%s`", r.IndexName, table)
			if err := db.Exec(stmt).Error; err != nil {
				return fmt.Errorf("drop index %s on %s failed: %w", r.IndexName, table, err)
			}
		}
	}

	// --- Rule 3: drop legacy composite unique index on pipeline_versions if present ---
	{
		if db.Migrator().HasTable(&model.PipelineVersion{}) {
			rows, err := db.Raw(`SHOW INDEX FROM pipeline_versions WHERE Key_name='idx_pipeline_version_uuid_name'`).Rows()
			if err != nil {
				return fmt.Errorf("query pipeline_versions indices failed: %w", err)
			}
			has := rows.Next()
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate pipeline_versions indices failed: %w", err)
			}
			_ = rows.Close()
			if has {
				glog.Infof("%s dropping legacy composite unique index idx_pipeline_version_uuid_name on pipeline_versions", ixLogPrefix)
				if err := db.Exec("DROP INDEX `idx_pipeline_version_uuid_name` ON `pipeline_versions`").Error; err != nil {
					return fmt.Errorf("drop idx_pipeline_version_uuid_name on pipeline_versions failed: %w", err)
				}
			}
		} else {
			glog.Infof("%s skip pipeline_versions cleanup: table not found (fresh-introduced case)", ixLogPrefix)
		}
	}

	// --- Rule 4: normalize pipelines(Name,Namespace) unique index to keep only `namespace_name` ---
	{
		var rows []idxRow
		q := `
			SELECT INDEX_NAME
			FROM information_schema.STATISTICS
			WHERE TABLE_SCHEMA = DATABASE()
			  AND TABLE_NAME = 'pipelines'
			GROUP BY INDEX_NAME
			HAVING
			  COUNT(*) = 2
			  AND SUM(CASE WHEN SEQ_IN_INDEX=1 AND COLUMN_NAME='Name' THEN 1 ELSE 0 END) = 1
			  AND SUM(CASE WHEN SEQ_IN_INDEX=2 AND COLUMN_NAME='Namespace' THEN 1 ELSE 0 END) = 1
			  AND MAX(NON_UNIQUE) = 0;
		`
		if err := db.Raw(q).Scan(&rows).Error; err != nil {
			return fmt.Errorf("query composite unique (Name,Namespace) indexes on pipelines failed: %w", err)
		}
		// Set of existing names for this composite index
		has := map[string]bool{}
		for _, r := range rows {
			has[r.IndexName] = true
		}

		// Case A: both exist -> drop legacy name_namespace_index, keep namespace_name
		if has["namespace_name"] && has["name_namespace_index"] {
			glog.Infof("%s dropping duplicate unique index name_namespace_index on pipelines(Name,Namespace), keeping namespace_name", ixLogPrefix)
			if err := db.Exec("DROP INDEX `name_namespace_index` ON `pipelines`").Error; err != nil {
				return fmt.Errorf("drop name_namespace_index on pipelines failed: %w", err)
			}
		} else if !has["namespace_name"] && has["name_namespace_index"] {
			// Case B: only legacy exists -> try rename to avoid rebuild; fallback to drop.
			glog.Infof("%s renaming name_namespace_index -> namespace_name on pipelines(Name,Namespace)", ixLogPrefix)
			if err := db.Exec("ALTER TABLE `pipelines` RENAME INDEX `name_namespace_index` TO `namespace_name`").Error; err != nil {
				glog.Warningf("%s rename failed (%v); dropping name_namespace_index; AutoMigrate will recreate namespace_name", ixLogPrefix, err)
				if err2 := db.Exec("DROP INDEX `name_namespace_index` ON `pipelines`").Error; err2 != nil {
					return fmt.Errorf("drop name_namespace_index on pipelines failed after rename attempt: %w", err2)
				}
			}
		}
		// Case C/D: only namespace_name exists or none exist -> no-op
	}

	return nil
}

func shrinkColumns(db *gorm.DB, specs []validation.ColLenSpec) error {
	for _, s := range specs {
		if !db.Migrator().HasTable(s.Model) {
			continue
		}
		if err := ensureColumnLength(db, s); err != nil {
			return err
		}
	}
	return nil
}

func ensureColumnLength(db *gorm.DB, spec validation.ColLenSpec) error {

	tableName, dbCol, err := FieldMeta(db, spec.Model, spec.Field)
	if err != nil {
		return fmt.Errorf("failed to resolve meta for %T.%s: %w", spec.Model, spec.Field, err)
	}

	// Current length
	curLen, haveLen, err := getColumnLength(db, spec.Model, dbCol)
	if err != nil {
		return fmt.Errorf("columnTypes read failed for %s.%s: %w", tableName, dbCol, err)
	}
	if haveLen && curLen <= int64(spec.Max) {
		return nil
	}

	// Alter via GORM
	if err := db.Migrator().AlterColumn(spec.Model, spec.Field); err != nil {
		return fmt.Errorf("AlterColumn failed for %s.%s (field=%s): %w", tableName, dbCol, spec.Field, err)
	}

	// Verify after alter
	newLen, haveLen2, err := getColumnLength(db, spec.Model, dbCol)
	if err != nil {
		return fmt.Errorf("post-AlterColumn columnTypes read failed for %s.%s: %w", tableName, dbCol, err)
	}
	if haveLen2 && newLen > int64(spec.Max) {
		return fmt.Errorf("after AlterColumn, %s.%s length=%d (> %d)", tableName, dbCol, newLen, spec.Max)
	}
	return nil
}

// addDisplayNameColumn ensures the DisplayName column exists on the given model's table,
// backfills it from Name where missing, and then enforces NOT NULL.
// It is safe to call multiple times (idempotent).
func addDisplayNameColumn(db *gorm.DB, mdl interface{}, dialect sqldrv.DBDialect) error {

	table, dbCol, err := FieldMeta(db, mdl, "DisplayName")
	if err != nil {
		return fmt.Errorf("resolve meta for %T.DisplayName failed: %w", mdl, err)
	}
	// Only allow these tables to have DisplayName added to prevent accidental schema changes.
	allowed := map[string]bool{
		model.Pipeline{}.TableName():        true,
		model.PipelineVersion{}.TableName(): true,
	}
	if !allowed[table] {
		return fmt.Errorf("table %q is not allowed for DisplayName migration", table)
	}

	if db.Migrator().HasColumn(mdl, dbCol) {
		return nil
	}

	q := dialect.QuoteIdentifier
	quotedTable := q(table)
	glog.Info("Adding DisplayName column to " + quotedTable)

	return db.Transaction(func(tx *gorm.DB) error {
		var stmts []string
		switch dialect.Name() {
		case "mysql":
			stmts = []string{
				"ALTER TABLE " + quotedTable + " ADD COLUMN " + q(dbCol) + " VARCHAR(255) NULL;",
				"UPDATE " + quotedTable + " SET " + q(dbCol) + " = " + q("Name") + " WHERE " + q(dbCol) + " IS NULL;",
				"ALTER TABLE " + quotedTable + " MODIFY COLUMN " + q(dbCol) + " VARCHAR(255) NOT NULL;",
			}
		case "pgx":
			stmts = []string{
				"ALTER TABLE " + quotedTable + " ADD COLUMN " + q(dbCol) + " VARCHAR(255);",
				"UPDATE " + quotedTable + " SET " + q(dbCol) + " = " + q("Name") + " WHERE " + q(dbCol) + " IS NULL;",
				"ALTER TABLE " + quotedTable + " ALTER COLUMN " + q(dbCol) + " SET NOT NULL;",
			}
		default:
			return fmt.Errorf("unsupported driver: %s", dialect.Name())
		}

		for _, s := range stmts {
			if err := tx.Exec(s).Error; err != nil {
				return fmt.Errorf("exec failed for %q: %w", s, err)
			}
		}
		return nil
	})
}

// expressionIndexSpec names one PostgreSQL expression index this function
// manages and the table/column its LOWER() expression covers.
//
// scopeColumn, if non-empty, is appended verbatim (not wrapped in LOWER())
// after the LOWER(column) expression, so the index is scoped per (e.g.)
// Namespace or PipelineId rather than being LOWER(column)-unique globally.
//
// unique marks indexes that also enforce uniqueness on LOWER(column)[,
// scopeColumn], not just accelerate lookups.
type expressionIndexSpec struct {
	name        string
	table       string
	column      string
	scopeColumn string
	unique      bool
}

// expressionIndexes are PostgreSQL expression indexes on LOWER(Name) for
// tables whose existing Name indexes are bypassed by the LOWER() wrapping in
// filter queries.
//
// The last three entries additionally enforce case-insensitive uniqueness of
// Name within their scope. The GORM-managed uniqueIndex tags on these models
// (see model.Experiment, model.Pipeline, model.PipelineVersion) still create
// a raw-Name unique index; on PostgreSQL that index is case-sensitive by
// default, so "Foo" and "foo" can otherwise both be created in the same
// scope even though case-insensitive filtering (LOWER(Name) = LOWER(?)) and
// exact-name lookups (see e.g. ExperimentStore.GetExperimentByNameNamespace)
// treat them as the same name. These indexes close that gap by rejecting the
// second insert at the database level; they are left alongside the raw-Name
// indexes rather than replacing them, since AutoMigrate manages those via
// the GORM tags.
var expressionIndexes = []expressionIndexSpec{
	{name: "idx_experiments_lower_name", table: "experiments", column: "Name"},
	{name: "idx_pipelines_lower_name", table: "pipelines", column: "Name"},
	{name: "idx_pipeline_versions_lower_name", table: "pipeline_versions", column: "Name"},
	{name: "idx_experiments_lower_name_namespace_uniq", table: "experiments", column: "Name", scopeColumn: "Namespace", unique: true},
	{name: "idx_pipelines_lower_name_namespace_uniq", table: "pipelines", column: "Name", scopeColumn: "Namespace", unique: true},
	{name: "idx_pipeline_versions_lower_name_pipelineid_uniq", table: "pipeline_versions", column: "Name", scopeColumn: "PipelineId", unique: true},
}

// createExpressionIndexes ensures the LOWER(Name) expression indexes (plain
// and unique) exist. Only runs on PostgreSQL (pgx) and SQLite; MySQL's default
// collation already compares names case-insensitively.
//
// Unlike the run GC indexes (garbageCollectorRequiredIndexes), which are built
// separately in the background because run_details can be a very large,
// high-write table, these indexes track the number of pipelines/experiments,
// not run history. Building them automatically on every startup is cheap, so
// a best-effort self-heal here (see ensureExpressionIndex) is an acceptable
// trade-off that would not be for run_details. Note that for the unique
// entries, "best-effort" means a failure to build leaves the pre-existing
// case-sensitive-only uniqueness gap in place rather than blocking apiserver
// startup; see ensureExpressionIndex.
func createExpressionIndexes(db *gorm.DB, dialect sqldrv.DBDialect) {
	switch dialect.Name() {
	case "pgx":
		for _, spec := range expressionIndexes {
			ensureExpressionIndex(db, dialect, spec)
		}
	case sqliteDriverName:
		// SQLite databases never predate these indexes, so a failed build is
		// not a legacy duplicate to tolerate.
		for _, spec := range expressionIndexes {
			if err := db.Exec(expressionIndexCreateStmt(dialect, spec)).Error; err != nil {
				glog.Fatalf("Failed to build expression index %s: %v", spec.name, err)
			}
		}
	}
}

// ensureExpressionIndex builds spec with CREATE INDEX CONCURRENTLY so the
// build does not hold a SHARE lock that blocks writes for the duration of the
// scan. CONCURRENTLY can leave an "invalid" index behind if the build is
// interrupted (e.g., by a conflicting concurrent build or a canceled
// session), and a plain IF NOT EXISTS retry only checks whether the name
// exists, not whether it is valid, so it would never repair that state. This
// checks pg_index.indisvalid after building; if invalid, it drops and
// retries exactly once, then gives up with a warning (or, for a unique
// index, an error-level log; see below). Failures here never block
// API-server startup.
//
// For spec.unique indexes, a build failure most likely means a case-variant
// duplicate name already exists within the scope (e.g. "Foo" and "foo" in
// the same namespace, created before this uniqueness fix shipped). Retrying
// the build will not resolve that on its own, so ensureExpressionIndex logs
// at error level and leaves the pre-existing case-sensitive-only uniqueness
// gap in place; it does not attempt to detect or clean up the duplicate
// data.
//
// An in-progress CONCURRENTLY build looks identical to an invalid index until
// it finishes. API server replicas run this under the startup migration lock,
// so they do not drop each other's builds; a process that does not take the
// lock, such as an older API server, still can. This does not affect
// correctness, only how soon the index becomes available.
func ensureExpressionIndex(db *gorm.DB, dialect sqldrv.DBDialect, spec expressionIndexSpec) {
	const maxAttempts = 2
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			if err := db.Exec(expressionIndexDropStmt(dialect, spec)).Error; err != nil {
				glog.Warningf("Failed to drop invalid expression index %s before rebuild: %v", spec.name, err)
				return
			}
			glog.Warningf("Expression index %s was invalid; dropped it and retrying the build once", spec.name)
		}

		if err := db.Exec(expressionIndexCreateStmt(dialect, spec)).Error; err != nil {
			glog.Warningf("Failed to build expression index %s on %s(LOWER(%s)): %v", spec.name, spec.table, spec.column, err)
		}

		valid, err := isPostgresIndexValid(db, spec.name)
		if err != nil {
			glog.Warningf("Failed to check validity of expression index %s: %v", spec.name, err)
			return
		}
		if valid {
			glog.Infof("Ensured expression index %s on %s(LOWER(%s))", spec.name, spec.table, spec.column)
			return
		}
	}
	if spec.unique {
		glog.Errorf("Unique expression index %s on %s(LOWER(%s)) is still invalid after %d attempts; leaving it as-is. "+
			"Scoped case-insensitive uniqueness of Name is NOT enforced until this is resolved -- likely cause is "+
			"an existing case-variant duplicate name within the same scope.",
			spec.name, spec.table, spec.column, maxAttempts)
		return
	}
	glog.Warningf("Expression index %s on %s(LOWER(%s)) is still invalid after %d attempts; leaving it as-is. "+
		"This only affects case-insensitive name-filter query performance, not correctness.",
		spec.name, spec.table, spec.column, maxAttempts)
}

// expressionIndexCreateStmt and expressionIndexDropStmt are pure string
// builders so the generated DDL -- in particular, the CONCURRENTLY keyword --
// can be asserted in unit tests without executing SQL against a real
// PostgreSQL server.
func expressionIndexCreateStmt(dialect sqldrv.DBDialect, spec expressionIndexSpec) string {
	q := dialect.QuoteIdentifier
	cols := fmt.Sprintf("LOWER(%s)", q(spec.column))
	if spec.scopeColumn != "" {
		cols = fmt.Sprintf("%s, %s", cols, q(spec.scopeColumn))
	}
	uniqueKeyword := ""
	if spec.unique {
		uniqueKeyword = "UNIQUE "
	}
	concurrentlyKeyword := "CONCURRENTLY "
	if dialect.Name() == sqliteDriverName {
		// SQLite has no concurrent builds; its tables are local and small.
		concurrentlyKeyword = ""
	}
	return fmt.Sprintf(
		"CREATE %sINDEX %sIF NOT EXISTS %s ON %s (%s)",
		uniqueKeyword, concurrentlyKeyword, q(spec.name), q(spec.table), cols,
	)
}

func expressionIndexDropStmt(dialect sqldrv.DBDialect, spec expressionIndexSpec) string {
	return fmt.Sprintf("DROP INDEX CONCURRENTLY IF EXISTS %s", dialect.QuoteIdentifier(spec.name))
}

// isPostgresIndexValid reports whether indexName exists in the current
// schema and has pg_index.indisvalid = true. A CONCURRENTLY build that was
// interrupted leaves behind a row with indisvalid = false rather than
// removing the index, so mere existence is not sufficient.
func isPostgresIndexValid(db *gorm.DB, indexName string) (bool, error) {
	var valid bool
	row := db.Raw(`
		SELECT index_metadata.indisvalid
		FROM pg_index AS index_metadata
		JOIN pg_class AS index_class ON index_class.oid = index_metadata.indexrelid
		JOIN pg_namespace AS index_namespace ON index_namespace.oid = index_class.relnamespace
		WHERE index_namespace.nspname = current_schema()
		  AND index_class.relname = ?`, indexName).Row()
	if err := row.Scan(&valid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("query index validity metadata for %s: %w", indexName, err)
	}
	return valid, nil
}

func initBlobObjectStore(ctx context.Context, initConnectionTimeout time.Duration) (storage.ObjectStore, error) {
	pipelinePath := common.GetStringConfigWithDefault("ObjectStoreConfig.PipelinePath", "")

	if localRoot := common.GetStringConfigWithDefault(objectStoreLocalRoot, ""); localRoot != "" {
		return initLocalObjectStore(localRoot, pipelinePath)
	}

	blobConfig, err := buildConfigFromEnvVars()
	if err != nil {
		return nil, fmt.Errorf("failed to build config from environment variables: %w", err)
	}

	if err := ensureBucketExists(ctx, blobConfig); err != nil {
		// Best-effort: some S3-compatible stores (e.g., MinIO/SeaweedFS) can return non-AWS-ish errors for bucket
		// creation/existence checks even when the bucket is usable; don't fail apiserver init on those false negatives.
		glog.Warningf("Failed to ensure bucket exists: %v", err)
	}

	bucket, err := openBucketWithRetry(ctx, blobConfig, initConnectionTimeout)
	if err != nil {
		return nil, fmt.Errorf("failed to open blob storage bucket: %w", err)
	}

	glog.Infof("Successfully initialized blob storage for bucket: %s", blobConfig.bucketName)
	return storage.NewBlobObjectStore(bucket, pipelinePath), nil
}

// objectStoreLocalRoot is a directory that replaces the S3-compatible object
// store and overrides its other settings.
const objectStoreLocalRoot = "ObjectStoreConfig.LocalRoot"

// initLocalObjectStore stores objects in directory and permits file:// pipeline
// roots inside it.
func initLocalObjectStore(directory, pipelinePath string) (storage.ObjectStore, error) {
	root, err := objectstore.SetLocalRoot(directory)
	if err != nil {
		return nil, fmt.Errorf("%s is invalid: %w", objectStoreLocalRoot, err)
	}
	bucket, err := objectstore.OpenLocalBucket(root)
	if err != nil {
		return nil, fmt.Errorf("failed to open %s %q; check that the directory is writable: %w", objectStoreLocalRoot, root, err)
	}
	glog.Infof("Successfully initialized local blob storage in directory: %s", root)
	return storage.NewBlobObjectStore(bucket, pipelinePath), nil
}

// blobStorageConfig holds the bucket configuration and credentials
type blobStorageConfig struct {
	bucketName string
	endpoint   string
	secure     bool
	region     string
	accessKey  string
	secretKey  string
}

type s3BucketAPI interface {
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	CreateBucket(ctx context.Context, params *s3.CreateBucketInput, optFns ...func(*s3.Options)) (*s3.CreateBucketOutput, error)
}

// ensureProtocol adds http:// or https:// protocol if not present
func ensureProtocol(endpoint string, secure bool) string {
	if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
		return endpoint
	}
	protocol := "http://"
	if secure {
		protocol = "https://"
	}
	return protocol + endpoint
}

// buildConfigFromEnvVars creates a bucket config from environment variables
func buildConfigFromEnvVars() (*blobStorageConfig, error) {
	bucketName := common.GetStringConfigWithDefault("ObjectStoreConfig.BucketName", "")
	host := common.GetStringConfigWithDefault("ObjectStoreConfig.Host", "")
	port := common.GetStringConfigWithDefault("ObjectStoreConfig.Port", "")
	secure := common.GetBoolConfigWithDefault("ObjectStoreConfig.Secure", false)
	region := common.GetStringConfigWithDefault("ObjectStoreConfig.Region", "")
	accessKey := common.GetStringConfigWithDefault("ObjectStoreConfig.AccessKey", "")
	secretKey := common.GetStringConfigWithDefault("ObjectStoreConfig.SecretAccessKey", "")

	err := validateRequiredConfig(bucketName, host, accessKey, secretKey)
	if err != nil {
		return nil, err
	}

	region = resolveObjectStoreRegion(region)

	endpoint := host
	if port != "" {
		endpoint = fmt.Sprintf("%s:%s", host, port)
	}

	return &blobStorageConfig{
		bucketName: bucketName,
		endpoint:   endpoint,
		secure:     secure,
		region:     region,
		accessKey:  accessKey,
		secretKey:  secretKey,
	}, nil
}

func resolveObjectStoreRegion(configuredRegion string) string {
	if configuredRegion != "" {
		return configuredRegion
	}
	if region := os.Getenv("AWS_REGION"); region != "" {
		return region
	}
	if region := os.Getenv("AWS_DEFAULT_REGION"); region != "" {
		return region
	}
	return "us-east-1"
}

func newS3BucketClient(ctx context.Context, config *blobStorageConfig) (*s3.Client, error) {
	awsCfg, err := loadAWSConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to create AWS config: %w", err)
	}

	endpointWithProtocol := ensureProtocol(config.endpoint, config.secure)
	s3Client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.BaseEndpoint = awsv2.String(endpointWithProtocol)
		o.UsePathStyle = true
	})

	return s3Client, nil
}

func loadAWSConfig(ctx context.Context, config *blobStorageConfig) (awsv2.Config, error) {
	opts := []func(*awsv2cfg.LoadOptions) error{
		awsv2cfg.WithRegion(config.region),
		awsv2cfg.WithRequestChecksumCalculation(awsv2.RequestChecksumCalculationWhenRequired),
		awsv2cfg.WithResponseChecksumValidation(awsv2.ResponseChecksumValidationWhenRequired),
	}
	if config.accessKey != "" && config.secretKey != "" {
		opts = append(opts, awsv2cfg.WithCredentialsProvider(
			awsv2creds.NewStaticCredentialsProvider(config.accessKey, config.secretKey, ""),
		))
	}
	cfg, err := awsv2cfg.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return awsv2.Config{}, err
	}
	return cfg, nil
}

// validateRequiredConfig validates the required object store configuration fields.
// bucketName and host are always required. Credentials (accessKey/secretKey) are optional
// to support AWS IRSA (IAM Roles for Service Accounts), environment variables,
// and instance profile-based authentication through the default AWS credential chain.
// However, if credentials are provided, both accessKey and secretKey must be set.
func validateRequiredConfig(bucketName, host, accessKey, secretKey string) error {
	if bucketName == "" {
		return fmt.Errorf("ObjectStoreConfig.BucketName is required")
	}
	if host == "" {
		return fmt.Errorf("ObjectStoreConfig.Host is required")
	}
	if (accessKey == "" && secretKey != "") || (accessKey != "" && secretKey == "") {
		return fmt.Errorf("ObjectStoreConfig.AccessKey and ObjectStoreConfig.SecretAccessKey must both be set or both be empty")
	}
	return nil
}

// openBucketWithRetry opens a blob bucket using AWS SDK v2 with retry logic.
// When accessKey and secretKey are empty, it uses the default credential chain
// (supports IRSA, environment variables, instance profiles, etc.)
func openBucketWithRetry(ctx context.Context, config *blobStorageConfig, timeout time.Duration) (*blob.Bucket, error) {
	var bucket *blob.Bucket
	var err error

	operation := func() error {
		s3Client, err := newS3BucketClient(ctx, config)
		if err != nil {
			return err
		}

		bucket, err = s3bucket.Open(ctx, s3Client, config.bucketName, nil)
		return err
	}

	expBackoff := backoff.NewExponentialBackOff()
	expBackoff.MaxElapsedTime = timeout

	err = backoff.Retry(operation, expBackoff)
	if err != nil {
		return nil, fmt.Errorf("failed to open blob bucket after retries: %w", err)
	}

	return bucket, nil
}

// ensureBucketExists creates the bucket if it doesn't exist.
// It relies on the AWS SDK default credential chain (plus optional static creds) so IRSA/web-identity
// tokens, environment variables, and instance profiles are all supported.
func ensureBucketExists(ctx context.Context, config *blobStorageConfig) error {
	s3Client, err := newS3BucketClient(ctx, config)
	if err != nil {
		return fmt.Errorf("failed to create S3 client: %w", err)
	}

	return ensureBucketExistsWithClient(ctx, s3Client, config)
}

func ensureBucketExistsWithClient(ctx context.Context, client s3BucketAPI, config *blobStorageConfig) error {
	_, err := client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: awsv2.String(config.bucketName),
	})
	if err == nil {
		glog.Infof("Bucket %s already exists and is accessible", config.bucketName)
		return nil
	}

	if !isBucketNotFoundError(err) {
		return fmt.Errorf("failed to check if bucket %s exists: %w", config.bucketName, err)
	}

	glog.Infof("Bucket %s not found, attempting to create", config.bucketName)
	_, err = client.CreateBucket(ctx, buildCreateBucketInput(config))
	if err != nil {
		if isBucketAlreadyOwnedByUs(err) {
			glog.Infof("Bucket %s was created concurrently by us", config.bucketName)
			return nil
		}
		return fmt.Errorf("failed to create object store bucket: %w", err)
	}

	glog.Infof("Successfully created bucket %s", config.bucketName)
	return nil
}

func buildCreateBucketInput(config *blobStorageConfig) *s3.CreateBucketInput {
	input := &s3.CreateBucketInput{
		Bucket: awsv2.String(config.bucketName),
	}
	if config.region != "" && config.region != "us-east-1" {
		input.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
			LocationConstraint: s3types.BucketLocationConstraint(config.region),
		}
	}

	return input
}

func isBucketNotFoundError(err error) bool {
	var notFound *s3types.NotFound
	if errors.As(err, &notFound) {
		return true
	}
	var noSuchBucket *s3types.NoSuchBucket
	if errors.As(err, &noSuchBucket) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		return code == "NotFound" || code == "NoSuchBucket" || code == "404"
	}
	return false
}

// isBucketAlreadyOwnedByUs returns true only for BucketAlreadyOwnedByYou errors,
// which indicates a race condition where we created the bucket concurrently.
// BucketAlreadyExists (bucket owned by another account on AWS) is NOT suppressed
// so it surfaces in logs as a warning, helping detect misconfiguration.
// Note: SeaweedFS/MinIO return BucketAlreadyExists even for buckets you own,
// but since ensureBucketExists failures are just warnings, this is acceptable.
func isBucketAlreadyOwnedByUs(err error) bool {
	var owned *s3types.BucketAlreadyOwnedByYou
	return errors.As(err, &owned)
}

func initLogArchive() (logArchive archive.LogArchiveInterface) {
	logFileName := common.GetStringConfigWithDefault(archiveLogFileName, "")
	logPathPrefix := common.GetStringConfigWithDefault(archiveLogPathPrefix, "")

	if logFileName != "" && logPathPrefix != "" {
		logArchive = archive.NewLogArchive(logPathPrefix, logFileName)
	}

	return
}

// NewClientManager creates and Init a new instance of ClientManager.
func NewClientManager(options *Options) (*ClientManager, error) {
	clientManager := &ClientManager{}
	err := clientManager.init(options)
	if err != nil {
		return nil, err
	}

	return clientManager, nil
}

// Data migration in 2 steps to introduce pipeline_versions table. This
// migration shall be called only once when pipeline_versions table is created
// for the first time in DB.
func initPipelineVersionsFromPipelines(db *gorm.DB) {
	tx := db.Begin()

	// Step 1: duplicate pipelines to pipeline versions.
	// The pipeline versions created here are not through KFP pipeine version
	// API, and are only for the legacy pipelines that are created
	// before pipeline version API is introduced.
	// For those legacy pipelines, who don't have versions before, we create one
	// implicit version for each of them. Given a legacy pipeline, the implicit
	// version created here is assigned an ID the same as the pipeline ID. This
	// way we don't need to move the minio file of pipeline package around,
	// since the minio file's path is based on the pipeline ID (and now on the
	// implicit version ID too). Meanwhile, IDs are required to be unique inside
	// the same resource type, so pipeline and pipeline version as two different
	// resources using the same ID is OK.
	// On the other hand, pipeline and its pipeline versions created after
	// pipeline version API is introduced will have different Ids; and the minio
	// file will be put directly into the directories for pipeline versions.
	tx.Exec(`
		INSERT INTO pipeline_versions
			(UUID, Name, DisplayName, CreatedAtInSec, Parameters, Status, PipelineId, PipelineSpec, PipelineSpecURI)
		SELECT
			p.UUID,
			p.Name,
			p.Name AS DisplayName,
			p.CreatedAtInSec,
			COALESCE(p.Parameters, '{}') AS Parameters,
			COALESCE(p.Status, 'READY')  AS Status,
			p.UUID AS PipelineId,
			'' AS PipelineSpec,
			'' AS PipelineSpecURI
		FROM pipelines p
		LEFT JOIN pipeline_versions v ON v.UUID = p.UUID
		WHERE v.UUID IS NULL;`)

	// Step 2: modifiy pipelines table after pipeline_versions are populated.
	tx.Exec("update pipelines set DefaultVersionId=UUID;")

	tx.Commit()
}

// backfillPipelineRefsMigration names the one-time data migration recorded in
// migration_statuses.
const backfillPipelineRefsMigration = "backfill_pipeline_refs"

// migrationApplied reports whether a one-time data migration has already run.
// A missing table means AutoMigrate has not created it yet, which can only
// happen before the first run, so the migration is treated as pending.
func migrationApplied(db *gorm.DB, name string) (bool, error) {
	if !db.Migrator().HasTable(&model.MigrationStatus{}) {
		return false, nil
	}
	// The condition goes through gorm as a map so the column is quoted for the
	// dialect: a literal "Name" is a string, not an identifier, on MySQL.
	var count int64
	if err := db.Model(&model.MigrationStatus{}).Where(map[string]any{"Name": name}).Count(&count).Error; err != nil {
		return false, fmt.Errorf("read migration status %q: %w", name, err)
	}
	return count > 0, nil
}

// claimMigration records the migration and reports whether this caller won the
// claim. The winner is identified by reading its own token back, not by the
// affected-row count: the gorm driver compiles DoNothing to an ON DUPLICATE KEY
// UPDATE, and MySQL runs with ClientFoundRows, so a duplicate insert reports one
// matched row to every caller.
func claimMigration(tx *gorm.DB, name string) (bool, error) {
	token := uuid.NewString()
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.MigrationStatus{
		Name:           name,
		AppliedAtInSec: time.Now().Unix(),
		ClaimToken:     token,
	}).Error; err != nil {
		return false, fmt.Errorf("claim migration %q: %w", name, err)
	}
	var stored model.MigrationStatus
	if err := tx.Where(map[string]any{"Name": name}).First(&stored).Error; err != nil {
		return false, fmt.Errorf("read migration claim %q: %w", name, err)
	}
	return stored.ClaimToken == token, nil
}

func backfillExperimentIDToRunTable(db *gorm.DB, dialect sqldrv.DBDialect) error {
	// check if there is any row in the run table has experiment ID being empty.
	// Statements go through db, not db.DB(): db is bound to the connection that
	// holds the startup migration lock. Double quotes would be a string literal
	// on MySQL, and the check would never find a row.
	quote := dialect.QuoteIdentifier
	rows, err := db.Raw(fmt.Sprintf(
		"SELECT %s FROM run_details WHERE %s = '' LIMIT 1", quote("ExperimentUUID"), quote("ExperimentUUID"))).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()

	// no row in run_details table has empty ExperimentUUID
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return nil
	}
	// Close before the UPDATE: the locked session has one connection, and an
	// open result set would block the next statement.
	rows.Close()

	err = db.Exec(`
		UPDATE
			run_details, resource_references
		SET
			run_details.ExperimentUUID = resource_references.ReferenceUUID
		WHERE
			run_details.UUID = resource_references.ResourceUUID
			AND resource_references.ResourceType = 'Run'
			AND resource_references.ReferenceType = 'Experiment'
			AND run_details.ExperimentUUID = ''
	`).Error
	return err
}

// Returns the same error, if it's not "already exists" related.
// Otherwise, return nil.
func ignoreAlreadyExistError(dialect sqldrv.DBDialect, err error) error {
	if err == nil || dialect.IsDuplicateDatabaseError(err) {
		return nil
	}
	return err
}
