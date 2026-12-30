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

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/golang/glog"
	cm "github.com/kubeflow/pipelines/backend/src/apiserver/client_manager"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/kfpruntime"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	kfpruntimeplugin "github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/coordinator"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/docker"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/executors"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/subprocess"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/workspace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The KFP runtime has no Kubernetes clients. Every API method is classified
// below, and unclassified ones are rejected rather than reaching a nil client.

const (
	recurringRunsUnsupported = "Recurring runs need the scheduled-workflow controller of a Kubernetes deployment, which the KFP runtime does not have. Create one-off runs here, or schedule them on a deployment on Kubernetes."
	runRetryUnsupported      = "The KFP runtime cannot retry a run yet. Create a new run instead."
	liveTaskLogsUnsupported  = "On Kubernetes, logs are read by pod, not by task."
	argoOnly                 = "This operation reports the state of Argo Workflows objects, which the KFP runtime does not create. Nothing needs to call it on this server."
	notPortedYet             = "The KFP runtime does not implement this operation yet. Use a deployment on Kubernetes for it."
)

// refuseToStart exits with a reason as the last output, which launchers show.
// glog.Fatalf would bury it in goroutine stacks.
func refuseToStart(format string, arguments ...any) {
	glog.Exitf(format, arguments...)
}

// kfpRuntimeMethods lists the methods that work without Kubernetes.
var kfpRuntimeMethods = map[string]bool{
	"ArtifactService/CreateArtifact":           true,
	"ArtifactService/CreateArtifactsBulk":      true,
	"ArtifactService/CreateArtifactTask":       true,
	"ArtifactService/CreateArtifactTasksBulk":  true,
	"ArtifactService/GetArtifact":              true,
	"ArtifactService/ListArtifacts":            true,
	"ArtifactService/ListArtifactTasks":        true,
	"AuthService/Authorize":                    true,
	"ExperimentService/ArchiveExperiment":      true,
	"ExperimentService/CreateExperiment":       true,
	"ExperimentService/DeleteExperiment":       true,
	"ExperimentService/GetExperiment":          true,
	"ExperimentService/ListExperiments":        true,
	"ExperimentService/UnarchiveExperiment":    true,
	"PipelineService/CreatePipeline":           true,
	"PipelineService/CreatePipelineAndVersion": true,
	"PipelineService/CreatePipelineVersion":    true,
	"PipelineService/DeletePipeline":           true,
	"PipelineService/DeletePipelineVersion":    true,
	"PipelineService/GetPipeline":              true,
	"PipelineService/GetPipelineByName":        true,
	"PipelineService/GetPipelineVersion":       true,
	"PipelineService/ListPipelines":            true,
	"PipelineService/ListPipelineVersions":     true,
	"PipelineService/UpdatePipeline":           true,
	"PipelineService/UpdatePipelineVersion":    true,
	// Reads work: there are simply no recurring runs.
	"RecurringRunService/GetRecurringRun":   true,
	"RecurringRunService/ListRecurringRuns": true,
	"RunService/ArchiveRun":                 true,
	"RunService/CreateRun":                  true,
	"RunService/CreateTask":                 true,
	"RunService/DeleteRun":                  true,
	"RunService/FindCachedTask":             true,
	"RunService/GetRun":                     true,
	"RunService/GetTask":                    true,
	"RunService/ListRuns":                   true,
	"RunService/ListTasks":                  true,
	"RunService/TerminateRun":               true,
	"RunService/UnarchiveRun":               true,
	"RunService/UpdateTask":                 true,
	"RunService/UpdateTasksBulk":            true,
}

// kfpRuntimeUnsupportedMethods maps rejected methods to the reason.
var kfpRuntimeUnsupportedMethods = map[string]string{
	"RecurringRunService/CreateRecurringRun":  recurringRunsUnsupported,
	"RecurringRunService/DeleteRecurringRun":  recurringRunsUnsupported,
	"RecurringRunService/DisableRecurringRun": recurringRunsUnsupported,
	"RecurringRunService/EnableRecurringRun":  recurringRunsUnsupported,
	"ReportService/ReportScheduledWorkflow":   argoOnly,
	"ReportService/ReportWorkflow":            argoOnly,
	"RunService/RetryRun":                     runRetryUnsupported,
}

