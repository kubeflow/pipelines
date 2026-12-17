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

// With the KFP-owned runtime the API server has no Kubernetes,
// Argo Workflows or scheduled-workflow clients. Every API method is classified
// below. A method that is not known to work without those clients is rejected
// before its handler runs, so an operation that has not been ported fails with
// an explanation instead of dereferencing a missing client.

const (
	recurringRunsUnsupported = "Recurring runs need the scheduled-workflow controller of a Kubernetes deployment, which the KFP runtime does not have. Create one-off runs here, or schedule them on a deployment on Kubernetes."
	runRetryUnsupported      = "The KFP runtime cannot retry a run yet. Create a new run instead."
	argoOnly                 = "This operation reports the state of Argo Workflows objects, which the KFP runtime does not create. Nothing needs to call it on this server."
	notPortedYet             = "The KFP runtime does not implement this operation yet. Use a deployment on Kubernetes for it."
)

// refuseToStart ends the process with a reason that the operator can act on:
// a setting of the KFP runtime that cannot be used, or data that this server
// must not execute over. The reason is the last thing the process prints.
// glog.Fatalf would follow it with the stacks of every goroutine, which say
// nothing about a refusal, and whoever started the server, such as "kfp
// local", shows the end of what it printed.
func refuseToStart(format string, arguments ...any) {
	glog.Exitf(format, arguments...)
}

// kfpRuntimeMethods lists the "Service/Method" names that work without
// Kubernetes.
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
	// Reads return what the database holds, which is nothing: no recurring
	// run can be created.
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

// kfpRuntimeUnsupportedMethods maps each rejected "Service/Method" to the
// reason returned to the caller.
var kfpRuntimeUnsupportedMethods = map[string]string{
	"RecurringRunService/CreateRecurringRun":  recurringRunsUnsupported,
	"RecurringRunService/DeleteRecurringRun":  recurringRunsUnsupported,
	"RecurringRunService/DisableRecurringRun": recurringRunsUnsupported,
	"RecurringRunService/EnableRecurringRun":  recurringRunsUnsupported,
	"ReportService/ReportScheduledWorkflow":   argoOnly,
	"ReportService/ReportWorkflow":            argoOnly,
	"RunService/RetryRun":                     runRetryUnsupported,
}

// serviceMethod reduces "/package.Service/Method" to "Service/Method", so the
// canonical and legacy API packages classify alike.
func serviceMethod(fullMethod string) string {
	qualified := strings.TrimPrefix(fullMethod, "/")
	service, method, _ := strings.Cut(qualified, "/")
	if lastDot := strings.LastIndex(service, "."); lastDot >= 0 {
		service = service[lastDot+1:]
	}
	return service + "/" + method
}

// kfpRuntimeRejection returns why a method is rejected under the KFP runtime,
// or "" when it is supported. Unclassified methods are rejected.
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

// validateRuntime reports why this server cannot start on the engine and the
// executor it is configured with. It is asked before anything is set up, so
// that a server which executes no runs itself (Runtime.Worker=external)
// refuses an executor nobody knows as well.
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

// deploymentCapabilities is reported by the health endpoint so that clients
// disable unsupported actions instead of inferring them from the deployment
// type. Discovery does not replace enforcement by the API.
func deploymentCapabilities() map[string]capability {
	recurringRuns, runRetry := capability{Supported: true}, capability{Supported: true}
	if common.UsesKFPRuntime() {
		recurringRuns = capability{Reason: recurringRunsUnsupported}
		runRetry = capability{Reason: runRetryUnsupported}
	}
	return map[string]capability{"recurring_runs": recurringRuns, "run_retry": runRetry}
}

