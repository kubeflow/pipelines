// Copyright 2018 The Kubeflow Authors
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

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	grpc_prometheus "github.com/grpc-ecosystem/go-grpc-prometheus"
	"google.golang.org/grpc/credentials"

	"github.com/fsnotify/fsnotify"
	"github.com/golang/glog"
	"github.com/gorilla/mux"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	cm "github.com/kubeflow/pipelines/backend/src/apiserver/client_manager"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/kubeflow/pipelines/backend/src/apiserver/gc"
	"github.com/kubeflow/pipelines/backend/src/apiserver/kfpruntime"
	_ "github.com/kubeflow/pipelines/backend/src/apiserver/plugins/all"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/server"
	"github.com/kubeflow/pipelines/backend/src/apiserver/template"
	"github.com/kubeflow/pipelines/backend/src/apiserver/webhook"
	_ "github.com/kubeflow/pipelines/backend/src/common/dbcreds/all"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection"
	corev1 "k8s.io/api/core/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"
)

const (
	// runtimeGarbageCollectionPath serves on-demand garbage collection.
	runtimeGarbageCollectionPath = "/runtime/garbage-collection"
	executionTypeEnv             = "ExecutionType"
	launcherEnv                  = "Launcher"
	workspaceConfig              = "workspace"
)

var (
	logLevelFlag                  = flag.String("logLevel", "", "Defines the log level for the application.")
	rpcPortFlag                   = flag.String("rpcPortFlag", ":8887", "RPC listen address as [host]:port. Without a host the server listens on all interfaces")
	httpPortFlag                  = flag.String("httpPortFlag", ":8888", "HTTP listen address as [host]:port. Without a host the server listens on all interfaces")
	webhookPortFlag               = flag.String("webhookPortFlag", ":8443", "Https Proxy Port")
	webhookTLSCertPath            = flag.String("webhookTLSCertPath", "", "Path to the webhook TLS certificate. Defaults to tlsCertPath value")
	webhookTLSKeyPath             = flag.String("webhookTLSKeyPath", "", "Path to the webhook TLS private key. Defaults to tlsCertKeyPath value")
	configPath                    = flag.String("config", "", "Path to JSON file containing config")
	sampleConfigPath              = flag.String("sampleconfig", "", "Path to samples")
	tlsCertPath                   = flag.String("tlsCertPath", "", "Path to the public TLS cert.")
	tlsCertKeyPath                = flag.String("tlsCertKeyPath", "", "Path to the private TLS key cert.")
	tlsMinVersion                 = flag.String("tlsMinVersion", "VersionTLS12", "Minimum TLS version (VersionTLS12 or VersionTLS13)")
	tlsCipherSuites               = flag.String("tlsCipherSuites", "", "Comma-separated list of TLS cipher suites (Go names from crypto/tls.CipherSuites and InsecureCipherSuites). Only applies to TLS 1.0-1.2; TLS 1.3 cipher suites are not configurable in Go. If empty, Go defaults are used.")
	collectMetricsFlag            = flag.Bool("collectMetricsFlag", true, "Whether to collect Prometheus metrics in API server.")
	usePipelinesKubernetesStorage = flag.Bool("pipelinesStoreKubernetes", false, "Store and run pipeline versions in Kubernetes")
	disableWebhook                = flag.Bool("disableWebhook", false, "Set this if pipelinesStoreKubernetes is on but using a global webhook in a separate pod")
	globalKubernetesWebhookMode   = flag.Bool("globalKubernetesWebhookMode", false, "Set this to run exclusively in Kubernetes Webhook mode")
	runtimeWorkerOnly             = flag.Bool("runtimeWorkerOnly", false, "Run only the KFP runtime worker, for an API server started with Runtime.Worker=external. Needs Runtime.APIServerAddress")
)

// kfpRuntimeGarbageCollector is the embedded KFP runtime worker, or nil.
var kfpRuntimeGarbageCollector garbageCollector

// kfpRuntimeAllowedOrigins are the extra origins allowed to call the KFP
// runtime.
var kfpRuntimeAllowedOrigins []string