// serviceMethod drops the package, so canonical and legacy APIs match.
func serviceMethod(fullMethod string) string {
	qualified := strings.TrimPrefix(fullMethod, "/")
	service, method, _ := strings.Cut(qualified, "/")
	if lastDot := strings.LastIndex(service, "."); lastDot >= 0 {
		service = service[lastDot+1:]
	}
	return service + "/" + method
}

// kfpRuntimeRejection returns why a method is rejected, or "".
func kfpRuntimeRejection(fullMethod string) string {
	name := serviceMethod(fullMethod)
	if kfpRuntimeMethods[name] {
		return ""
	}
	if reason, ok := kfpRuntimeUnsupportedMethods[name]; ok {
		return reason
	}
	return notPortedYet
}

// validateRuntime reports why this server cannot start with its engine and
// executor, even if it executes no runs itself.
func validateRuntime() error {
	return common.ValidateRuntime(executors.Types())
}

func kfpRuntimeMessage(operation, reason string) string {
	return fmt.Sprintf("%s is not available on this deployment, which runs pipelines on the KFP runtime (%s=%s). %s",
		operation, common.RuntimeEngine, common.RuntimeEngineKFP, reason)
}

// kfpRuntimeInterceptor rejects methods that need Kubernetes.
func kfpRuntimeInterceptor(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	if reason := kfpRuntimeRejection(info.FullMethod); reason != "" {
		glog.Infof("%v rejected: %s", info.FullMethod, reason)
		return nil, status.Error(codes.Unimplemented, kfpRuntimeMessage(serviceMethod(info.FullMethod), reason))
	}
	return handler(ctx, req)
}

// kfpRuntimeUnsupportedRoute rejects an HTTP-only route that needs Kubernetes.
func kfpRuntimeUnsupportedRoute(operation, reason string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, kfpRuntimeMessage(operation, reason), http.StatusNotImplemented)
	}
}

// capability advertises whether a feature is available on this deployment.
type capability struct {
	Supported bool `json:"supported"`
	// Reason explains an unsupported feature to the user.
	Reason string `json:"reason,omitempty"`
}

// deploymentCapabilities is reported by the health endpoint for clients to
// disable unsupported actions. The API still enforces them.
func deploymentCapabilities() map[string]capability {
	recurringRuns, runRetry := capability{Supported: true}, capability{Supported: true}
	liveTaskLogs := capability{Reason: liveTaskLogsUnsupported}
	if common.UsesKFPRuntime() {
		liveTaskLogs = capability{Supported: true}
		recurringRuns = capability{Reason: recurringRunsUnsupported}
		runRetry = capability{Reason: runRetryUnsupported}
	}
	return map[string]capability{
		"recurring_runs": recurringRuns,
		"run_retry":      runRetry,
		"live_task_logs": liveTaskLogs,
	}
}

const (
	runtimeStagingRoot         = "Runtime.StagingRoot"
	runtimeDefaultPipelineRoot = "Runtime.DefaultPipelineRoot"
	// runtimeMaxActiveTasks limits the workloads running at once.
	runtimeMaxActiveTasks = "Runtime.MaxActiveTasks"
	// runtimeSubprocessPython creates the subprocess executor's virtual
	// environments. Defaults to python3 on PATH.
	runtimeSubprocessPython = "Runtime.Subprocess.Python"
	// runtimeWorker is "embedded" (default) or "external": a single separate
	// process started with -runtimeWorkerOnly.
	runtimeWorker = "Runtime.Worker"
	// runtimeAPIServerAddress is the API server's gRPC address, for an external
	// worker.
	runtimeAPIServerAddress = "Runtime.APIServerAddress"
	// runtimeWorkspaceRoot holds one directory per run that uses a workspace.
	runtimeWorkspaceRoot = "Runtime.WorkspaceRoot"
	objectStoreLocalRoot = "ObjectStoreConfig.LocalRoot"
	// runtimePollInterval is how often the worker looks for pending runs.
	runtimePollInterval = 2 * time.Second
)