const (
	runtimeStagingRoot         = "Runtime.StagingRoot"
	runtimeDefaultPipelineRoot = "Runtime.DefaultPipelineRoot"
	// runtimeMaxActiveTasks limits the workloads running at once.
	runtimeMaxActiveTasks = "Runtime.MaxActiveTasks"
	// runtimeSubprocessPython is the interpreter the subprocess executor
	// creates each task's virtual environment from; by default python3 on
	// PATH.
	runtimeSubprocessPython = "Runtime.Subprocess.Python"
	// runtimeWorker says where runs are executed: "embedded", the default,
	// is in the API server; "external" is in an independent worker process
	// started with -runtimeWorkerOnly, of which there must be exactly one.
	runtimeWorker = "Runtime.Worker"
	// runtimeAPIServerAddress is the gRPC address of the API server, for an
	// independent worker.
	runtimeAPIServerAddress = "Runtime.APIServerAddress"
	// runtimeWorkspaceRoot holds one directory per run that uses a workspace.
	runtimeWorkspaceRoot = "Runtime.WorkspaceRoot"
	objectStoreLocalRoot = "ObjectStoreConfig.LocalRoot"
	// runtimePollInterval is how often the worker looks for pending runs.
	runtimePollInterval = 2 * time.Second
)

// newKFPRuntimeWorker builds the embedded worker that executes runs with the
// configured executor. It talks to this server's own API, as a driver and
// launcher do in an Argo deployment.
//
// apiEndpoint is the gRPC address of the API server the worker reports task
// results to: this process's own for an embedded worker.
//
// held is this process's claim to the installation, from
// claimKFPRuntimeInstallation.
func newKFPRuntimeWorker(clients *cm.ClientManager, tlsCfg *tls.Config, apiEndpoint string, held *kfpruntime.WorkerLock) (*kfpruntime.Worker, error) {
	localRoot := common.GetStringConfigWithDefault(objectStoreLocalRoot, "")
	stagingRoot := kfpRuntimeStagingRoot()
	workspaceRoot := common.GetStringConfigWithDefault(runtimeWorkspaceRoot, "")
	if workspaceRoot == "" && localRoot != "" {
		workspaceRoot = filepath.Join(filepath.Dir(filepath.Clean(localRoot)), "runtime", "workspaces")
	}
	pipelineRoot := common.GetStringConfigWithDefault(runtimeDefaultPipelineRoot, "")
	if pipelineRoot == "" && localRoot != "" {
		pipelineRoot = "file://" + filepath.ToSlash(filepath.Join(filepath.Clean(localRoot), "v2", "artifacts"))
	}
	if stagingRoot == "" || pipelineRoot == "" || workspaceRoot == "" {
		return nil, fmt.Errorf("the KFP runtime needs a staging directory, a workspace directory and a default pipeline root; set %s, or all of %s, %s and %s",
			objectStoreLocalRoot, runtimeStagingRoot, runtimeWorkspaceRoot, runtimeDefaultPipelineRoot)
	}
	if held == nil {
		// After the configuration is known to be complete: without a
		// staging directory there is nothing to claim, and what is missing
		// is what the operator has to be told.
		return nil, errors.New("the KFP runtime worker needs the claim to its installation, which is taken before the database is opened")
	}
	// Runs without a root of their own store their outputs here. A root that
	// cannot be written to would fail every one of them.
	if err := objectstore.CheckRoot(pipelineRoot); err != nil {
		return nil, fmt.Errorf("the default pipeline root (%s) cannot be used: %w", runtimeDefaultPipelineRoot, err)
	}
	workspaces, err := workspace.NewHostDirectory(workspaceRoot)
	if err != nil {
		return nil, err
	}

	// Local hardware is the limit: by default, one workload per CPU.
	maxActiveTasks := common.GetIntConfigWithDefault(runtimeMaxActiveTasks, goruntime.NumCPU())
	var executor kfpruntimeplugin.WorkloadExecutorPlugin
	switch name := common.GetRuntimeExecutor(); name {
	case docker.ExecutorType:
		var containers *docker.Executor
		containers, err = docker.NewExecutor(docker.Options{StagingRoot: stagingRoot, MaxActiveTasks: &maxActiveTasks})
		if err == nil {
			// Containers write to a workspace as their own user, which this
			// process may not be allowed to delete after.
			workspaces.UseEmptier(containers.EmptyDirectory)
			executor = containers
		}
	case subprocess.ExecutorType:
		executor, err = subprocess.NewExecutor(subprocess.Options{
			StagingRoot:    stagingRoot,
			Python:         common.GetStringConfigWithDefault(runtimeSubprocessPython, ""),
			MaxActiveTasks: &maxActiveTasks,
		})
	default:
		return nil, fmt.Errorf("%s=%q is not a supported executor; use one of: %s", common.RuntimeExecutor, name, strings.Join(executors.Types(), ", "))
	}
	if err != nil {
		return nil, err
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
		// Both built-in executors run on this host, where a directory is
		// all a workspace needs to be.
		WorkspaceProvisioners: []kfpruntimeplugin.WorkspaceProvisionerPlugin{workspaces},
		DefaultPipelineRoot:   pipelineRoot,
		CacheDisabled:         !common.GetBoolConfigWithDefault("CacheEnabled", true),
	})
	if err != nil {
		return nil, err
	}
	return kfpruntime.NewWorker(runs, executor, runCoordinator, runtimePollInterval, kfpruntime.DefaultConcurrentRuns).Holding(held), nil
}