type RegisterHttpHandlerFromEndpoint func(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error

// HTTPRouterDeps holds the HTTP handler functions needed to build the
// top-level HTTP router. Using a struct of http.HandlerFunc values
// allows tests to supply lightweight stubs without constructing real
// server instances.
type HTTPRouterDeps struct {
	ExportTransfer        http.HandlerFunc
	ImportTransfer        http.HandlerFunc
	UploadPipeline        http.HandlerFunc
	UploadPipelineVersion http.HandlerFunc
	ReadRunLog            http.HandlerFunc
	ReadArtifact          http.HandlerFunc
	// CollectRuntimeGarbage is only set on the KFP runtime.
	CollectRuntimeGarbage http.HandlerFunc
}

func parseTLSVersion(version string) (uint16, error) {
	switch strings.TrimSpace(version) {
	case "", "VersionTLS12":
		return tls.VersionTLS12, nil
	case "VersionTLS13":
		return tls.VersionTLS13, nil
	default:
		return 0, fmt.Errorf("unrecognized TLS version %q, valid values are VersionTLS12 and VersionTLS13", version)
	}
}

func parseTLSCipherSuites(commaSeparated string) ([]uint16, error) {
	commaSeparated = strings.TrimSpace(commaSeparated)
	if commaSeparated == "" {
		return nil, nil
	}
	allCiphers := make(map[string]uint16)
	for _, cs := range tls.CipherSuites() {
		allCiphers[cs.Name] = cs.ID
	}
	for _, cs := range tls.InsecureCipherSuites() {
		allCiphers[cs.Name] = cs.ID
	}
	var ids []uint16
	var unknown []string
	for _, name := range strings.Split(commaSeparated, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if id, ok := allCiphers[name]; ok {
			ids = append(ids, id)
		} else {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("unknown TLS cipher suite(s): %s. Use Go cipher suite names from crypto/tls.CipherSuites() or InsecureCipherSuites()", strings.Join(unknown, ", "))
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("--tlsCipherSuites was set but no cipher suites were specified")
	}
	return ids, nil
}

func buildTLSConfig() (*tls.Config, error) {
	minVersion, err := parseTLSVersion(*tlsMinVersion)
	if err != nil {
		return nil, fmt.Errorf("invalid --tlsMinVersion: %w", err)
	}
	cfg := &tls.Config{
		MinVersion: minVersion,
		NextProtos: []string{"h2", "http/1.1"},
	}
	if trimmed := strings.TrimSpace(*tlsCipherSuites); trimmed != "" {
		if cfg.MinVersion >= tls.VersionTLS13 {
			return nil, fmt.Errorf("--tlsCipherSuites cannot be used with TLS 1.3 (cipher suites are not configurable in Go for TLS 1.3)")
		}
		suites, err := parseTLSCipherSuites(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid --tlsCipherSuites: %w", err)
		}
		cfg.CipherSuites = suites
	}
	return cfg, nil
}

func initCerts() (*tls.Config, error) {
	switch {
	case *tlsCertPath == "" && *tlsCertKeyPath == "":
		// User can choose not to provide certs
		return nil, nil
	case *tlsCertPath == "":
		return nil, fmt.Errorf("missing tlsCertPath when specifying cert paths, both tlsCertPath and tlsCertKeyPath are required")
	case *tlsCertKeyPath == "":
		return nil, fmt.Errorf("missing tlsCertKeyPath when specifying cert paths, both tlsCertPath and tlsCertKeyPath are required")
	}

	serverCert, err := tls.LoadX509KeyPair(*tlsCertPath, *tlsCertKeyPath)
	if err != nil {
		return nil, err
	}
	tlsCfg, err := buildTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to build TLS config: %v", err)
	}
	tlsCfg.ServerName = common.GetMLPipelineServiceName() + "." + common.GetPodNamespace() + ".svc." + common.GetClusterDomain()
	tlsCfg.Certificates = []tls.Certificate{serverCert}
	glog.Infof("TLS cert key/pair loaded (MinVersion: %s)", *tlsMinVersion)
	return tlsCfg, nil
}

func newLivenessServer() *http.Server {
	return &http.Server{
		Addr: ":8889",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}
}

func main() {
	flag.Parse()

	if err := initConfig(); err != nil {
		glog.Fatalf("Failed to initialize config: %v", err)
	}
	// A later configuration reload must not change the engine.
	common.FixRuntime()
	if err := validateRuntime(); err != nil {
		refuseToStart("Failed to select the engine that executes runs: %v", err)
	}
	if _, err := common.GetPipelineSizeLimits(); err != nil {
		glog.Fatalf("Failed to initialize pipeline size limits: %v", err)
	}
	if err := common.ValidateRunsGCIndexConfig(); err != nil {
		glog.Fatalf("Failed to initialize run GC index configuration: %v", err)
	}
	// check ExecutionType Settings if presents
	if viper.IsSet(executionTypeEnv) {
		util.SetExecutionType(util.ExecutionType(common.GetStringConfig(executionTypeEnv)))
	}
	if viper.IsSet(launcherEnv) {
		template.Launcher = common.GetStringConfig(launcherEnv)
	}

	backgroundCtx, backgroundCancel := context.WithCancel(signals.SetupSignalHandler())
	defer backgroundCancel()
	// Migration can outlast the normal API startup probe. Keep liveness separate
	// from API readiness while the database is being converted.
	// This listens on all interfaces on a fixed port for a kubelet, so it is
	// skipped on the loopback-only KFP runtime.
	if !common.UsesKFPRuntime() {
		liveServer := newLivenessServer()
		go func() {
			if err := liveServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				glog.Fatalf("Failed to start liveness server: %v", err)
			}
		}()
		defer liveServer.Shutdown(context.Background())
	}

	wg := sync.WaitGroup{}

	options := &cm.Options{
		UsePipelineKubernetesStorage: *usePipelinesKubernetesStorage,
		GlobalKubernetesWebhookMode:  *globalKubernetesWebhookMode,
		Context:                      backgroundCtx,
		WaitGroup:                    &wg,
	}

	tlsCfg, err := initCerts()
	if err != nil {
		glog.Fatalf("Failed to parse Cert paths. Err: %v", err)
	}

	logLevel := *logLevelFlag
	if logLevel == "" {
		logLevel = "info"
	}

	level, err := log.ParseLevel(logLevel)
	if err != nil {
		log.Fatal("Invalid log level:", err)
	}
	log.SetLevel(level)

	zapLevel, err := common.ParseLogLevel(logLevel)
	if err != nil {
		glog.Infof("%v. Defaulting to info level.", err)
		zapLevel = zapcore.InfoLevel
	}

	ctrllog.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Level: zapLevel})))

	// Both must precede opening the database.
	databaseUse, err := useKFPRuntimeDatabase()
	if err != nil {
		refuseToStart("Failed to open the database: %v", err)
	}
	// Held for as long as this process lives.
	defer databaseUse.Release()
	kfpRuntimeClaim, err := claimKFPRuntimeInstallation(*runtimeWorkerOnly)
	if err != nil {
		refuseToStart("Failed to configure the KFP runtime worker: %v", err)
	}

	clientManager, err := cm.NewClientManager(options)
	if err != nil {
		glog.Fatalf("Failed to initialize ClientManager: %v", err)
	}

	defer clientManager.Close()
	webhookOnlyMode := *globalKubernetesWebhookMode

	if (*usePipelinesKubernetesStorage && !*disableWebhook) || webhookOnlyMode {
		if *disableWebhook && webhookOnlyMode {
			glog.Fatalf("Invalid configuration: globalKubernetesWebhookMode is enabled but the webhook is disabled")
		}

		wg.Add(1)
		webhookServer, err := startWebhook(
			clientManager.ControllerClient(true), clientManager.ControllerClient(false), &wg,
		)
		if err != nil {
			glog.Fatalf("Failed to start Kubernetes webhook server: %v", err)
		}
		go func() {
			<-backgroundCtx.Done()
			glog.Info("Shutting down Kubernetes webhook server...")
			if err := webhookServer.Shutdown(context.Background()); err != nil {
				glog.Errorf("Error shutting down webhook server: %v", err)
			}
		}()

		// This mode is used when there are multiple Kubeflow Pipelines installations on the same cluster but the
		// administrator only wants to have a single webhook endpoint for all of them. This causes only the webhook
		// endpoints to be available.
		if webhookOnlyMode {
			wg.Wait()
			return
		}

	}

	var pvcSpec *corev1.PersistentVolumeClaimSpec
	pvcSpec, err = getPVCSpec()
	if err != nil {
		glog.Fatalf("Failed to get Workspace PVC Spec: %v", err)
	}

	resourceOptions := &resource.ResourceManagerOptions{
		CollectMetrics:         *collectMetricsFlag,
		CacheDisabled:          !common.GetBoolConfigWithDefault("CacheEnabled", true),
		DefaultWorkspace:       pvcSpec,
		MLPipelineTLSEnabled:   tlsCfg != nil,
		DefaultRunAsUser:       parseOptionalInt64(common.GetDefaultSecurityContextRunAsUser()),
		DefaultRunAsGroup:      parseOptionalInt64(common.GetDefaultSecurityContextRunAsGroup()),
		DefaultRunAsNonRoot:    parseOptionalBool(common.GetDefaultSecurityContextRunAsNonRoot()),
		DefaultHostUsers:       parseOptionalBool(common.GetDefaultSecurityContextHostUsers()),
		DefaultPVCStorageClass: parseOptionalString(common.GetDefaultPVCStorageClass()),
	}
	resourceManager := resource.NewResourceManager(clientManager, resourceOptions)
	err = config.LoadSamples(resourceManager, *sampleConfigPath)
	if err != nil {
		glog.Fatalf("Failed to load samples. Err: %v", err)
	}

	if !common.IsMultiUserMode() {
		_, err = resourceManager.CreateDefaultExperiment(context.Background(), "")
		if err != nil {
			glog.Fatalf("Failed to create default experiment. Err: %v", err)
		}
	}

	if *runtimeWorkerOnly {
		if err := runIndependentWorker(backgroundCtx, clientManager, tlsCfg, kfpRuntimeClaim); err != nil {
			refuseToStart("The KFP runtime worker stopped: %v", err)
		}
		glog.Info("The KFP runtime worker stopped on a termination signal.")
		glog.Flush()
		return
	}

	gcConfigured := common.GetRunsRetentionTime() > 0 || common.GetArchivedRunsRetentionTime() > 0
	switch {
	case common.UsesKFPRuntime():
		// No ScheduledWorkflows to reconcile, and run GC needs a Kubernetes
		// Lease.
		if gcConfigured {
			glog.Warning("Run GC is not available with the KFP runtime; the configured retention is ignored.")
		}
	case common.IsMultiUserMode():
		podName := os.Getenv("POD_NAME")
		namespace := common.GetPodNamespace()
		if podName == "" || namespace == "" {
			glog.Fatal("Managed schedule writer identity is missing; set POD_NAME and POD_NAMESPACE from the Downward API")
		}
		kubeClient := clientManager.KubernetesCoreClient().GetClientSet()
		writersReady := util.NewManagedScheduleWriterHandoff(kubeClient, namespace, podName)
		resourceOptions.ScheduleWritersReady = writersReady
		synchronization := resource.NewAutomaticRecurringRunSynchronization(resourceManager, writersReady)
		resourceOptions.EnsureRecurringRunSynchronized = synchronization.Ensure
		resourceOptions.EnsureRecurringRunModeChanged = synchronization.EnsureAfterModeChange
		wg.Add(1)
		go func() {
			defer wg.Done()
			synchronization.Run(backgroundCtx)
		}()
	default:
		wg.Add(1)
		go reconcileSwfCrs(resourceManager, backgroundCtx, &wg)
	}

	// Prepare indexes in the elected background worker, independently of API
	// readiness. Prepare-only allows staging indexes before enabling retention.
	prepareOnly, _ := common.GetRunsGCIndexPrepareOnly() // validated above
	if (prepareOnly || gcConfigured) && !common.UsesKFPRuntime() {
		runGC := gc.NewRunGarbageCollector(
			clientManager.RunStore(),
			clientManager.KubernetesCoreClient().GetClientSet(),
			common.GetPodNamespace(),
			clientManager.GarbageCollectorIndexChecker(),
			clientManager.GarbageCollectorIndexPreparer(),
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			runGC.Start(backgroundCtx)
		}()
	}

	var liveLogs *kfpruntime.LiveLogs
	if common.UsesKFPRuntime() {
		for flagName, address := range map[string]string{"rpcPortFlag": *rpcPortFlag, "httpPortFlag": *httpPortFlag} {
			if err := requireLoopbackListener(flagName, address); err != nil {
				refuseToStart("%v", err)
			}
		}
		layout, err := kfpRuntimeWorkerLayout()
		if err != nil {
			refuseToStart("%v", err)
		}
		kfpRuntimeAllowedOrigins, err = parseAllowedOrigins(common.GetStringConfigWithDefault(runtimeAllowedOrigins, ""))
		if err != nil {
			refuseToStart("%v", err)
		}
		runtimeExecutor, err := newKFPRuntimeExecutor()
		if err != nil && layout == embeddedWorker {
			refuseToStart("Failed to configure the KFP runtime executor: %v", err)
		}
		if err != nil {
			glog.Warningf("The logs of running tasks cannot be read here: %v", err)
		} else {
			liveLogs = kfpruntime.NewLiveLogs(clientManager.RuntimeStore(), runtimeExecutor)
		}
		workerStopped := make(chan struct{})
		if layout == embeddedWorker {
			endpoint, err := loopbackEndpoint(*rpcPortFlag)
			if err != nil {
				refuseToStart("%v", err)
			}
			worker, err := newKFPRuntimeWorker(clientManager, runtimeExecutor, tlsCfg, endpoint, kfpRuntimeClaim)
			if err != nil {
				refuseToStart("Failed to configure the KFP runtime worker: %v", err)
			}
			// Checked before any server starts, so that a refusal is the last
			// output.
			if err := worker.CheckUnfinishedRuns(); err != nil {
				refuseToStart("The KFP runtime worker cannot start: %v", err)
			}
			kfpRuntimeGarbageCollector = worker
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer close(workerStopped)
				if err := worker.Run(backgroundCtx); err != nil {
					refuseToStart("The KFP runtime worker stopped: %v", err)
				}
			}()
		} else {
			glog.Infof("%s=%s: runs are executed by an independent worker, not by this server", runtimeWorker, layout)
			close(workerStopped)
		}
		go exitAfterTermination(backgroundCtx, workerStopped, func() {
			glog.Info("Stopped on a termination signal.")
			glog.Flush()
			os.Exit(0)
		})
	}

	go startRPCServer(resourceManager, tlsCfg)
	// This is blocking
	runLogServer := server.NewRunLogServer(clientManager.LogResourceManager())
	if err := runLogServer.ConfigureAdmission(viper.GetViper()); err != nil {
		glog.Fatalf("Invalid log admission settings: %v", err)
	}
	if common.UsesKFPRuntime() {
		// There are no pods, so logs are read by task.
		runLogServer.ReadFrom(func(ctx context.Context, runID, taskID string, follow bool, destination io.Writer) error {
			err := liveLogs.Read(ctx, runID, taskID, follow, destination)
			if errors.Is(err, kfpruntime.ErrNoLiveLog) {
				return fmt.Errorf("%w: %w", resource.ErrLogSourceUnavailable, err)
			}
			return err
		})
	}
	startHTTPProxy(resourceManager, runLogServer, *usePipelinesKubernetesStorage, tlsCfg, func(net.Listener) {
		clientManager.RunPipelineRefBackfill(backgroundCtx)
	}, &wg)
	backgroundCancel()
	wg.Wait()
}