// newKFPRuntimeExecutor builds the configured executor. An API server without a
// worker only reads logs with it.
func newKFPRuntimeExecutor() (kfpruntimeplugin.WorkloadExecutorPlugin, error) {
	stagingRoot := kfpRuntimeStagingRoot()
	if stagingRoot == "" {
		return nil, fmt.Errorf("the KFP runtime needs a staging directory; set %s or %s", objectStoreLocalRoot, runtimeStagingRoot)
	}
	// Local hardware is the limit: by default, one workload per CPU.
	maxActiveTasks := common.GetIntConfigWithDefault(runtimeMaxActiveTasks, goruntime.NumCPU())
	switch name := common.GetRuntimeExecutor(); name {
	case docker.ExecutorType:
		return docker.NewExecutor(docker.Options{StagingRoot: stagingRoot, MaxActiveTasks: &maxActiveTasks})
	case subprocess.ExecutorType:
		return subprocess.NewExecutor(subprocess.Options{
			StagingRoot:    stagingRoot,
			Python:         common.GetStringConfigWithDefault(runtimeSubprocessPython, ""),
			MaxActiveTasks: &maxActiveTasks,
		})
	default:
		return nil, fmt.Errorf("%s=%q is not a supported executor; use one of: %s", common.RuntimeExecutor, name, strings.Join(executors.Types(), ", "))
	}
}

// newKFPRuntimeWorker builds a worker that executes runs and reports to the API
// server at apiEndpoint. held is the claim from claimKFPRuntimeInstallation.
func newKFPRuntimeWorker(clients *cm.ClientManager, executor kfpruntimeplugin.WorkloadExecutorPlugin, tlsCfg *tls.Config, apiEndpoint string, held *kfpruntime.WorkerLock) (*kfpruntime.Worker, error) {
	localRoot := common.GetStringConfigWithDefault(objectStoreLocalRoot, "")
	workspaceRoot := common.GetStringConfigWithDefault(runtimeWorkspaceRoot, "")
	if workspaceRoot == "" && localRoot != "" {
		workspaceRoot = filepath.Join(filepath.Dir(filepath.Clean(localRoot)), "runtime", "workspaces")
	}
	pipelineRoot := common.GetStringConfigWithDefault(runtimeDefaultPipelineRoot, "")
	if pipelineRoot == "" && localRoot != "" {
		pipelineRoot = "file://" + filepath.ToSlash(filepath.Join(filepath.Clean(localRoot), "v2", "artifacts"))
	}
	if kfpRuntimeStagingRoot() == "" || pipelineRoot == "" || workspaceRoot == "" {
		return nil, fmt.Errorf("the KFP runtime needs a staging directory, a workspace directory and a default pipeline root; set %s, or all of %s, %s and %s",
			objectStoreLocalRoot, runtimeStagingRoot, runtimeWorkspaceRoot, runtimeDefaultPipelineRoot)
	}
	if held == nil {
		// Checked after the configuration, so that missing settings are
		// reported first.
		return nil, errors.New("the KFP runtime worker needs the claim to its installation, which is taken before the database is opened")
	}
	// An unwritable default root would fail every run that uses it.
	if err := objectstore.CheckRoot(pipelineRoot); err != nil {
		return nil, fmt.Errorf("the default pipeline root (%s) cannot be used: %w", runtimeDefaultPipelineRoot, err)
	}
	workspaces, err := workspace.NewHostDirectory(workspaceRoot)
	if err != nil {
		return nil, err
	}

	if containers, ok := executor.(*docker.Executor); ok {
		// Containers write as their own user, so this process may be unable to
		// delete the files.
		workspaces.UseEmptier(containers.EmptyDirectory)
	}

	apiClient, err := apiclient.New(&apiclient.Config{Endpoint: apiEndpoint}, tlsCfg)
	if err != nil {
		return nil, err
	}
	runs := kfpruntime.NewRuns(clients.RunStore(), clients.RuntimeStore(), clients.Time())
	runCoordinator, err := coordinator.New(coordinator.Options{
		API:      kfpapi.New(apiClient),
		Runs:     runs,
		Executor: executor,
		// Both executors run on this host, so a directory suffices.
		WorkspaceProvisioners: []kfpruntimeplugin.WorkspaceProvisionerPlugin{workspaces},
		DefaultPipelineRoot:   pipelineRoot,
		CacheDisabled:         !common.GetBoolConfigWithDefault("CacheEnabled", true),
	})
	if err != nil {
		return nil, err
	}
	return kfpruntime.NewWorker(runs, executor, runCoordinator, runtimePollInterval, kfpruntime.DefaultConcurrentRuns).Holding(held), nil
}