// kfpRuntimeStagingRoot returns the directory the KFP runtime stages tasks
// in, or "" when none is configured.
func kfpRuntimeStagingRoot() string {
	stagingRoot := common.GetStringConfigWithDefault(runtimeStagingRoot, "")
	if localRoot := common.GetStringConfigWithDefault(objectStoreLocalRoot, ""); stagingRoot == "" && localRoot != "" {
		// Beside the artifact root, so staged files and published artifacts
		// share a filesystem.
		stagingRoot = filepath.Join(filepath.Dir(filepath.Clean(localRoot)), "runtime", "staging")
	}
	return stagingRoot
}

// useKFPRuntimeDatabase marks this process as having the installation's
// SQLite database open, before it opens it: see kfpruntime.UseDatabase. It
// returns nil when the KFP runtime is not used or the database is not a file.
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

// holdByName takes a lock whose file is named after where the database is,
// and returns it only if that is still the database's name once it is held.
//
// The name follows the links the database is reached through, and a link
// can go between the moment the name is worked out and the moment the lock
// is taken: whoever deletes an installation's data removes it, under the
// locks of the old name, and lets them go when it is done. A process that
// took one of them just then would hold a lock for a database it does not
// open, and open one that nothing locks. The name is therefore worked out
// again with the lock held, and the lock taken anew if it changed.
//
// A path that has no one name, because its links do not end, is an error
// whenever it is found to be so, also with the lock held: nothing is locked
// by a name the database may not have.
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

// claimKFPRuntimeInstallation takes the lock that a process which executes
// runs holds for as long as it lives: no second worker may execute the runs
// of the installation meanwhile, whatever became of what started this one.
// It returns nil for a process that executes no runs: one that does not use
// the KFP runtime, or an API server whose runs an independent worker
// executes; such a server is covered by useKFPRuntimeDatabase.
//
// It is taken before the database is opened. Whoever deletes an
// installation's data holds this lock while it does, and a process that had
// opened the database first and taken the lock afterwards could come out of
// that with connections to a database that is gone.
func claimKFPRuntimeInstallation(workerOnly bool) (*kfpruntime.WorkerLock, error) {
	if !common.UsesKFPRuntime() {
		return nil, nil
	}
	layout, err := kfpRuntimeWorkerLayout()
	if err != nil {
		return nil, err
	}
	if (layout == embeddedWorker) == workerOnly {
		// An API server without a worker; or a worker asked for beside a
		// server that has one, which is refused where it would start.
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

// exitAfterTermination exits once a termination signal has canceled ctx and
// the worker has let go of its runs.
//
// The servers keep serving after such a signal, which suits a pod: the kubelet
// kills it when its grace period ends. Without a cluster nothing escalates
// the signal, so whatever started the server, a launcher or a service
// manager, would wait for a process that never ends.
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

// garbageCollector is the part of a worker that the garbage collection
// endpoint needs.
type garbageCollector interface {
	CollectGarbage(ctx context.Context) kfpruntime.GarbageReport
}

// collectGarbageHandler serves on-demand garbage collection of the KFP
// runtime: it releases what finished runs still hold and reports what it
// did. collector is nil when this server has no embedded worker.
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

// runIndependentWorker executes runs in this process, without serving the
// API, until ctx is canceled. The API server it works for must not execute
// runs itself, and no other worker may run: nothing yet stops two workers
// from executing the same run.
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
	worker, err := newKFPRuntimeWorker(clients, tlsCfg, endpoint, held)
	if err != nil {
		return err
	}
	glog.Infof("Running as an independent KFP runtime worker for the API server at %s", endpoint)
	return worker.Run(ctx)
}