func reconcileSwfCrs(resourceManager *resource.ResourceManager, ctx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()
	err := resourceManager.ReconcileSwfCrs(ctx)
	if err != nil {
		log.Errorf("Could not reconcile the ScheduledWorkflow Kubernetes resources: %v", err)
	}
}

// A custom http request header matcher to pass on the user identity
// Reference: https://github.com/grpc-ecosystem/grpc-gateway/blob/v1.16.0/docs/_docs/customizingyourgateway.md#mapping-from-http-request-headers-to-grpc-client-metadata
func grpcCustomMatcher(key string) (string, bool) {
	if strings.EqualFold(key, common.GetKubeflowUserIDHeader()) {
		return strings.ToLower(key), true
	}
	if strings.EqualFold(key, common.ClearTagsMetadataKey) {
		return common.ClearTagsMetadataKey, true
	}
	return strings.ToLower(key), false
}

// clearTagsMiddleware inspects PUT/PATCH JSON request bodies on pipeline update
// paths and sets the x-clear-tags header when the "tags" field is an empty map
// ("tags":{}). This is needed because protobuf binary encoding cannot
// distinguish an empty map from nil, so the clear-tags intent is lost during
// the HTTP→gRPC proxy roundtrip.
//
// Scoped to pipeline and pipeline version update paths to avoid interfering
// with other endpoints that may have a top-level "tags" field.
// MaxUpdateRequestBodySize is the default request-body ceiling (32 MiB) for
// pipeline and version updates. Operators can override it with
// MAX_PIPELINE_UPDATE_BODY_BYTES within the validated finite range.
const MaxUpdateRequestBodySize = 32 << 20

func clearTagsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodPut || r.Method == http.MethodPatch) && r.Body != nil &&
			isPipelineUpdatePath(r.URL.Path) {
			limits, err := common.GetPipelineSizeLimits()
			if err != nil {
				glog.Errorf("Invalid pipeline size-limit configuration: %v", err)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"code":    13, // Internal
					"message": "Invalid server size-limit configuration; contact your administrator",
				})
				return
			}
			// Enforce the ceiling while reading, including unknown-length bodies.
			r.Body = http.MaxBytesReader(w, r.Body, int64(limits.UpdateBodyBytes))
			body, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				var maxBytesErr *http.MaxBytesError
				if errors.As(err, &maxBytesErr) {
					_ = common.NewSizeLimitError("pipeline_update_body", int64(limits.UpdateBodyBytes), common.MaxPipelineUpdateBodyBytesEnv)
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					json.NewEncoder(w).Encode(map[string]interface{}{
						"code":    3, // InvalidArgument
						"message": common.SizeLimitErrorMessage("pipeline_update_body", int64(limits.UpdateBodyBytes), common.MaxPipelineUpdateBodyBytesEnv),
					})
				} else {
					w.WriteHeader(http.StatusBadRequest)
					json.NewEncoder(w).Encode(map[string]interface{}{
						"code":    3,
						"message": "Failed to read request body",
					})
				}
				return
			}
			var raw map[string]json.RawMessage
			if json.Unmarshal(body, &raw) == nil {
				if tagsVal, hasTags := raw["tags"]; hasTags && string(tagsVal) == "{}" {
					r.Header.Set(common.ClearTagsMetadataKey, "true")
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		next.ServeHTTP(w, r)
	})
}