// kfpRuntimeStagingRoot returns the staging directory, or "" if none is
// configured.
func kfpRuntimeStagingRoot() string {
	stagingRoot := common.GetStringConfigWithDefault(runtimeStagingRoot, "")
	if localRoot := common.GetStringConfigWithDefault(objectStoreLocalRoot, ""); stagingRoot == "" && localRoot != "" {
		// On the same filesystem as the artifact root.
		stagingRoot = filepath.Join(filepath.Dir(filepath.Clean(localRoot)), "runtime", "staging")
	}
	return stagingRoot
}

// useKFPRuntimeDatabase locks the SQLite database for use, before it is opened.
// It returns nil if there is none.
func useKFPRuntimeDatabase() (*kfpruntime.DatabaseUse, error) {
	if !common.UsesKFPRuntime() || common.GetStringConfigWithDefault("DBDriverName", "") != "sqlite" {
		return nil, nil
	}
	database := common.GetStringConfigWithDefault("DBConfig.SQLiteConfig.Path", "")
	if database == "" {
		return nil, nil
	}
	held, err := holdByName(func() (string, error) { return kfpruntime.ResolveDatabaseUsePath(database) }, kfpruntime.UseDatabase)
	if err != nil {
		return nil, fmt.Errorf("the database cannot be told from others by its path, so it is not opened: %w", err)
	}
	return held, nil
}

// holdByName takes a lock named after the database's resolved path, and checks
// that the name is unchanged once it is held.
//
// Otherwise, someone deleting the data could remove a link in between, leaving
// this process with a lock for a database it does not open.
func holdByName[L interface{ Release() }](name func() (string, error), hold func(path string) (L, error)) (L, error) {
	const tries = 3
	var none L
	for try := 1; ; try++ {
		path, err := name()
		if err != nil {
			return none, err
		}
		held, err := hold(path)
		if err != nil {
			return none, err
		}
		again, err := name()
		if err != nil {
			held.Release()
			return none, err
		}
		if again == path {
			return held, nil
		}
		held.Release()
		if try == tries {
			return none, fmt.Errorf("where the database is kept changing while it was being locked (last %q); start again", path)
		}
	}
}