// isPipelineUpdatePath returns true if the URL path matches a pipeline or
// pipeline version update endpoint.
func isPipelineUpdatePath(path string) bool {
	// v2 UpdatePipeline:        PATCH /apis/v2/pipelines/{pipeline_id}
	// v2 UpdatePipelineVersion: PATCH /apis/v2/pipelines/{pipeline_id}/versions/{version_id}
	return strings.HasPrefix(path, canonicalAPIPath+"/pipelines/")
}

// unaryInterceptors returns the gRPC interceptor chain, outermost first.
func unaryInterceptors() []grpc.UnaryServerInterceptor {
	interceptors := []grpc.UnaryServerInterceptor{grpc_prometheus.UnaryServerInterceptor}
	if common.UsesKFPRuntime() {
		// Before apiServerInterceptor, which would report an internal error.
		interceptors = append(interceptors, kfpRuntimeInterceptor)
	}
	return append(interceptors, apiServerInterceptor)
}

func startRPCServer(resourceManager *resource.ResourceManager, tlsCfg *tls.Config) {
	var s *grpc.Server

	grpc_prometheus.EnableHandlingTimeHistogram(
		grpc_prometheus.WithHistogramBuckets([]float64{
			0.005, 0.01, 0.03, 0.1, 0.3, 1, 3, 10, 15, 30, 60, 120, 300, // 5 ms -> 5 min
		}),
	)

	interceptors := unaryInterceptors()
	if tlsCfg != nil {
		glog.Info("Starting RPC server (TLS enabled)")
		tlsCredentials := credentials.NewTLS(tlsCfg)
		s = grpc.NewServer(
			grpc.Creds(tlsCredentials),
			grpc.ChainUnaryInterceptor(interceptors...),
			grpc.MaxRecvMsgSize(math.MaxInt32),
		)
	} else {
		glog.Info("Starting RPC server")
		s = grpc.NewServer(grpc.ChainUnaryInterceptor(interceptors...), grpc.MaxRecvMsgSize(math.MaxInt32))
	}

	listener, err := net.Listen("tcp", *rpcPortFlag)
	if err != nil {
		glog.Fatalf("Failed to start RPC server: %v", err)
	}

	registerRPCServices(s, resourceManager)

	// Register reflection service on gRPC server.
	reflection.Register(s)
	if err := s.Serve(listener); err != nil {
		glog.Fatalf("Failed to serve rpc listener: %v", err)
	}
	glog.Info("RPC server started")
}

func startHTTPProxy(resourceManager *resource.ResourceManager, runLogServer *server.RunLogServer, usePipelinesKubernetesStorage bool, tlsCfg *tls.Config, runBackfill func(net.Listener), wg *sync.WaitGroup) {
	glog.Info("Starting Http Proxy")

	ctx := context.Background()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var pipelineStore string

	if usePipelinesKubernetesStorage {
		pipelineStore = "kubernetes"
	} else {
		pipelineStore = "database"
	}

	runtimeMux := newGatewayMux(grpcCustomMatcher, common.CustomMarshaler())
	register := func(handler RegisterHttpHandlerFromEndpoint, serviceName string) {
		if err := registerHTTPHandlerFromEndpoint(ctx, handler, serviceName, runtimeMux, tlsCfg); err != nil {
			glog.Fatalf("%v", err)
		}
	}
	registerGatewayServices(register)

	sharedPipelineUploadServer := server.NewPipelineUploadServer(resourceManager, &server.PipelineUploadServerOptions{CollectMetrics: *collectMetricsFlag})

	runArtifactServer := server.NewRunArtifactServer(resourceManager)

	transferServer := server.NewTransferServer(resourceManager)
	handlerDeps := HTTPRouterDeps{
		ExportTransfer:        transferServer.Export,
		ImportTransfer:        transferServer.Import,
		UploadPipeline:        sharedPipelineUploadServer.UploadPipeline,
		UploadPipelineVersion: sharedPipelineUploadServer.UploadPipelineVersion,
		ReadRunLog:            runLogServer.ReadRunLog,
		ReadArtifact:          runArtifactServer.ReadArtifact,
	}

	if common.UsesKFPRuntime() {
		handlerDeps.CollectRuntimeGarbage = collectGarbageHandler(kfpRuntimeGarbageCollector)
		// Transfers stage recurring runs as ScheduledWorkflow objects.
		handlerDeps.ExportTransfer = kfpRuntimeUnsupportedRoute("Exporting pipeline data", notPortedYet)
		handlerDeps.ImportTransfer = kfpRuntimeUnsupportedRoute("Importing pipeline data", notPortedYet)
	}

	topMux := buildHTTPRouter(handlerDeps, runtimeMux, pipelineStore)

	var handler http.Handler = topMux
	if common.UsesKFPRuntime() {
		handler = loopbackRequestsOnly(handler, kfpRuntimeAllowedOrigins)
	}
	httpServer := &http.Server{
		Addr:    *httpPortFlag,
		Handler: handler,
	}
	if tlsCfg != nil {
		glog.Info("Starting Https Proxy")
	} else {
		glog.Info("Starting Http Proxy")
	}
	// A listener that fails to start must take the process down with a
	// non-zero status, like startRPCServer does. Returning here instead would
	// let main finish its normal shutdown and exit 0, hiding the failure from
	// pod status and restart-based alerting.
	if err := serveHTTPProxy(httpServer, tlsCfg, *tlsCertPath, *tlsCertKeyPath, runBackfill, wg); err != nil {
		glog.Fatalf("Failed to serve HTTP proxy on %s: %v", *httpPortFlag, err)
	}
	glog.Info("Http Proxy stopped")
}

// serveHTTPProxy serves httpServer, over TLS when tlsCfg is set, until it
// stops. A deliberate shutdown is reported as nil; any other reason the
// server stopped, including a listener that never started, is returned.
func serveHTTPProxy(httpServer *http.Server, tlsCfg *tls.Config, certPath, keyPath string, runBackfill func(net.Listener), wg *sync.WaitGroup) error {
	// net/http calls BaseContext after registering the bound listener and
	// preparing TLS. A bind or certificate failure must not start database work.
	httpServer.BaseContext = func(listener net.Listener) context.Context {
		wg.Go(func() { runBackfill(listener) })
		return context.Background()
	}
	var err error
	if tlsCfg != nil {
		httpServer.TLSConfig = tlsCfg
		err = httpServer.ListenAndServeTLS(certPath, keyPath)
	} else {
		err = httpServer.ListenAndServe()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type healthzResponse struct {
	CommitSHA     string `json:"commit_sha"`
	TagName       string `json:"tag_name"`
	MultiUser     bool   `json:"multi_user"`
	PipelineStore string `json:"pipeline_store,omitempty"`
	// Capabilities is absent on older servers, which does not mean unsupported.
	Capabilities map[string]capability `json:"capabilities"`
}

func writeJSONResponse(w http.ResponseWriter, payload any) {
	responseBody, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(responseBody); err != nil {
		glog.Errorf("Failed to write JSON response: %v", err)
	}
}

func newHealthzResponse(pipelineStore string) healthzResponse {
	return healthzResponse{
		CommitSHA:     common.GetStringConfigWithDefault("COMMIT_SHA", "unknown"),
		TagName:       common.GetStringConfigWithDefault("TAG_NAME", "unknown"),
		MultiUser:     common.IsMultiUserMode(),
		PipelineStore: pipelineStore,
		Capabilities:  deploymentCapabilities(),
	}
}

// Keep both paths reserved for uploads. A route with only a POST matcher
// would let the gateway treat other methods as requests for a pipeline by ID.
func requireUploadPOST(upload http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Use POST to upload a pipeline or pipeline version", http.StatusMethodNotAllowed)
			return
		}
		upload(w, r)
	}
}

// buildHTTPRouter constructs the top-level HTTP router with all API routes
// registered. It does not start a listener, making it testable in isolation.
func buildHTTPRouter(handlerDeps HTTPRouterDeps, grpcGatewayHandler http.Handler, pipelineStore string) *mux.Router {
	topMux := mux.NewRouter()
	// Keep legacy routing ahead of the gateway fallback and re-enter the
	// canonical router so all dedicated handlers and middleware are shared.
	topMux.PathPrefix(legacyAPIPath + "/").Handler(legacyAPIHandler(topMux))
	topMux.Path(legacyAPIPath).Handler(legacyAPIHandler(topMux))
	if handlerDeps.ExportTransfer != nil {
		topMux.HandleFunc(canonicalAPIPath+"/transfer/export", handlerDeps.ExportTransfer)
	}
	if handlerDeps.ImportTransfer != nil {
		topMux.HandleFunc(canonicalAPIPath+"/transfer/import", handlerDeps.ImportTransfer)
	}

	// multipart upload is only supported in HTTP. In long term, we should have gRPC endpoints that
	// accept pipeline url for importing.
	// https://github.com/grpc-ecosystem/grpc-gateway/issues/410
	// API v2
	if handlerDeps.CollectRuntimeGarbage != nil {
		topMux.HandleFunc(canonicalAPIPath+runtimeGarbageCollectionPath, handlerDeps.CollectRuntimeGarbage)
	}
	topMux.HandleFunc(canonicalAPIPath+"/pipelines/upload", requireUploadPOST(handlerDeps.UploadPipeline))
	topMux.HandleFunc(canonicalAPIPath+"/pipelines/upload_version", requireUploadPOST(handlerDeps.UploadPipelineVersion))
	topMux.HandleFunc(canonicalAPIPath+"/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, newHealthzResponse(pipelineStore))
	})

	// log streaming is provided via HTTP.
	topMux.HandleFunc(canonicalAPIPath+"/runs/{run_id}/nodes/{node_id}/log", handlerDeps.ReadRunLog).Methods(http.MethodGet)

	// Artifact reading endpoints (implemented with streaming for memory efficiency)
	topMux.HandleFunc(canonicalAPIPath+"/runs/{run_id}/nodes/{node_id}/artifacts/{artifact_name}:read", handlerDeps.ReadArtifact).Methods(http.MethodGet)

	topMux.PathPrefix("/apis/").Handler(clearTagsMiddleware(grpcGatewayHandler))

	// Register a handler for Prometheus to poll.
	// This must be unconditional because grpc_prometheus interceptors and Go
	// runtime metrics are always produced regardless of collectMetricsFlag.
	// The flag only controls the apiserver's per-handler counters.
	topMux.Handle("/metrics", promhttp.Handler())

	return topMux
}