// claimKFPRuntimeInstallation locks out other workers for this process's
// lifetime. It returns nil if this process executes no runs.
//
// It must precede opening the database: whoever deletes the data holds this
// lock, and the database could otherwise vanish after being opened.
func claimKFPRuntimeInstallation(workerOnly bool) (*kfpruntime.WorkerLock, error) {
	if !common.UsesKFPRuntime() {
		return nil, nil
	}
	layout, err := kfpRuntimeWorkerLayout()
	if err != nil {
		return nil, err
	}
	if (layout == embeddedWorker) == workerOnly {
		// No worker here, or a combination that is refused later.
		return nil, nil
	}
	sqliteDatabase := ""
	if common.GetStringConfigWithDefault("DBDriverName", "") == "sqlite" {
		sqliteDatabase = common.GetStringConfigWithDefault("DBConfig.SQLiteConfig.Path", "")
	}
	stagingRoot := kfpRuntimeStagingRoot()
	if sqliteDatabase == "" && stagingRoot == "" {
		// Reported with what else the worker needs, where it is built.
		return nil, nil
	}
	return holdByName(
		func() (string, error) {
			path, err := kfpruntime.ResolveWorkerLockPath(sqliteDatabase, stagingRoot)
			if err != nil {
				return "", fmt.Errorf("the installation cannot be told from others by its paths, so it is not claimed: %w", err)
			}
			return path, nil
		},
		func(path string) (*kfpruntime.WorkerLock, error) {
			return kfpruntime.HoldWorkerLock(path, os.Getenv(kfpruntime.LaunchIDEnv))
		})
}

// exitAfterTermination exits once ctx is canceled and the worker has stopped.
// The servers keep serving after a signal and rely on a kubelet to kill them,
// which is absent here.
func exitAfterTermination(ctx context.Context, workerStopped <-chan struct{}, exit func()) {
	<-ctx.Done()
	<-workerStopped
	exit()
}

const (
	embeddedWorker = "embedded"
	externalWorker = "external"
)

// kfpRuntimeWorkerLayout returns where runs are executed.
func kfpRuntimeWorkerLayout() (string, error) {
	switch layout := common.GetStringConfigWithDefault(runtimeWorker, embeddedWorker); layout {
	case embeddedWorker, externalWorker:
		return layout, nil
	default:
		return "", fmt.Errorf("%s=%q is not a worker layout; use %q or %q", runtimeWorker, layout, embeddedWorker, externalWorker)
	}
}

// garbageCollector is the part of a worker the endpoint needs.
type garbageCollector interface {
	CollectGarbage(ctx context.Context) kfpruntime.GarbageReport
}

// collectGarbageHandler serves on-demand garbage collection. collector is nil
// without an embedded worker.
func collectGarbageHandler(collector garbageCollector) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			http.Error(writer, "garbage collection changes state; use POST", http.StatusMethodNotAllowed)
			return
		}
		if collector == nil {
			http.Error(writer, "this API server has no embedded worker; garbage is collected by the independent worker when it starts", http.StatusNotImplemented)
			return
		}
		report := collector.CollectGarbage(request.Context())
		writer.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(writer).Encode(report); err != nil {
			glog.Errorf("Failed to write the garbage collection report: %v", err)
		}
	}
}

// runIndependentWorker executes runs without serving the API, until ctx is
// canceled. It must be the installation's only worker.
func runIndependentWorker(ctx context.Context, clients *cm.ClientManager, tlsCfg *tls.Config, held *kfpruntime.WorkerLock) error {
	if !common.UsesKFPRuntime() {
		return fmt.Errorf("-runtimeWorkerOnly needs the KFP runtime; set %s=%s and %s", common.RuntimeEngine, common.RuntimeEngineKFP, common.RuntimeExecutor)
	}
	layout, err := kfpRuntimeWorkerLayout()
	if err != nil {
		return err
	}
	if layout != externalWorker {
		return fmt.Errorf("-runtimeWorkerOnly needs %s=%s, set for the API server as well, so that the server does not execute runs too", runtimeWorker, externalWorker)
	}
	endpoint := common.GetStringConfigWithDefault(runtimeAPIServerAddress, "")
	if endpoint == "" {
		return fmt.Errorf("an independent worker needs the API server's gRPC address; set %s, for example to 127.0.0.1:8887", runtimeAPIServerAddress)
	}
	executor, err := newKFPRuntimeExecutor()
	if err != nil {
		return err
	}
	worker, err := newKFPRuntimeWorker(clients, executor, tlsCfg, endpoint, held)
	if err != nil {
		return err
	}
	glog.Infof("Running as an independent KFP runtime worker for the API server at %s", endpoint)
	return worker.Run(ctx)
}