func startWebhook(client ctrlclient.Client, clientNoCahe ctrlclient.Client, wg *sync.WaitGroup) (*http.Server, error) {
	glog.Info("Starting the Kubernetes webhooks...")

	topMux := mux.NewRouter()

	pvValidateWebhook, pvMutateWebhook, err := webhook.NewPipelineVersionWebhook(client, clientNoCahe)
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate the Kubernetes webhook: %v", err)
	}

	topMux.Handle("/webhooks/validate-pipelineversion", pvValidateWebhook)
	topMux.Handle("/webhooks/mutate-pipelineversion", pvMutateWebhook)

	tlsConfig, err := buildTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to build TLS config: %v", err)
	}

	webhookServer := &http.Server{
		Addr:      *webhookPortFlag,
		Handler:   topMux,
		TLSConfig: tlsConfig,
	}

	go func() {
		defer wg.Done()
		certPath, keyPath, useTLS, resolveErr := resolveWebhookTLSPaths(
			*webhookTLSCertPath, *webhookTLSKeyPath,
			*tlsCertPath, *tlsCertKeyPath,
			common.FileExists,
		)
		if resolveErr != nil {
			glog.Fatalf("Failed to resolve webhook TLS paths: %v", resolveErr)
			return
		}

		if !useTLS {
			glog.Warning("TLS certificate/key paths are not set. Starting webhook server without TLS.")
			err = webhookServer.ListenAndServe()
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				glog.Fatalf("Failed to start Kubernetes webhook server: %v", err)
			}
			return
		}

		glog.Info("Starting the Kubernetes webhook with TLS")
		err := webhookServer.ListenAndServeTLS(certPath, keyPath)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			glog.Fatalf("Failed to start the Kubernetes webhook with TLS: %v", err)
		}
	}()

	return webhookServer, nil
}

// resolveWebhookTLSPaths determines which TLS certificate and key paths to use for the
// webhook server. It checks webhook-specific paths first, then falls back to the API server's
// TLS paths. Returns the resolved cert/key paths, whether TLS should be used, and any error.
// The fileExists parameter allows injecting a file-existence checker for testability.
func resolveWebhookTLSPaths(webhookCert, webhookKey, serverCert, serverKey string, fileExists func(string) bool) (certPath, keyPath string, useTLS bool, err error) {
	// Use webhook-specific TLS cert/key if both are specified.
	if webhookCert != "" && webhookKey != "" {
		if !fileExists(webhookCert) || !fileExists(webhookKey) {
			return "", "", false, fmt.Errorf("webhook TLS certificate/key paths are set but files do not exist (cert: %q, key: %q)", webhookCert, webhookKey)
		}
		return webhookCert, webhookKey, true, nil
	}

	// Fall back to the API server's TLS cert/key if both are specified.
	if serverCert != "" && serverKey != "" {
		if !fileExists(serverCert) || !fileExists(serverKey) {
			return "", "", false, fmt.Errorf("API server TLS certificate/key paths are set but files do not exist (cert: %q, key: %q)", serverCert, serverKey)
		}
		return serverCert, serverKey, true, nil
	}

	// No TLS paths configured at all.
	return "", "", false, nil
}

func registerHTTPHandlerFromEndpoint(ctx context.Context, handler RegisterHttpHandlerFromEndpoint, serviceName string, mux *runtime.ServeMux, tlsCfg *tls.Config) error {
	endpoint, err := loopbackEndpoint(*rpcPortFlag)
	if err != nil {
		return err
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32)),
	}
	if tlsCfg != nil {
		opts = []grpc.DialOption{
			grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32)),
		}
	}
	if err := handler(ctx, mux, endpoint, opts); err != nil {
		return fmt.Errorf("failed to register %v handler: %w", serviceName, err)
	}
	return nil
}

// loopbackEndpoint returns the address for reaching this process's own
// listener.
func loopbackEndpoint(listenAddress string) (string, error) {
	host, port, err := net.SplitHostPort(listenAddress)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q; use [host]:port: %w", listenAddress, err)
	}
	switch host {
	case "", "0.0.0.0", "::":
		// Listening on every interface includes loopback.
		host = "localhost"
	}
	return net.JoinHostPort(host, port), nil
}

func initConfig() error {
	// Import environment variable, support nested vars e.g. OBJECTSTORECONFIG_ACCESSKEY
	replacer := strings.NewReplacer(".", "_")
	viper.SetEnvKeyReplacer(replacer)
	viper.AutomaticEnv()
	// We need empty string env var for e.g. KUBEFLOW_USERID_PREFIX.
	viper.AllowEmptyEnv(true)

	// Set configuration file name. The format is auto detected in this case.
	viper.SetConfigName("config")
	viper.AddConfigPath(*configPath)
	if err := viper.ReadInConfig(); err != nil {
		return fmt.Errorf("config file error: %w", err)
	}
	if _, err := common.GetPluginLimitsConfig(); err != nil {
		glog.Fatalf("Invalid plugin limits configuration: %v", err)
	}

	if err := validateServiceAccountAuthorizationMode(); err != nil {
		return err
	}
	if err := common.InitializeWorkflowIdentityMode(); err != nil {
		return err
	}

	// Watch for configuration change
	viper.WatchConfig()
	viper.OnConfigChange(func(e fsnotify.Event) {
		if err := viper.ReadInConfig(); err != nil {
			glog.Errorf("Failed to reload config: %v", err)
		}
		for setting, values := range map[string][2]string{
			common.RuntimeEngine:   {common.GetRuntimeEngine(), common.ConfiguredRuntimeEngine()},
			common.RuntimeExecutor: {common.GetRuntimeExecutor(), common.ConfiguredRuntimeExecutor()},
		} {
			if running, configured := values[0], values[1]; configured != running {
				glog.Errorf("%s was changed from %q to %q. The server keeps running with %q: restart it for the change to take effect",
					setting, running, configured, running)
			}
		}
		if err := common.InitializeWorkflowIdentityMode(); err != nil {
			glog.Fatalf("Invalid workflow identity configuration: %v", err)
		}
		if _, err := common.GetPluginLimitsConfig(); err != nil {
			glog.Fatalf("Invalid plugin limits configuration: %v", err)
		}
		if err := validateServiceAccountAuthorizationMode(); err != nil {
			glog.Fatalf("Invalid service-account authorization configuration: %v", err)
		}
		if err := common.ValidateDriverPodMetadataConfig(); err != nil {
			glog.Fatalf("Invalid driver Pod metadata configuration: %v", err)
		}
	})

	proxy.InitializeConfigWithEnv()

	if err := common.ValidateDriverPodMetadataConfig(); err != nil {
		return fmt.Errorf("driver pod config: %w", err)
	}
	return nil
}

// parseOptionalInt64 parses a string to *int64. Returns nil if the string is empty
// or consists only of whitespace. Negative values are rejected since they are
// invalid for Kubernetes security context fields like runAsUser/runAsGroup.
func parseOptionalInt64(s string) *int64 {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	v, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		glog.Errorf("Failed to parse %q as int64: %v", s, err)
		return nil
	}
	if v < 0 {
		glog.Errorf("Invalid value %d: negative values are not allowed", v)
		return nil
	}
	return &v
}

// parseOptionalBool parses a string to *bool. Returns nil if the string is empty
// or consists only of whitespace. Accepts "true" and "false" (case-insensitive).
func parseOptionalBool(s string) *bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	v, err := strconv.ParseBool(trimmed)
	if err != nil {
		glog.Errorf("Failed to parse %q as bool: %v", s, err)
		return nil
	}
	return &v
}

// parseOptionalString converts a string to *string. Returns nil if the string
// is empty or consists only of whitespace.
func parseOptionalString(s string) *string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// getPVCSpec retrieves the default workspace PersistentVolumeClaimSpec from the config.
// This default is used for workspace PVCs when users do not specify their own configuration.
func getPVCSpec() (*corev1.PersistentVolumeClaimSpec, error) {
	workspaceConfig := viper.Sub(workspaceConfig)
	if workspaceConfig == nil {
		glog.Info("No workspace config found; proceeding without a default PVC spec")
		return nil, nil
	}
	var pvcSpec corev1.PersistentVolumeClaimSpec
	if err := workspaceConfig.UnmarshalKey("volumeclaimtemplatespec", &pvcSpec); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workspace.volumeclaimtemplatespec: %w", err)
	}
	if len(pvcSpec.AccessModes) == 0 || pvcSpec.StorageClassName == nil || *pvcSpec.StorageClassName == "" {
		return nil, fmt.Errorf("invalid workspace.volumeclaimtemplatespec: must specify accessModes and storageClassName")
	}

	return &pvcSpec, nil
}

// registerRPCServices wires the API server's v2 gRPC service implementations
// onto the shared gRPC server.
func registerRPCServices(s *grpc.Server, resourceManager *resource.ResourceManager) {
	ExperimentServer := server.NewExperimentServer(resourceManager, &server.ExperimentServerOptions{CollectMetrics: *collectMetricsFlag})

	PipelineServer := server.NewPipelineServer(resourceManager, &server.PipelineServerOptions{CollectMetrics: *collectMetricsFlag})

	RunServer := server.NewRunServer(resourceManager, &server.RunServerOptions{CollectMetrics: *collectMetricsFlag})

	JobServer := server.NewJobServer(resourceManager, &server.JobServerOptions{CollectMetrics: *collectMetricsFlag})

	ReportServer := server.NewReportServer(resourceManager)

	ArtifactServer := server.NewArtifactServer(resourceManager)

	registrar := compatibleServiceRegistrar{ServiceRegistrar: s}
	apiv2.RegisterAuthServiceServer(registrar, server.NewAuthServer(resourceManager))
	apiv2.RegisterExperimentServiceServer(registrar, ExperimentServer)
	apiv2.RegisterPipelineServiceServer(registrar, PipelineServer)
	apiv2.RegisterRecurringRunServiceServer(registrar, JobServer)
	apiv2.RegisterRunServiceServer(registrar, RunServer)
	apiv2.RegisterReportServiceServer(registrar, ReportServer)
	apiv2.RegisterArtifactServiceServer(registrar, ArtifactServer)
}

func registerGatewayServices(register func(RegisterHttpHandlerFromEndpoint, string)) {
	register(apiv2.RegisterAuthServiceHandlerFromEndpoint, "AuthService")
	register(apiv2.RegisterExperimentServiceHandlerFromEndpoint, "ExperimentService")
	register(apiv2.RegisterPipelineServiceHandlerFromEndpoint, "PipelineService")
	register(apiv2.RegisterRecurringRunServiceHandlerFromEndpoint, "RecurringRunService")
	register(apiv2.RegisterRunServiceHandlerFromEndpoint, "RunService")
	register(apiv2.RegisterReportServiceHandlerFromEndpoint, "ReportService")
	register(apiv2.RegisterArtifactServiceHandlerFromEndpoint, "ArtifactService")
}

func validateServiceAccountAuthorizationMode() error {
	mode, err := common.GetServiceAccountAuthorizationMode()
	if err != nil {
		return err
	}
	if mode == "audit" {
		glog.Warning("KFP_SECURITY_SERVICE_ACCOUNT_MODE=audit: service-account policy denials are allowed; this restores the security exposure addressed by service-account authorization. Migrate to enforce before 3.0.0, when audit mode is planned for removal (https://github.com/kubeflow/pipelines/issues/14367).")
	}
	return nil
}
