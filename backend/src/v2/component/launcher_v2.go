// Copyright 2021-2023 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package component

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	wfapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/client_manager"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	_ "github.com/kubeflow/pipelines/backend/src/v2/common/plugins/all"
	"github.com/kubeflow/pipelines/backend/src/v2/config"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"gocloud.dev/blob"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// errNonNumericMetric is returned after a task's valid outputs were queued, so
// callers can still record them before failing the task.
var errNonNumericMetric = errors.New("metrics output values must be numbers")

// errNoRetryIndex means Argo did not number this pod as a retry attempt.
var errNoRetryIndex = errors.New("no retry index suffix")

// argoTemplatePath is where Argo stages the resolved template of the pod, with
// templateDefaults merged in, before it starts the main container.
const argoTemplatePath = "/var/run/argo/template"

type LauncherV2Options struct {
	Namespace         string
	PodName           string
	PodUID            string
	PipelineName      string
	PublishLogs       string
	CachedFingerprint string
	CacheDisabled     bool
	IterationIndex    *int64
	ComponentSpec     *pipelinespec.ComponentSpec
	ImporterSpec      *pipelinespec.PipelineDeploymentConfig_ImporterSpec
	PipelineSpec      *structpb.Struct
	TaskSpec          *pipelinespec.PipelineTaskSpec
	ScopePath         util.ScopePath
	Run               *apiV2.Run
	ParentTask        *apiV2.PipelineTask
	Task              *apiV2.PipelineTask
	// LauncherConfig resolves the kfp-launcher config; nil reads the cluster.
	LauncherConfig config.LauncherConfigLoader
	// PluginDispatcher is optional; when nil, Execute falls back to the
	// globally registered plugin dispatcher. Tests inject a recorder here to
	// assert the driver→launcher OnTaskEnd ownership handoff.
	PluginDispatcher plugins.TaskPluginDispatcher
	// LeaveTaskWhenContextEnds leaves the stored task unchanged, and returns
	// ErrTaskNotRecorded, if ctx ends before the task is recorded. It is for
	// callers that record again, such as the KFP runtime. By default the task
	// is then stored as failed.
	LeaveTaskWhenContextEnds bool
	// ArtifactOperationIDPrefix, if set, gives created artifacts deterministic
	// operation IDs, so that recording a task again reuses them. The KFP
	// runtime sets it, to the attempt ID for tasks with attempts.
	ArtifactOperationIDPrefix string
	// ArtifactsPublished means that the output artifacts and their previews are
	// already in the object store, so their files need not be on this host. The
	// KFP runtime sets it.
	ArtifactsPublished bool
	// Set to true if apiserver is serving over TLS
	MLPipelineTLSEnabled bool
	MLPipelineServerAddress,
	MLPipelineServerPort,
	CaCertPath string
}

type LauncherV2 struct {
	executorInput *pipelinespec.ExecutorInput
	command       string
	args          []string
	options       LauncherV2Options
	clientManager client_manager.ClientManagerInterface
	// Maintaining a cache of opened buckets will minimize
	// the number of calls to the object store, and api server
	openedBucketCache map[string]*blob.Bucket
	launcherConfig    *config.Config
	pipelineSpec      *structpb.Struct
	debugPauseCfg     DebugPauseConfig

	// BatchUpdater collects API updates and flushes them in batches
	// to reduce database round-trips
	batchUpdater *BatchUpdater

	// Dependency interfaces for testing
	fileSystem  FileSystem
	cmdExecutor CommandExecutor
	objectStore ObjectStoreClientInterface
}

type OutputPropagationOptions struct {
	Run          *apiV2.Run
	Task         *apiV2.PipelineTask
	ParentTask   *apiV2.PipelineTask
	ScopePath    util.ScopePath
	PipelineSpec *structpb.Struct
}

// NewLauncherV2 is a factory function that returns an instance of LauncherV2.
func NewLauncherV2(
	executorInputJSON string,
	cmdArgs []string,
	opts *LauncherV2Options,
	clientManager client_manager.ClientManagerInterface,
) (l *LauncherV2, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("failed to create component launcher v2: %w", err)
		}
	}()

	executorInput := &pipelinespec.ExecutorInput{}
	err = protojson.Unmarshal([]byte(executorInputJSON), executorInput)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal executor input: %w", err)
	}
	if len(cmdArgs) == 0 {
		return nil, fmt.Errorf("command and arguments are empty")
	}
	err = opts.validate()
	if err != nil {
		return nil, err
	}

	launcher := &LauncherV2{
		executorInput: executorInput,
		command:       cmdArgs[0],
		args:          cmdArgs[1:],
		options:       *opts,
		clientManager: clientManager,
		batchUpdater:  NewBatchUpdater(),
		// Initialize with production implementations
		fileSystem:        &OSFileSystem{},
		cmdExecutor:       &RealCommandExecutor{},
		openedBucketCache: make(map[string]*blob.Bucket),
		pipelineSpec:      opts.PipelineSpec,
	}

	// Object store is initialized after launcher creation
	launcher.objectStore = NewObjectStoreClient(launcher)
	return launcher, nil
}

// WithFileSystem allows overriding the file system (for testing)
func (l *LauncherV2) WithFileSystem(fs FileSystem) *LauncherV2 {
	l.fileSystem = fs
	return l
}

// WithCommandExecutor allows overriding the command executor (for testing)
func (l *LauncherV2) WithCommandExecutor(executor CommandExecutor) *LauncherV2 {
	l.cmdExecutor = executor
	return l
}

// WithObjectStore allows overriding the object store client (for testing)
func (l *LauncherV2) WithObjectStore(store ObjectStoreClientInterface) *LauncherV2 {
	l.objectStore = store
	return l
}

// stopWaitingArtifacts will create empty files to tell Modelcar sidecar containers to stop. Any errors encountered are
// logged since this is meant as a deferred function at the end of the launcher's execution.
func stopWaitingArtifacts(artifacts map[string]*pipelinespec.ArtifactList) {
	for _, artifactList := range artifacts {
		if len(artifactList.Artifacts) == 0 {
			continue
		}

		// Following the convention of downloadArtifacts in the launcher to only look at the first in the list.
		for _, artifact := range artifactList.Artifacts {
			inputArtifact := artifact

			// This should ideally verify that this is also a model input artifact, but this metadata doesn't seem to
			// be set on inputArtifact.
			if !strings.HasPrefix(inputArtifact.Uri, "oci://") {
				continue
			}

			localPath, err := modelcarLocalPath(inputArtifact.Uri)
			if err != nil {
				continue
			}

			glog.Infof("Stopping Modelcar container for artifact %s", inputArtifact.Uri)

			launcherCompleteFile := strings.TrimSuffix(localPath, "/models") + "/launcher-complete"
			_, err = os.Create(launcherCompleteFile)
			if err != nil {
				glog.Errorf(
					"Failed to stop the artifact %s by creating %s: %v", inputArtifact.Uri, launcherCompleteFile, err,
				)

				continue
			}
		}
	}
}

// Execute orchestrates a full launcher task attempt: it records the executor
// pod on the task, runs executeV2(), finalizes task state, flushes the batched
// task/artifact mutations, and then propagates statuses up the DAG.
func (l *LauncherV2) Execute(ctx context.Context) (executionErr error) {
	defer func() {
		if executionErr != nil {
			executionErr = fmt.Errorf("failed to execute component: %w", executionErr)
		}
	}()

	l.options.Task.Pods = append(l.options.Task.Pods, &apiV2.PipelineTask_TaskPod{
		Name: l.options.PodName,
		Uid:  l.options.PodUID,
		Type: apiV2.PipelineTask_EXECUTOR,
	})

	dispatcher := plugins.TaskPluginDispatcher(plugins.NoOpDispatcher{})
	var executorOutput *pipelinespec.ExecutorOutput
	// Register OnTaskEnd before finalizeExecution so LIFO runs finalization
	// first. That way plugin end observes the definitive KFP task state,
	// including FAILED after persistFailedTaskAfterFinalizationError.
	defer func() {
		taskPluginInfo := &plugins.TaskInfo{Name: l.options.Task.GetName()}
		state := apiV2.PipelineTask_FAILED
		if executionErr == nil {
			state = l.options.Task.GetState()
		}
		// Metrics use declared ExecutorInput artifact types (SDK runtime payloads
		// omit schemaTitle). Parameters are task inputs for reproducibility.
		taskPluginInfo.UpdateTaskInfoWithMetadata(
			state,
			scalarMetricsFromExecutorOutput(l.executorInput.GetOutputs(), executorOutput),
			parameterValuesToInterfaces(l.executorInput.GetInputs().GetParameterValues()),
		)
		if endErr := dispatcher.OnTaskEnd(ctx, taskPluginInfo); endErr != nil {
			glog.Errorf("failed to dispatch task end: %v", endErr)
		}
	}()

	defer func() {
		// Bounded even on the normal path: finalization (batch flush, GetRun,
		// UpdateStatuses, and the FAILED fallback write) must not hang forever on
		// an unresponsive API server. When the launcher ctx is already canceled
		// (e.g. SIGTERM), finalize on a detached context instead, with the same
		// bound, so terminal state still persists after the parent is gone.
		finalizeCtx := ctx
		if ctx.Err() != nil {
			finalizeCtx = context.WithoutCancel(ctx)
		}
		var cancel context.CancelFunc
		finalizeCtx, cancel = context.WithTimeout(finalizeCtx, 30*time.Second)
		defer cancel()
		executionErr = l.finalizeExecution(finalizeCtx, executionErr)
	}()

	defer stopWaitingArtifacts(l.executorInput.GetInputs().GetArtifacts())
	// Close any open buckets in the cache
	defer func() {
		for _, bucket := range l.openedBucketCache {
			_ = bucket.Close()
		}
	}()

	if l.options.PluginDispatcher != nil {
		dispatcher = l.options.PluginDispatcher
	} else {
		var dispatchErr error
		dispatcher, dispatchErr = plugins.GetPluginDispatcher()
		if dispatchErr != nil {
			glog.Errorf("Failed to get plugin dispatcher: %v", dispatchErr)
			dispatcher = plugins.NoOpDispatcher{}
		}
	}
	if taskProps := l.options.Task.GetStatusMetadata().GetCustomProperties(); len(taskProps) > 0 {
		dispatcher.ApplyCustomProperties(structValuesToStringMap(taskProps))
	}

	// Required, not best effort: the defers above are already registered, including the
	// real dispatcher selection, so a write failure here still finalizes the task as
	// FAILED, still notifies the plugin dispatcher of that state, and still fails before
	// any user code below has a chance to run.
	if err := l.persistExecutorPod(ctx); err != nil {
		return fmt.Errorf("failed to record executor pod before execution: %w", err)
	}

	// Fetch Launcher config and initialize KFP API client if not already set (testing mode)
	// Production path: fetch real config and create real client
	launcherConfig, executionErr := config.LoadLauncherConfig(ctx, l.clientManager.K8sClient(), l.options.Namespace)
	if executionErr != nil {
		return fmt.Errorf("failed to get launcher configmap: %w", executionErr)
	}
	l.launcherConfig = launcherConfig

	if executionErr = l.prepareOutputFolders(l.executorInput); executionErr != nil {
		return fmt.Errorf("failed to prepare output folders: %w", executionErr)
	}
	executorOutput, executionErr = l.executeV2(ctx)
	if executionErr != nil {
		return fmt.Errorf("failed to execute component: %w", executionErr)
	}
	l.options.Task.State = apiV2.PipelineTask_SUCCEEDED
	return nil
}

// persistExecutorPod saves the pods recorded on the task, now including this executor pod, before
// any user code runs. The task update at the end of Execute carries the same pods, but a launcher
// that is killed first (OOMKilled, evicted) never gets there, and the API server would then know
// only the driver pod and could not tie the dead executor pod to this task. Required, not best
// effort: a write that silently doesn't happen here reopens exactly the gap this exists to close,
// just with a different trigger (a dead write instead of a dead launcher), so a failure here fails
// the attempt instead of continuing into user code.
func (l *LauncherV2) persistExecutorPod(ctx context.Context) error {
	task := l.options.Task
	if l.clientManager == nil || task.GetTaskId() == "" {
		return nil
	}
	apiClient := l.clientManager.KFPAPIClient()
	if apiClient == nil {
		return nil
	}
	// Bounded on its own timeout: required or not, this write must not hang
	// forever if the API server is unresponsive.
	persistCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := apiClient.UpdateTask(persistCtx, &apiV2.UpdateTaskRequest{
		TaskId: task.GetTaskId(),
		RunId:  task.GetRunId(),
		Task: &apiV2.PipelineTask{
			TaskId: task.GetTaskId(),
			RunId:  task.GetRunId(),
			Pods:   task.GetPods(),
		},
	})
	if err != nil {
		return fmt.Errorf("record executor pod %q on task %s: %w", l.options.PodName, task.GetTaskId(), err)
	}
	return nil
}

func (l *LauncherV2) finalizeExecution(ctx context.Context, executionErr error) error {
	if executionErr != nil {
		l.options.Task.State = apiV2.PipelineTask_FAILED
		if l.options.Task.StatusMetadata == nil {
			l.options.Task.StatusMetadata = &apiV2.PipelineTask_StatusMetadata{}
		}
		l.options.Task.StatusMetadata.Message = executionErr.Error()
	}
	l.options.Task.EndTime = timestamppb.New(time.Now())
	// The final write replaces StatusMetadata wholesale, and a nil metadata
	// means "leave unchanged" to the task store - so pause keys must be
	// written in their cleared state on the in-memory copy, not merely
	// deleted, or a stale barrier published before a lost best-effort
	// ClearBarrier would outlive the task.
	if l.debugPauseCfg.Enabled() {
		l.options.Task.StatusMetadata = clearDebugPauseProperties(l.options.Task.StatusMetadata)
	}
	l.batchUpdater.QueueTaskUpdate(l.options.Task)

	if flushErr := l.batchUpdater.Flush(ctx, l.clientManager.KFPAPIClient()); flushErr != nil {
		return l.persistFailedTaskAfterFinalizationError(
			ctx,
			executionErr,
			fmt.Errorf("failed to flush batch updates: %w", flushErr),
		)
	}

	fullView := apiV2.GetRunRequest_FULL
	refreshedRun, getRunErr := l.clientManager.KFPAPIClient().GetRun(ctx, &apiV2.GetRunRequest{
		RunId: l.options.Run.GetRunId(),
		View:  &fullView,
	})
	if getRunErr != nil {
		return l.persistFailedTaskAfterFinalizationError(
			ctx,
			executionErr,
			fmt.Errorf("failed to refresh run before status propagation: %w", getRunErr),
		)
	}
	l.options.Run = refreshedRun
	if updateStatusErr := l.clientManager.KFPAPIClient().UpdateStatuses(
		ctx,
		l.options.Run,
		l.pipelineSpec,
		l.options.Task,
	); updateStatusErr != nil {
		return l.persistFailedTaskAfterFinalizationError(
			ctx,
			executionErr,
			fmt.Errorf("failed to update statuses: %w", updateStatusErr),
		)
	}
	return executionErr
}

// persistFailedTaskAfterFinalizationError forces the task to FAILED after a
// post-success finalization step fails so callers do not leave SUCCEEDED state
// persisted when GetRun/UpdateStatuses (or the batch flush) cannot complete.
func (l *LauncherV2) persistFailedTaskAfterFinalizationError(
	ctx context.Context,
	executionErr error,
	finalizationErr error,
) error {
	if l.options.LeaveTaskWhenContextEnds && ctx.Err() != nil {
		// The caller ran out of time and will record the task again.
		return errors.Join(executionErr, finalizationErr, ErrTaskNotRecorded)
	}
	l.options.Task.State = apiV2.PipelineTask_FAILED
	executionErr = errors.Join(executionErr, finalizationErr)
	if l.options.Task.StatusMetadata == nil {
		l.options.Task.StatusMetadata = &apiV2.PipelineTask_StatusMetadata{}
	}
	l.options.Task.StatusMetadata.Message = finalizationErr.Error()
	// A fresh, detached timeout: ctx may already be at or near its deadline after the
	// finalization step that just failed, and FAILED state persisting is the one thing
	// this fallback exists to do, so it gets its own budget rather than whatever is left.
	parent := context.WithoutCancel(ctx)
	if l.options.LeaveTaskWhenContextEnds {
		// The caller records again whatever its context cuts short.
		parent = ctx
	}
	fallbackCtx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	_, updateTaskErr := l.clientManager.KFPAPIClient().UpdateTask(fallbackCtx, &apiV2.UpdateTaskRequest{
		TaskId: l.options.Task.GetTaskId(),
		Task:   l.options.Task,
		RunId:  l.options.Task.GetRunId(),
	})
	if updateTaskErr != nil {
		return errors.Join(executionErr, fmt.Errorf("failed to persist task after finalization failure: %w", updateTaskErr), ErrTaskNotRecorded)
	}
	return executionErr
}

// ErrTaskNotRecorded means the task's final state was not stored, so the task
// typically still reads as running. With any other error, a final state was
// stored.
var ErrTaskNotRecorded = errors.New("the task's final state was not recorded")

func (l *LauncherV2) Info() string {
	content, err := protojson.Marshal(l.executorInput)
	if err != nil {
		content = []byte("{}")
	}
	return strings.Join([]string{
		"launcher info:",
		fmt.Sprintf("executorInput=%s\n", prettyPrint(string(content))),
	}, "\n")
}

func (o *LauncherV2Options) validate() error {
	empty := func(s string) bool { return len(s) == 0 }
	err := func(s string) error { return fmt.Errorf("invalid launcher options: must specify %s", s) }
	if empty(o.Namespace) {
		return err("Namespace")
	}
	if empty(o.PodName) {
		return err("PodName")
	}
	if empty(o.PodUID) {
		return err("PodUID")
	}
	if o.PipelineName == "" {
		return err("PipelineName")
	}
	if o.PipelineSpec == nil {
		return err("PipelineSpec")
	}
	return nil
}

// executeV2 runs the v2-engine launcher flow for a single task attempt.
//
// It first resolves command and argument placeholders against the current
// ExecutorInput, replacing template strings such as parameter, artifact, and
// task-context references with the concrete runtime values for this task. It
// then invokes execute() to run the user container logic, reads any output
// parameters written to the expected local files, uploads declared output
// artifacts to object storage, updates the task's recorded outputs, flushes the
// queued API mutations, and finally propagates the resulting outputs up the DAG.
func (l *LauncherV2) executeV2(ctx context.Context) (*pipelinespec.ExecutorOutput, error) {
	attemptStart := time.Now()
	// Parsed once so every pause path - barriers below and finalization -
	// shares one config; env values cannot change mid-execution anyway.
	l.debugPauseCfg = NewDebugPauseConfigFromEnv()
	qualifyExecutorLogsForRetry(ctx, l.executorInput, l.options.PublishLogs, l.options.Namespace, l.clientManager.K8sClient(), l.options.PodName, l.options.PodUID)

	// Populate component defaults for placeholders without mutating the original
	// executor input used by the rest of the launcher flow.
	executorInputWithDefault, err := AddDefaultParams(l.executorInput, l.options.ComponentSpec)
	if err != nil {
		return nil, err
	}

	// Fill in placeholders with runtime values.
	compiledCmd, compiledArgs, err := CompileCmdAndArgs(executorInputWithDefault, l.command, l.args)
	if err != nil {
		return nil, err
	}

	if l.debugPauseCfg.Enabled() {
		signaler := NewKFPAPIPauseSignaler(l.clientManager.KFPAPIClient(), l.options.Run.GetRunId(), l.options.Task.GetTaskId())
		if l.debugPauseCfg.Before {
			if err := Pause(ctx, signaler, DebugPauseBarrierBefore, l.debugPauseCfg); err != nil {
				return nil, fmt.Errorf("debug pause before execution: %w", err)
			}
		}
	}

	executorOutput, execErr := l.execute(ctx, compiledCmd, compiledArgs)

	if l.debugPauseCfg.Enabled() {
		signaler := NewKFPAPIPauseSignaler(l.clientManager.KFPAPIClient(), l.options.Run.GetRunId(), l.options.Task.GetTaskId())
		if barrier := BarrierForError(l.debugPauseCfg, execErr != nil); barrier != debugPauseBarrierNone {
			if pauseErr := Pause(ctx, signaler, barrier, l.debugPauseCfg); pauseErr != nil {
				// A pause-after/on_error timeout or cancellation is reported
				// as the task's failure reason, but must never mask a real
				// execution error that already happened - execErr, if any,
				// takes precedence.
				if execErr == nil {
					execErr = fmt.Errorf("debug pause after execution: %w", pauseErr)
				} else {
					glog.Warningf("debug pause after execution also failed, but preserving original execution error: %v", pauseErr)
				}
			}
		}
	}

	if execErr != nil {
		if uploadErr := l.uploadExecutorLogsArtifact(ctx); uploadErr != nil {
			return nil, fmt.Errorf("failed to execute component: %w (executor log upload failed: %v)", execErr, uploadErr)
		}
		return nil, execErr
	}

	// collectOutputParameters() stays at the executeV2() layer because it is part
	// of the KFP v2 output contract, not the lower-level command runner.
	// execute() is responsible for invoking user code and reading output metadata,
	// while this step fills in any declared output parameters that were written to
	// their expected files but not explicitly reported in output_metadata.json.
	err = l.collectOutputParameters(executorOutput)
	if err != nil {
		return nil, err
	}

	mayBeRetried := func() bool { return l.failedAttemptMayBeRetried(ctx, attemptStart) }
	if err = l.publishOutputs(ctx, executorOutput, mayBeRetried); err != nil {
		return nil, err
	}

	return executorOutput, nil
}

// publishOutputs uploads the output artifacts, and records them and the output
// parameters on the task and up the DAG.
//
// A non-numeric metric fails the task, but its valid outputs are kept unless
// mayBeRetried reports that another attempt may follow.
func (l *LauncherV2) publishOutputs(ctx context.Context, executorOutput *pipelinespec.ExecutorOutput, mayBeRetried func() bool) error {
	// Upload artifacts from local disk to remote store.
	err := l.uploadOutputArtifactsWithRetry(ctx, executorOutput)
	metricErr := err
	if err != nil && (!errors.Is(err, errNonNumericMetric) || mayBeRetried()) {
		// A later attempt adds to this task's artifact links instead of
		// replacing them, so only the last attempt may register outputs.
		l.batchUpdater.clearArtifacts()
		return err
	}

	// Update task outputs for parameters before propagation
	if executorOutput != nil && len(executorOutput.GetParameterValues()) > 0 {
		params := make([]*apiV2.PipelineTask_InputOutputs_IOParameter, 0, len(executorOutput.GetParameterValues()))
		for key, val := range executorOutput.GetParameterValues() {
			param := &apiV2.PipelineTask_InputOutputs_IOParameter{
				ParameterKey: key,
				Type:         apiV2.IOType_OUTPUT,
				Value:        val,
				Producer: &apiV2.IOProducer{
					// Producer TaskName must be the canonical DAG task key, not DisplayName.
					TaskName: l.options.Task.GetName(),
				}}
			if l.options.IterationIndex != nil {
				param.Producer.Iteration = l.options.IterationIndex
				param.Type = apiV2.IOType_ITERATOR_OUTPUT
			}
			params = append(params, param)
		}

		l.options.Task.Outputs = &apiV2.PipelineTask_InputOutputs{Parameters: params}
		// Queue task update instead of executing immediately. After a metric
		// error finalizeExecution queues this same task, and a second update
		// would append the parameters twice.
		if metricErr == nil {
			l.batchUpdater.QueueTaskUpdate(l.options.Task)
		}
	}

	// finalizeExecution persists the valid outputs and marks the task FAILED.
	if metricErr != nil {
		return metricErr
	}

	// Flush artifacts and task parameter updates BEFORE propagation
	// This ensures that when propagateOutputsUpDAG refreshes the task,
	// the artifacts will exist in the API and can be propagated up the DAG
	if err = l.batchUpdater.Flush(ctx, l.clientManager.KFPAPIClient()); err != nil {
		return fmt.Errorf("failed to flush artifacts before propagation: %w", err)
	}

	// Propagate outputs up the DAG hierarchy for parents that declare these outputs
	err = l.propagateOutputsUpDAG(ctx)
	if err != nil {
		return err
	}

	// Flush propagation updates (artifact-tasks and parent task parameter updates)
	// so that propagated outputs are visible to subsequent driver calls
	if err = flushPropagationUpdates(
		ctx,
		l.options.Run.GetRunId(),
		l.clientManager.KFPAPIClient(),
		l.batchUpdater,
	); err != nil {
		return err
	}

	return nil
}

// RecordExecution records the outcome of a component that ran outside this
// process, as Execute does after the component exits. executionErr is the
// component's failure, if any. Use WithObjectStore if the artifacts are already
// published.
//
// It returns the component's failure even when that was recorded. Use
// errors.Is(err, ErrTaskNotRecorded) to tell whether the final state was
// stored.
func (l *LauncherV2) RecordExecution(ctx context.Context, executorOutput *pipelinespec.ExecutorOutput, executionErr error) error {
	if executionErr == nil {
		if executorOutput == nil {
			executorOutput = &pipelinespec.ExecutorOutput{}
		}
		// What is recorded here is the task's outcome: no attempt follows it.
		executionErr = l.publishOutputs(ctx, executorOutput, func() bool { return false })
	} else if uploadErr := l.uploadExecutorLogsArtifact(ctx); uploadErr != nil {
		// As in Execute, a failed component still gets its log recorded.
		executionErr = fmt.Errorf("%w (executor log upload failed: %v)", executionErr, uploadErr)
	}
	if executionErr == nil {
		l.options.Task.State = apiV2.PipelineTask_SUCCEEDED
	}
	return l.finalizeExecution(ctx, executionErr)
}

// collectOutputParameters collect output parameters from local disk and add them
// to executor output.
func (l *LauncherV2) collectOutputParameters(executorOutput *pipelinespec.ExecutorOutput) error {
	if executorOutput.ParameterValues == nil {
		executorOutput.ParameterValues = make(map[string]*structpb.Value)
	}
	outputParameters := executorOutput.GetParameterValues()
	for name, param := range l.executorInput.GetOutputs().GetParameters() {
		_, ok := outputParameters[name]
		if ok {
			// If the output parameter was already specified in output metadata file,
			// we don't need to collect it from file, because output metadata file has
			// the highest priority.
			continue
		}
		paramSpec, ok := l.options.ComponentSpec.GetOutputDefinitions().GetParameters()[name]
		if !ok {
			return fmt.Errorf("failed to find output parameter name=%q in component spec", name)
		}
		msg := func(err error) error {
			return fmt.Errorf("failed to read output parameter name=%q type=%q path=%q: %w", name, paramSpec.GetParameterType(), param.GetOutputFile(), err)
		}
		b, err := l.fileSystem.ReadFile(param.GetOutputFile())
		if err != nil {
			return msg(err)
		}
		value, err := TextToPbValue(string(b), paramSpec.GetParameterType())
		if err != nil {
			return msg(err)
		}
		outputParameters[name] = value
	}
	return nil
}

func prettyPrint(jsonStr string) string {
	var prettyJSON bytes.Buffer
	err := json.Indent(&prettyJSON, []byte(jsonStr), "", "  ")
	if err != nil {
		return jsonStr
	}
	return prettyJSON.String()
}

const OutputMetadataFilepath = "/tmp/kfp_outputs/output_metadata.json"

// We overwrite this as a DI mechanism for testing getLogWriter.
var osCreateFunc = os.Create

// qualifyExecutorLogsURI gives every executor pod an immutable log location.
// Manual retry can retain the successful driver and reuse its output prefix and
// automatic retry index, but Kubernetes assigns the new executor a fresh UID.
// Keep the executor-logs-N basename for clients that identify log artifacts by it.
func qualifyExecutorLogsURI(artifacts map[string]*pipelinespec.ArtifactList, retryIndex, podUID string) {
	if retryIndex == "" || podUID == "" {
		return
	}
	logsArtifactList, ok := artifacts["executor-logs"]
	if !ok || logsArtifactList == nil || len(logsArtifactList.Artifacts) != 1 {
		return
	}
	art := logsArtifactList.Artifacts[0]
	if art == nil {
		return
	}
	art.Uri = executorLogAttemptPath(art.Uri, retryIndex, podUID)
	if art.CustomPath != nil && *art.CustomPath != "" {
		*art.CustomPath = executorLogAttemptPath(*art.CustomPath, retryIndex, podUID)
	}
}

// executorLogAttemptPath qualifies a driver-provisioned URI or local path once.
func executorLogAttemptPath(pathOrURI, retryIndex, podUID string) string {
	if pathOrURI == "" {
		return pathOrURI
	}
	separator := strings.LastIndex(pathOrURI, "/")
	parent, name := pathOrURI[:separator+1], pathOrURI[separator+1:]
	attemptDirectory := "attempts/" + podUID + "/"
	if !strings.HasSuffix(parent, attemptDirectory) {
		parent += attemptDirectory
	}
	suffix := "-" + retryIndex
	if !strings.HasSuffix(name, suffix) {
		name += suffix
	}
	return parent + name
}

// qualifyExecutorLogsForRetry resolves the current retry attempt and updates the
// executor-logs artifact before placeholder compilation so downstream paths stay aligned.
func qualifyExecutorLogsForRetry(
	ctx context.Context,
	executorInput *pipelinespec.ExecutorInput,
	publishLogs string,
	namespace string,
	k8sClient kubernetes.Interface,
	podName string,
	podUID string,
) {
	if publishLogs != "true" {
		return
	}

	retryIndex := os.Getenv(EnvRetryIndex)
	if retryIndex == "" && podName != "" && k8sClient != nil && namespace != "" {
		if idx, err := retryIndexFromPodAnnotation(ctx, k8sClient, namespace, podName); err == nil {
			retryIndex = idx
		} else {
			glog.Warningf("Could not determine retry index from pod annotation, defaulting to 0: %v", err)
		}
	}
	if retryIndex == "" {
		retryIndex = "0"
	}
	qualifyExecutorLogsURI(executorInput.GetOutputs().GetArtifacts(), retryIndex, podUID)
}

// retryIndexFromPodAnnotation reads the Argo node-name annotation on the current
// pod and parses the 0-based retry index from it. Argo encodes the index as a
// parenthesised suffix on the node name, e.g. "…executor(3)". This provides a
// fallback when the KFP_RETRY_INDEX env var (set via {{retries}} in the Argo
// template) is unavailable, which is the case when an older API server that
// does not yet inject KFP_RETRY_INDEX is in use.
func retryIndexFromPodAnnotation(ctx context.Context, k8sClient kubernetes.Interface, namespace, podName string) (string, error) {
	pod, err := k8sClient.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get pod %s/%s: %w", namespace, podName, err)
	}
	nodeName, ok := pod.Annotations["workflows.argoproj.io/node-name"]
	if !ok {
		return "", fmt.Errorf("pod %s/%s has no argo node-name annotation", namespace, podName)
	}
	open := strings.LastIndex(nodeName, "(")
	close := len(nodeName) - 1
	// A numbered parent DAG also leaves an index in the name, so only a
	// trailing one belongs to this pod.
	if open < 0 || !strings.HasSuffix(nodeName, ")") {
		return "", fmt.Errorf("argo node-name %q: %w", nodeName, errNoRetryIndex)
	}
	index := nodeName[open+1 : close]
	if _, err := strconv.Atoi(index); err != nil {
		return "", fmt.Errorf("argo node-name %q retry index %q is not an integer: %w", nodeName, index, err)
	}
	return index, nil
}

// getLogWriter returns an io.Writer that can either be single-channel to stdout
// or dual-channel to stdout AND a log file based on the URI of a log artifact
// in the supplied ArtifactList. Downstream, the resulting log file gets
// uploaded to the object store.
func getLogWriter(artifacts map[string]*pipelinespec.ArtifactList) (writer io.Writer) {
	logsArtifactList, ok := artifacts["executor-logs"]

	if !ok || len(logsArtifactList.Artifacts) != 1 {
		return os.Stdout
	}

	logURI := logsArtifactList.Artifacts[0].Uri
	logFilePath, err := LocalPathForURI(logURI)
	if err != nil {
		glog.Errorf("Error converting log artifact URI, %s, to file path.", logURI)
		return os.Stdout
	}

	logFile, err := osCreateFunc(logFilePath)
	if err != nil {
		glog.Errorf("Error creating logFilePath, %s.", logFilePath)
		return os.Stdout
	}

	return io.MultiWriter(os.Stdout, logFile)
}

// ExecuteForTesting is a test-only method that executes the launcher with mocked dependencies.
// It runs the full execution flow including artifact uploads but uses the provided mock dependencies.
// This method should only be used in tests.
func (l *LauncherV2) ExecuteForTesting(ctx context.Context) (*pipelinespec.ExecutorOutput, error) {
	return l.executeV2(ctx)
}

func PropagateOutputsUpDAGForTask(
	ctx context.Context,
	opts OutputPropagationOptions,
	clientManager client_manager.ClientManagerInterface,
) error {
	batchUpdater := NewBatchUpdater()
	apiClient := clientManager.KFPAPIClient()
	if err := propagateOutputsUpDAG(ctx, opts, apiClient, batchUpdater); err != nil {
		return err
	}
	return flushPropagationUpdates(ctx, opts.Run.GetRunId(), apiClient, batchUpdater)
}

// flushPropagationUpdates reconciles links from prior launcher attempts before
// inserting the current propagation batch. The artifact-task store enforces a
// strict UniqueLink constraint, while task hydration intentionally includes
// artifacts produced by earlier attempts.
func flushPropagationUpdates(
	ctx context.Context,
	runID string,
	apiClient kfpapi.API,
	batchUpdater *BatchUpdater,
) error {
	if err := batchUpdater.OmitArtifactTasksAlreadyPresentOnTasks(ctx, apiClient, runID); err != nil {
		return fmt.Errorf("failed to reconcile propagation artifact links: %w", err)
	}
	if err := batchUpdater.Flush(ctx, apiClient); err != nil {
		return fmt.Errorf("failed to flush propagation updates: %w", err)
	}
	return nil
}

// ObjectStoreDependencies interface implementation for LauncherV2

func (l *LauncherV2) GetOpenedBucketCache() map[string]*blob.Bucket {
	return l.openedBucketCache
}

func (l *LauncherV2) SetOpenedBucket(key string, bucket *blob.Bucket) {
	l.openedBucketCache[key] = bucket
}

func (l *LauncherV2) GetLauncherConfig() *config.Config {
	return l.launcherConfig
}

func (l *LauncherV2) GetK8sClient() kubernetes.Interface {
	return l.clientManager.K8sClient()
}

func (l *LauncherV2) GetNamespace() string {
	return l.options.Namespace
}

func structValuesToStringMap(properties map[string]*structpb.Value) map[string]string {
	if len(properties) == 0 {
		return nil
	}
	values := make(map[string]string, len(properties))
	for key, value := range properties {
		text, err := util.PBValueToText(value)
		if err != nil {
			glog.Warningf("failed to convert task custom property %q to text: %v", key, err)
			continue
		}
		values[key] = text
	}
	return values
}

func parameterValuesToInterfaces(parameterValues map[string]*structpb.Value) map[string]interface{} {
	if len(parameterValues) == 0 {
		return nil
	}
	values := make(map[string]interface{}, len(parameterValues))
	for key, value := range parameterValues {
		if value == nil {
			continue
		}
		values[key] = value.AsInterface()
	}
	return values
}

// scalarMetricsFromExecutorOutput reads metric values from runtime ExecutorOutput
// metadata, matching ports by name/index against declared ExecutorInput outputs.
// Declared types are authoritative because the Python SDK omits schemaTitle in
// runtime artifact payloads.
func scalarMetricsFromExecutorOutput(
	declaredOutputs *pipelinespec.ExecutorInput_Outputs,
	executorOutput *pipelinespec.ExecutorOutput,
) map[string]float64 {
	if declaredOutputs == nil {
		return nil
	}
	metrics := make(map[string]float64)
	for artifactKey, artifactList := range declaredOutputs.GetArtifacts() {
		for index, declared := range artifactList.GetArtifacts() {
			if declared == nil || declared.GetType().GetSchemaTitle() != "system.Metrics" {
				continue
			}
			meta := declared.GetMetadata()
			if executorOutput != nil {
				if list, ok := executorOutput.GetArtifacts()[artifactKey]; ok && len(list.GetArtifacts()) > index {
					if runtimeArtifact := list.GetArtifacts()[index]; runtimeArtifact != nil && runtimeArtifact.GetMetadata() != nil {
						meta = runtimeArtifact.GetMetadata()
					}
				}
			}
			if meta == nil {
				continue
			}
			for key, value := range meta.GetFields() {
				numberValue, ok := value.Kind.(*structpb.Value_NumberValue)
				if !ok {
					continue
				}
				metrics[key] = numberValue.NumberValue
			}
		}
	}
	if len(metrics) == 0 {
		return nil
	}
	return metrics
}

// execute downloads input artifacts, prepares the execution environment,
// executes the end user code, and returns the outputs.
func (l *LauncherV2) execute(
	ctx context.Context,
	cmd string,
	args []string,
) (*pipelinespec.ExecutorOutput, error) {

	// Used for local debugging.
	customOutputFile := os.Getenv("KFP_OUTPUT_FILE")
	if customOutputFile != "" {
		return l.getExecutorOutputFile(customOutputFile)
	}

	// Configure the CA bundle before artifact downloads initialize object store clients.
	if l.options.CaCertPath != "" {
		var caBundleTmpPath string
		var err error
		if caBundleTmpPath, err = compileTempCABundleWithCustomCA(l.options.CaCertPath); err != nil {
			return nil, err
		}

		err = os.Setenv("REQUESTS_CA_BUNDLE", caBundleTmpPath)
		if err != nil {
			glog.Errorf("Error setting REQUESTS_CA_BUNDLE environment variable, %s", err.Error())
		}
		err = os.Setenv("AWS_CA_BUNDLE", caBundleTmpPath)
		if err != nil {
			glog.Errorf("Error setting AWS_CA_BUNDLE environment variable, %s", err.Error())
		}
		err = os.Setenv("SSL_CERT_FILE", caBundleTmpPath)
		if err != nil {
			glog.Errorf("Error setting SSL_CERT_FILE environment variable, %s", err.Error())
		}
	}

	if err := l.downloadArtifacts(ctx); err != nil {
		return nil, err
	}

	if err := l.prepareOutputFolders(l.executorInput); err != nil {
		return nil, err
	}

	var writer io.Writer
	if l.options.PublishLogs == "true" {
		writer = getLogWriter(l.executorInput.Outputs.GetArtifacts())
	} else {
		writer = os.Stdout
	}

	defer glog.Flush()

	// Execute end user code using the command executor interface.
	if err := l.cmdExecutor.Run(ctx, cmd, args, os.Stdin, writer, writer); err != nil {
		return nil, err
	}

	return l.getExecutorOutputFile(l.executorInput.GetOutputs().GetOutputFile())
}

// Create a temp file that contains the system CA bundle (and custom CA if it has been mounted).
func compileTempCABundleWithCustomCA(customCAPath string) (string, error) {
	// Possible certificate files; stop after finding one. List from https://go.dev/src/crypto/x509/root_linux.go
	var systemCAs = []string{
		"/etc/ssl/certs/ca-certificates.crt",
		"/etc/pki/tls/certs/ca-bundle.crt",
		"/etc/ssl/ca-bundle.pem",
		"/etc/pki/tls/cacert.pem",
		"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
		"/etc/ssl/cert.pem",
	}
	sslCertFilePath := os.Getenv("SSL_CERT_FILE")
	// If SSL_CERT_FILE is set to a different value than the custom CA path, append it to the beginning of the systemCAs slice.
	if sslCertFilePath != "" && sslCertFilePath != customCAPath {
		systemCAs = append([]string{sslCertFilePath}, systemCAs...)
	}
	tmpCaBundle, err := os.CreateTemp("", "ca-bundle-*.crt")
	if err != nil {
		return "", err
	}
	var systemCaBundle []byte
	for _, file := range systemCAs {
		systemCaBundle, err = os.ReadFile(file)
		if err != nil {
			glog.Errorf("Error reading CA bundle file, %s.", err)
		}
		// Once a non-nil system CA file is found, break.
		if systemCaBundle != nil {
			break
		}
	}
	// Append mounted custom CA cert to System CA bundle.
	customCa, err := os.ReadFile(customCAPath)
	if err != nil {
		return "", err
	}
	systemCaBundle = append(systemCaBundle, customCa...)
	_, err = tmpCaBundle.Write(systemCaBundle)
	if err != nil {
		return "", err
	}
	// Update temp file permissions to 444 (read-only).
	err = tmpCaBundle.Chmod(0444)
	if err != nil {
		return "", err
	}
	// Return filepath for tmpCaBundle
	return tmpCaBundle.Name(), nil
}

// uploadOutputArtifacts iterates over all the Artifacts retrieved from the
// executor output and uploads them to the object store and registers them
// with the KFP API.
func (l *LauncherV2) uploadOutputArtifacts(
	ctx context.Context,
	executorOutput *pipelinespec.ExecutorOutput,
) error {
	// After successful execution and uploads, record outputs in KFP API
	// Create artifactsMap for each output port
	artifactsMap := map[string][]*apiV2.Artifact{}
	var nonNumeric []string
	// Each artifact's operation ID, if it is given one.
	operationIDs := map[*apiV2.Artifact]string{}
	for artifactKey, artifactList := range l.executorInput.GetOutputs().GetArtifacts() {
		artifactsMap[artifactKey] = []*apiV2.Artifact{}
		for index, outputArtifact := range artifactList.Artifacts {
			glog.Infof("outputArtifact in uploadOutputArtifacts call: %s", outputArtifact.Name)
			// Keep executor-logs launcher-managed so retry-qualified paths cannot
			// be overwritten by executor-reported placeholder metadata.
			if artifactKey != "executor-logs" {
				// Merge executor output artifact info with executor input.
				if list, ok := executorOutput.Artifacts[artifactKey]; ok && len(list.Artifacts) > index {
					MergeRuntimeArtifacts(list.Artifacts[index], outputArtifact)
				}
			}

			artifactType, schemaTitleForMetadata, err := inferArtifactType(outputArtifact.GetType())
			if err != nil {
				return fmt.Errorf("failed to infer artifact type for port %s: %w", artifactKey, err)
			}

			// Metric artifacts don't have a URI, only a numberValue
			if artifactType == apiV2.Artifact_Metric {
				// Each key/value pair in `metadata` equates to a new Artifact
				for key, value := range outputArtifact.GetMetadata().GetFields() {
					numVal, ok := value.Kind.(*structpb.Value_NumberValue)
					if !ok {
						// Metrics.log_metric does not validate values. Record the
						// bad key and keep going so the task's valid outputs are
						// still registered before the task is failed.
						nonNumeric = append(nonNumeric, describeMetric(artifactKey, key, value))
						continue
					}
					artifact := &apiV2.Artifact{
						Name:        key,
						Description: "",
						Type:        artifactType,
						NumberValue: &numVal.NumberValue,
						CreatedAt:   timestamppb.Now(),
						// Continue to retain the artifact in metadata for backwards compatibility.
						Metadata: map[string]*structpb.Value{
							key: value,
						},
						Namespace: l.options.Namespace,
					}
					artifact.Metadata = preserveArtifactSchema(artifact.Metadata, schemaTitleForMetadata, outputArtifact.GetType().GetSchemaVersion())
					// By the metric's name: the metadata comes in no order.
					operationIDs[artifact] = l.options.artifactOperationID("output", artifactKey, strconv.Itoa(index), key)
					artifactsMap[artifactKey] = append(artifactsMap[artifactKey], artifact)
				}
			} else {
				// In this case we can still encounter metrics of type ClassificationMetric or SlicedClassificationMetric
				// which do not have a numberValue, but nor do they have a URI, their values are stored only in metadata.
				artifact := &apiV2.Artifact{
					Name:        outputArtifact.GetName(),
					Description: "",
					Type:        artifactType,
					Metadata:    outputArtifact.GetMetadata().GetFields(),
					CreatedAt:   timestamppb.Now(),
					Namespace:   l.options.Namespace,
				}
				artifact.Metadata = preserveArtifactSchema(artifact.Metadata, schemaTitleForMetadata, outputArtifact.GetType().GetSchemaVersion())

				// In the Classification metric case, the metric data is stored in metadata and
				// not object store
				isNotAMetric := apiV2.Artifact_ClassificationMetric != artifactType &&
					apiV2.Artifact_SlicedClassificationMetric != artifactType

				// If the artifact is not a metric, upload it to the object store and store the URI in the artifact
				if isNotAMetric && !strings.HasPrefix(outputArtifact.Uri, "oci://") {
					localPath, err := retrieveArtifactPath(outputArtifact)
					if err != nil {
						glog.Warningf("Output Artifact %q does not have a recognized storage URI %q. Skipping uploading to remote storage.",
							artifactKey, outputArtifact.Uri)
						continue
					}
					err = l.objectStore.UploadArtifact(ctx, localPath, outputArtifact.Uri, artifactKey)
					if err != nil {
						if errors.Is(err, os.ErrNotExist) {
							return fmt.Errorf(
								"declared output artifact %q is missing at %q: %w",
								artifactKey,
								localPath,
								err,
							)
						}
						return fmt.Errorf("failed to upload output artifact %q to remote storage URI %q: %w", artifactKey, outputArtifact.Uri, err)
					}
					if !l.options.ArtifactsPublished {
						l.uploadArtifactPreviewSibling(ctx, artifactKey, localPath, outputArtifact.Uri, artifact.Metadata)
					}
					artifact.Uri = util.StringPointer(outputArtifact.Uri)
				} else if strings.HasPrefix(outputArtifact.Uri, "oci://") {
					artifact.Uri = util.StringPointer(outputArtifact.Uri)
				}

				operationIDs[artifact] = l.options.artifactOperationID("output", artifactKey, strconv.Itoa(index))
				artifactsMap[artifactKey] = append(artifactsMap[artifactKey], artifact)
			}
		}
	}

	// Queue artifact creation requests (will be flushed in batch)
	for artifactKey, artifacts := range artifactsMap {
		for _, artifact := range artifacts {
			request := &apiV2.CreateArtifactRequest{
				RunId:       l.options.Run.GetRunId(),
				TaskId:      l.options.Task.GetTaskId(),
				ProducerKey: artifactKey,
				Artifact:    artifact,
				OperationId: operationIDs[artifact],
			}
			if l.options.IterationIndex != nil {
				request.IterationIndex = l.options.IterationIndex
			}
			l.batchUpdater.QueueArtifact(request)
		}
	}
	return nonNumericMetricError(nonNumeric)
}

func describeMetric(artifactKey, key string, value *structpb.Value) string {
	return fmt.Sprintf("%s.%s (%s)", artifactKey, key, valueKindName(value))
}

func nonNumericMetricError(metrics []string) error {
	if len(metrics) == 0 {
		return nil
	}
	sort.Strings(metrics)
	return fmt.Errorf("%w: %s", errNonNumericMetric, strings.Join(metrics, ", "))
}

// CheckMetrics returns the error that recording the output would fail the task
// with if a metric is not a number.
func CheckMetrics(declared *pipelinespec.ExecutorInput_Outputs, output *pipelinespec.ExecutorOutput) error {
	var nonNumeric []string
	for artifactKey, artifacts := range declared.GetArtifacts() {
		reported := output.GetArtifacts()[artifactKey].GetArtifacts()
		for index, artifact := range artifacts.GetArtifacts() {
			artifactType, _, err := inferArtifactType(artifact.GetType())
			if err != nil || artifactType != apiV2.Artifact_Metric {
				continue
			}
			if index < len(reported) {
				artifact = proto.Clone(artifact).(*pipelinespec.RuntimeArtifact)
				MergeRuntimeArtifacts(reported[index], artifact)
			}
			for key, value := range artifact.GetMetadata().GetFields() {
				if _, isNumber := value.GetKind().(*structpb.Value_NumberValue); !isNumber {
					nonNumeric = append(nonNumeric, describeMetric(artifactKey, key, value))
				}
			}
		}
	}
	return nonNumericMetricError(nonNumeric)
}

// valueKindName names the JSON type of a non-numeric metadata value.
func valueKindName(value *structpb.Value) string {
	switch value.GetKind().(type) {
	case *structpb.Value_StringValue:
		return "string"
	case *structpb.Value_BoolValue:
		return "bool"
	case *structpb.Value_ListValue:
		return "list"
	case *structpb.Value_StructValue:
		return "dict"
	default:
		return "null"
	}
}

// failedAttemptMayBeRetried reports whether Argo may rerun this task after the
// launcher exits with an error. It reads the retry strategy Argo applies to
// this pod, which includes deployment defaults that the task spec does not
// show. Anything it cannot determine counts as retryable.
func (l *LauncherV2) failedAttemptMayBeRetried(ctx context.Context, attemptStart time.Time) bool {
	templateJSON, err := l.fileSystem.ReadFile(argoTemplatePath)
	if err != nil {
		glog.Warningf("Assuming this attempt may be retried: failed to read the Argo template: %v", err)
		return true
	}
	template := &wfapi.Template{}
	if err := json.Unmarshal(templateJSON, template); err != nil {
		glog.Warningf("Assuming this attempt may be retried: failed to parse the Argo template: %v", err)
		return true
	}

	strategy := template.RetryStrategy
	if strategy == nil {
		// Argo numbers the pod only when some retry strategy applies, so an
		// index here means a workflow-level strategy that is not visible.
		_, err := l.retryIndex(ctx)
		return !errors.Is(err, errNoRetryIndex)
	}
	// Argo reports a launcher that exits with an error as Failed, not Error.
	if strategy.RetryPolicyActual() == wfapi.RetryPolicyOnError {
		return false
	}
	// Argo measures maxDuration from the first attempt, which started no later
	// than this one.
	if strategy.Backoff != nil && strategy.Backoff.MaxDuration != "" {
		maxDuration, err := wfapi.ParseStringToDuration(strategy.Backoff.MaxDuration)
		if err == nil && time.Since(attemptStart) > maxDuration {
			return false
		}
	}
	if strategy.Limit == nil {
		return true
	}
	limit, err := strconv.Atoi(strategy.Limit.String())
	if err != nil {
		return true
	}
	index, err := l.retryIndex(ctx)
	if err != nil {
		glog.Warningf("Assuming this attempt may be retried: %v", err)
		return true
	}
	return index < limit
}

// retryIndex returns the 0-based index of this attempt. KFP_RETRY_INDEX is set
// only for tasks with set_retry; the pod annotation covers inherited strategies.
func (l *LauncherV2) retryIndex(ctx context.Context) (int, error) {
	index := os.Getenv(EnvRetryIndex)
	if index == "" {
		var err error
		index, err = retryIndexFromPodAnnotation(ctx, l.clientManager.K8sClient(), l.options.Namespace, l.options.PodName)
		if err != nil {
			return 0, err
		}
	}
	return strconv.Atoi(index)
}

// artifactOperationID returns an artifact's operation ID, or "" without
// ArtifactOperationIDPrefix. parts identify the artifact within the task. It is
// a hash to stay within the server's 191-character limit.
func (o *LauncherV2Options) artifactOperationID(parts ...string) string {
	if o.ArtifactOperationIDPrefix == "" {
		return ""
	}
	digest := sha256.New()
	for _, part := range append([]string{o.ArtifactOperationIDPrefix}, parts...) {
		// Each part with its length, so that no two lists read alike.
		fmt.Fprintf(digest, "%d:%s", len(part), part)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func (l *LauncherV2) uploadOutputArtifactsWithRetry(
	ctx context.Context,
	executorOutput *pipelinespec.ExecutorOutput,
) error {
	return l.retryArtifactUploadOperation("output artifact upload", func() error {
		return l.uploadOutputArtifacts(ctx, executorOutput)
	})
}

func (l *LauncherV2) retryArtifactUploadOperation(operation string, upload func() error) error {
	const maxAttempts = 2

	lastErr := upload()
	if lastErr == nil {
		return nil
	}
	if !isTransientArtifactUploadError(lastErr) {
		return lastErr
	}

	for attempt := 2; attempt <= maxAttempts; attempt++ {
		glog.Warningf("%s failed on attempt %d/%d: %v", operation, attempt-1, maxAttempts, lastErr)
		glog.Infof("Refreshing object store session before retrying %s.", operation)
		if err := l.objectStore.RefreshSession(); err != nil {
			return fmt.Errorf("failed to refresh object store session for %s retry: %w", operation, err)
		}
		glog.Infof("Executing %s attempt: %d", operation, attempt)
		lastErr = upload()
		if lastErr == nil {
			return nil
		}
		if !isTransientArtifactUploadError(lastErr) {
			return lastErr
		}
	}

	glog.Errorf("All %s attempts failed: %v", operation, lastErr)
	return lastErr
}

func isTransientArtifactUploadError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	type temporary interface {
		Temporary() bool
	}
	var temporaryErr temporary
	if errors.As(err, &temporaryErr) && temporaryErr.Temporary() {
		return true
	}

	type timeout interface {
		Timeout() bool
	}
	var timeoutErr timeout
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return true
	}

	return errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, syscall.ENETDOWN) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTUNREACH)
}

func (l *LauncherV2) uploadExecutorLogsArtifact(ctx context.Context) error {
	if l.options.PublishLogs != "true" {
		return nil
	}
	logsArtifactList, ok := l.executorInput.GetOutputs().GetArtifacts()["executor-logs"]
	if !ok || logsArtifactList == nil || len(logsArtifactList.Artifacts) != 1 {
		return nil
	}

	outputArtifact := logsArtifactList.Artifacts[0]
	localPath, err := retrieveArtifactPath(outputArtifact)
	if err != nil {
		return fmt.Errorf("failed to resolve executor log path: %w", err)
	}
	if err := l.retryArtifactUploadOperation("executor log upload", func() error {
		return l.objectStore.UploadArtifact(ctx, localPath, outputArtifact.Uri, "executor-logs")
	}); err != nil {
		return err
	}

	artifact := &apiV2.Artifact{
		Name:        outputArtifact.GetName(),
		Description: "",
		Type:        apiV2.Artifact_Artifact,
		Metadata:    outputArtifact.GetMetadata().GetFields(),
		CreatedAt:   timestamppb.Now(),
		Namespace:   l.options.Namespace,
		Uri:         util.StringPointer(outputArtifact.Uri),
	}
	request := &apiV2.CreateArtifactRequest{
		RunId:       l.options.Run.GetRunId(),
		TaskId:      l.options.Task.GetTaskId(),
		ProducerKey: "executor-logs",
		Artifact:    artifact,
		// Differs from the ID used on success, because the payload differs and
		// the attempt may be recorded again as a success.
		OperationId: l.options.artifactOperationID("failure", "executor-logs"),
	}
	if l.options.IterationIndex != nil {
		request.IterationIndex = l.options.IterationIndex
	}
	l.batchUpdater.QueueArtifact(request)
	return l.batchUpdater.Flush(ctx, l.clientManager.KFPAPIClient())
}

// determineIOType determines the appropriate IOType for a propagated output based on the parent task type
// and output definition.
func determineIOType(
	isFirstLevel bool,
	currentIOType apiV2.IOType,
	parentTask *apiV2.PipelineTask,
	parentOutputKey string,
	parentOutputDefs *pipelinespec.ComponentOutputsSpec,
	isParameter bool,
) apiV2.IOType {
	if parentTask.GetType() == apiV2.PipelineTask_LOOP {
		return apiV2.IOType_ITERATOR_OUTPUT
	}

	if parentTask.GetType() == apiV2.PipelineTask_CONDITION_BRANCH {
		if isParameter {
			if paramDef, exists := parentOutputDefs.GetParameters()[parentOutputKey]; exists {
				if paramDef.GetParameterType() != pipelinespec.ParameterType_LIST {
					return apiV2.IOType_ONE_OF_OUTPUT
				}
			}
		} else {
			if artifactDef, exists := parentOutputDefs.GetArtifacts()[parentOutputKey]; exists {
				if !artifactDef.GetIsArtifactList() {
					return apiV2.IOType_ONE_OF_OUTPUT
				}
			}
		}
	}

	// Once we have propagated past the first parent boundary, keep the current
	// IO type unless the next parent is a loop or condition branch above.
	if !isFirstLevel {
		return currentIOType
	}

	return apiV2.IOType_OUTPUT
}

// propagateOutputsUpDAG traverses up the DAG hierarchy and creates artifact-task entries and parameter outputs
// for parent DAGs that declare the current task's outputs in their outputDefinitions.
// This enables output collection from child tasks (e.g., loop iterations) to parent DAGs.
func (l *LauncherV2) propagateOutputsUpDAG(ctx context.Context) error {
	return propagateOutputsUpDAG(ctx, OutputPropagationOptions{
		Run:          l.options.Run,
		Task:         l.options.Task,
		ParentTask:   l.options.ParentTask,
		ScopePath:    l.options.ScopePath,
		PipelineSpec: l.pipelineSpec,
	}, l.clientManager.KFPAPIClient(), l.batchUpdater)
}

func propagateOutputsUpDAG(
	ctx context.Context,
	opts OutputPropagationOptions,
	apiClient kfpapi.API,
	batchUpdater *BatchUpdater,
) error {
	// If this task has no parent, nothing to propagate.
	if opts.ParentTask == nil {
		return nil
	}

	currentTask := opts.Task
	if currentTask.GetTaskId() != "" {
		refreshedTask, err := apiClient.GetTask(ctx, &apiV2.GetTaskRequest{
			TaskId: currentTask.GetTaskId(),
			RunId:  opts.Run.GetRunId(),
		})
		if err != nil {
			return fmt.Errorf("failed to refresh current task %s before propagation: %w", currentTask.GetTaskId(), err)
		}
		currentTask = refreshedTask
	}

	currentTaskOutputs := currentTask.GetOutputs()
	if currentTaskOutputs == nil {
		// No outputs to propagate
		return nil
	}

	hasArtifacts := len(currentTaskOutputs.GetArtifacts()) > 0
	hasParameters := len(currentTaskOutputs.GetParameters()) > 0
	if !hasArtifacts && !hasParameters {
		// No outputs to propagate
		return nil
	}

	// Start traversing up from the immediate parent
	parentTask := opts.ParentTask
	currentScopePath := opts.ScopePath
	isFirstLevel := true // Track if this is first-level propagation (from producing task to immediate parent)

	// Parse the pipeline spec once for this invocation and reuse it while walking
	// ancestors. ScopePath reconstructions previously JSON round-tripped the full
	// spec on every hop.
	baseScope := opts.ScopePath
	if baseScope.GetPipelineSpec() == nil {
		if opts.PipelineSpec == nil {
			return fmt.Errorf("pipeline spec is required for output propagation")
		}
		parsedScope, parseErr := util.NewScopePathFromStruct(opts.PipelineSpec)
		if parseErr != nil {
			return fmt.Errorf("failed to parse pipeline spec for output propagation: %w", parseErr)
		}
		baseScope = parsedScope
	}

	// Track propagated outputs (artifacts and parameters) for next level
	type propagatedInfo struct {
		key      string
		ioType   apiV2.IOType
		producer *apiV2.IOProducer
	}
	type propagatedArtifactInfo struct {
		propagatedInfo
		artifact *apiV2.Artifact
	}
	type propagatedParameterInfo struct {
		propagatedInfo
		value *structpb.Value
	}

	for parentTask != nil {
		currentTaskOutputs = proto.Clone(currentTaskOutputs).(*apiV2.PipelineTask_InputOutputs)
		// A nested loop contributes one list per enclosing iteration, not its
		// individual leaves tagged with the inner iteration indices.
		if currentTask.GetType() == apiV2.PipelineTask_LOOP &&
			currentTask.GetTypeAttributes() != nil &&
			currentTask.GetTypeAttributes().IterationIndex != nil {
			grouped := make(map[string]map[int64]*structpb.Value)
			for _, output := range currentTaskOutputs.Parameters {
				grouped[output.GetParameterKey()] = make(map[int64]*structpb.Value)
			}
			for _, output := range currentTask.GetOutputs().GetParameters() {
				values, changed := grouped[output.GetParameterKey()]
				if !changed {
					continue
				}
				if output.GetProducer() == nil || output.GetProducer().Iteration == nil {
					return fmt.Errorf("nested loop output %s has no iteration index", output.GetParameterKey())
				}
				values[output.GetProducer().GetIteration()] = output.GetValue()
			}
			currentTaskOutputs.Parameters = nil
			keys := make([]string, 0, len(grouped))
			for key := range grouped {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				byIteration := grouped[key]
				indices := make([]int64, 0, len(byIteration))
				for index := range byIteration {
					indices = append(indices, index)
				}
				sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
				values := make([]*structpb.Value, 0, len(indices))
				for _, index := range indices {
					values = append(values, byIteration[index])
				}
				currentTaskOutputs.Parameters = append(currentTaskOutputs.Parameters, &apiV2.PipelineTask_InputOutputs_IOParameter{
					ParameterKey: key,
					Value:        structpb.NewListValue(&structpb.ListValue{Values: values}),
					Type:         apiV2.IOType_OUTPUT,
					Producer:     &apiV2.IOProducer{TaskName: currentTask.GetName(), Iteration: util.Int64Pointer(currentTask.GetTypeAttributes().GetIterationIndex())},
				})
			}
		}
		if parentTask.GetTaskId() != "" {
			refreshedParentTask, err := apiClient.GetTask(ctx, &apiV2.GetTaskRequest{
				TaskId: parentTask.GetTaskId(),
				RunId:  opts.Run.GetRunId(),
			})
			if err != nil {
				return fmt.Errorf("failed to refresh parent task %s before propagation: %w", parentTask.GetTaskId(), err)
			}
			parentTask = refreshedParentTask
		}

		// Get the parent's component spec to check outputDefinitions.
		// Reuse the already-parsed pipeline spec from the current ScopePath to
		// avoid JSON round-tripping the full spec on every ancestor hop.
		parentScopePath, err := baseScope.WithDotNotation(parentTask.GetScopePath())
		if err != nil {
			return fmt.Errorf("failed to get scope path for parent task %s: %w", parentTask.GetTaskId(), err)
		}

		parentComponentSpec := parentScopePath.GetLast().GetComponentSpec()
		if parentComponentSpec == nil {
			return fmt.Errorf("parent task %s has no component spec", parentTask.GetTaskId())
		}

		parentOutputDefs := parentComponentSpec.GetOutputDefinitions()
		if parentOutputDefs == nil {
			// Parent has no output definitions, stop propagating
			break
		}

		hasParentArtifactOutputs := len(parentOutputDefs.GetArtifacts()) > 0
		hasParentParameterOutputs := len(parentOutputDefs.GetParameters()) > 0

		if !hasParentArtifactOutputs && !hasParentParameterOutputs {
			// Parent has no output definitions, stop propagating
			break
		}

		// Get child task name for matching outputs
		currentScopeEntry := currentScopePath.GetLast()
		if currentScopeEntry == nil {
			return fmt.Errorf("scope path is empty while propagating outputs for task %s", currentTask.GetTaskId())
		}
		childTaskName := currentScopeEntry.GetTaskName()

		newPropagatedArtifacts := make([]propagatedArtifactInfo, 0)
		newPropagatedParameters := make([]propagatedParameterInfo, 0)

		// Propagate artifacts
		for _, artifactIO := range currentTaskOutputs.GetArtifacts() {
			for _, artifact := range artifactIO.GetArtifacts() {
				// Find the matching output key in parent's output definitions
				matchingParentKeys := findMatchingParentOutputKeysForChild(
					childTaskName,
					parentComponentSpec,
					artifactIO.GetArtifactKey(),
					parentOutputDefs,
				)
				if len(matchingParentKeys) == 0 {
					// This output is not declared in parent's outputDefinitions
					continue
				}
				for _, matchingParentKey := range matchingParentKeys {
					ioType := determineIOType(
						isFirstLevel,
						artifactIO.GetType(),
						parentTask,
						matchingParentKey,
						parentOutputDefs,
						false, // isParameter = false
					)
					producer := propagatedProducer(childTaskName, ioType, artifactIO.GetProducer())
					artifactTask := &apiV2.ArtifactTask{
						ArtifactId: artifact.GetArtifactId(),
						TaskId:     parentTask.GetTaskId(),
						RunId:      opts.Run.GetRunId(),
						Key:        matchingParentKey,
						Type:       ioType,
						Producer:   producer,
					}
					batchUpdater.QueueArtifactTask(artifactTask)
					newPropagatedArtifacts = append(newPropagatedArtifacts, propagatedArtifactInfo{
						propagatedInfo: propagatedInfo{
							key:      matchingParentKey,
							ioType:   ioType,
							producer: producer,
						},
						artifact: artifact,
					})
				}
			}
		}

		// Propagate parameters
		currentParentTask := parentTask

		// Initialize outputs if needed
		if currentParentTask.Outputs == nil {
			currentParentTask.Outputs = &apiV2.PipelineTask_InputOutputs{}
		}

		for _, paramIO := range currentTaskOutputs.GetParameters() {
			// Find the matching output key in parent's output definitions
			matchingParentKeys := findMatchingParentOutputKeysForChildParameter(
				childTaskName,
				parentComponentSpec,
				paramIO.GetParameterKey(),
				parentOutputDefs,
			)
			if len(matchingParentKeys) == 0 {
				// This output is not declared in parent's outputDefinitions
				continue
			}
			for _, matchingParentKey := range matchingParentKeys {
				ioType := determineIOType(
					isFirstLevel,
					paramIO.GetType(),
					parentTask,
					matchingParentKey,
					parentOutputDefs,
					true, // isParameter = true
				)
				paramProducer := propagatedProducer(childTaskName, ioType, paramIO.GetProducer())
				if parentTask.GetType() == apiV2.PipelineTask_LOOP && currentTask.GetTypeAttributes() != nil &&
					currentTask.GetTypeAttributes().IterationIndex != nil {
					paramProducer.Iteration = util.Int64Pointer(currentTask.GetTypeAttributes().GetIterationIndex())
				}
				newParam := &apiV2.PipelineTask_InputOutputs_IOParameter{
					ParameterKey: matchingParentKey,
					Value:        paramIO.GetValue(),
					Type:         ioType,
					Producer:     paramProducer,
				}

				alreadyPropagated := false
				for index, existingParameter := range currentParentTask.Outputs.GetParameters() {
					if paramProducer.Iteration != nil && existingParameter.GetParameterKey() == matchingParentKey &&
						existingParameter.GetType() == ioType && proto.Equal(existingParameter.GetProducer(), paramProducer) {
						// A growing nested collection replaces this iteration's prior
						// snapshot, matching the task store's iteration identity.
						currentParentTask.Outputs.Parameters[index] = newParam
						alreadyPropagated = true
						break
					}
					if proto.Equal(existingParameter, newParam) {
						alreadyPropagated = true
						break
					}
				}
				if !alreadyPropagated {
					currentParentTask.Outputs.Parameters = append(currentParentTask.Outputs.Parameters, newParam)
				}
				newPropagatedParameters = append(newPropagatedParameters, propagatedParameterInfo{
					propagatedInfo: propagatedInfo{
						key:      matchingParentKey,
						ioType:   ioType,
						producer: paramProducer,
					},
					value: paramIO.GetValue(),
				})
			}
		}

		// Queue parent task update if we modified it with parameters
		if len(newPropagatedParameters) > 0 {
			batchUpdater.QueueTaskUpdate(currentParentTask)
		}

		// Move up to the next parent
		if parentTask.ParentTaskId == nil || *parentTask.ParentTaskId == "" {
			break
		}

		nextParent, err := apiClient.GetTask(ctx, &apiV2.GetTaskRequest{
			TaskId: *parentTask.ParentTaskId,
			RunId:  opts.Run.GetRunId(),
		})
		if err != nil {
			return fmt.Errorf("failed to refresh next parent task %s before propagation: %w", *parentTask.ParentTaskId, err)
		}

		// For the next level, we only want to propagate the outputs we just added to this parent
		// Build a new currentTaskOutputs with only the newly propagated outputs
		newTaskOutputs := &apiV2.PipelineTask_InputOutputs{
			Artifacts:  []*apiV2.PipelineTask_InputOutputs_IOArtifact{},
			Parameters: []*apiV2.PipelineTask_InputOutputs_IOParameter{},
		}

		// Build artifact outputs for next level
		for _, info := range newPropagatedArtifacts {
			newTaskOutputs.Artifacts = append(newTaskOutputs.Artifacts, &apiV2.PipelineTask_InputOutputs_IOArtifact{
				ArtifactKey: info.key,
				Artifacts:   []*apiV2.Artifact{info.artifact},
				Type:        info.ioType,
				Producer:    info.producer,
			})
		}

		// Build parameter outputs for next level
		for _, info := range newPropagatedParameters {
			newTaskOutputs.Parameters = append(newTaskOutputs.Parameters, &apiV2.PipelineTask_InputOutputs_IOParameter{
				ParameterKey: info.key,
				Value:        info.value,
				Type:         info.ioType,
				Producer:     info.producer,
			})
		}

		if len(newTaskOutputs.GetArtifacts()) == 0 && len(newTaskOutputs.GetParameters()) == 0 {
			// No more outputs to propagate
			break
		}

		// Move to the next level
		currentTaskOutputs = newTaskOutputs
		currentTask = currentParentTask
		parentTask = nextParent
		currentScopePath = parentScopePath
		isFirstLevel = false // After the first iteration, we're doing multi-level propagation
	}

	return nil
}

// findMatchingParentOutputKeyForChild finds the parent output key that corresponds to the child's output.
// This is a simplified version that takes the child task name directly as a parameter.
func propagatedProducer(
	childTaskName string,
	ioType apiV2.IOType,
	upstreamProducer *apiV2.IOProducer,
) *apiV2.IOProducer {
	producer := &apiV2.IOProducer{TaskName: childTaskName}
	if ioType == apiV2.IOType_ITERATOR_OUTPUT && upstreamProducer != nil && upstreamProducer.Iteration != nil {
		producer.Iteration = util.Int64Pointer(*upstreamProducer.Iteration)
	}
	return producer
}

func findMatchingParentOutputKeysForChild(
	childTaskName string,
	parentComponentSpec *pipelinespec.ComponentSpec,
	childOutputKey string,
	parentOutputDefs *pipelinespec.ComponentOutputsSpec,
) []string {
	// Get the task spec from the parent's perspective
	if parentComponentSpec == nil || parentComponentSpec.GetDag() == nil {
		return nil
	}

	var matchingParentKeys []string
	// Look through parent's DAG tasks to find the child task
	for taskKey, dagTask := range parentComponentSpec.GetDag().GetTasks() {
		if taskKey != childTaskName {
			continue
		}
		// Found the child task in parent's DAG
		// Check the task's output selectors
		if dagTask.GetComponentRef() != nil {
			// Look at the parent's output definitions to find which one uses this task's output
			artifactOutputKeys := make([]string, 0, len(parentOutputDefs.GetArtifacts()))
			for parentOutputKey := range parentOutputDefs.GetArtifacts() {
				artifactOutputKeys = append(artifactOutputKeys, parentOutputKey)
			}
			sort.Strings(artifactOutputKeys)
			for _, parentOutputKey := range artifactOutputKeys {
				// Check if this parent output is sourced from the child task
				// The parent output may be directly from task output or from an artifact selector
				if artifactSelectorMatches(parentComponentSpec, parentOutputKey, childTaskName, childOutputKey) {
					matchingParentKeys = append(matchingParentKeys, parentOutputKey)
				}
			}
		}
	}

	return matchingParentKeys
}

// findMatchingParentOutputKeysForChildParameter finds the parent output keys that correspond to the child's parameter output.
func findMatchingParentOutputKeysForChildParameter(
	childTaskName string,
	parentComponentSpec *pipelinespec.ComponentSpec,
	childOutputKey string,
	parentOutputDefs *pipelinespec.ComponentOutputsSpec,
) []string {
	// Get the task spec from the parent's perspective
	if parentComponentSpec == nil || parentComponentSpec.GetDag() == nil {
		return nil
	}

	var matchingParentKeys []string
	// Look through parent's DAG tasks to find the child task
	for taskKey, dagTask := range parentComponentSpec.GetDag().GetTasks() {
		if taskKey != childTaskName {
			continue
		}

		// Found the child task in parent's DAG
		// Check the task's output selectors
		if dagTask.GetComponentRef() != nil {
			// Look at the parent's output definitions to find which one uses this task's parameter output
			parameterOutputKeys := make([]string, 0, len(parentOutputDefs.GetParameters()))
			for parentOutputKey := range parentOutputDefs.GetParameters() {
				parameterOutputKeys = append(parameterOutputKeys, parentOutputKey)
			}
			sort.Strings(parameterOutputKeys)
			for _, parentOutputKey := range parameterOutputKeys {
				// Check if this parent output is sourced from the child task
				if parameterSelectorMatches(parentComponentSpec, parentOutputKey, childTaskName, childOutputKey) {
					matchingParentKeys = append(matchingParentKeys, parentOutputKey)
				}
			}
		}
	}

	return matchingParentKeys
}

// parameterSelectorMatches checks if a parent output parameter selector matches the child task output
func parameterSelectorMatches(
	parentComponentSpec *pipelinespec.ComponentSpec,
	parentOutputKey string,
	childTaskName string,
	childOutputKey string,
) bool {
	// Check parameter selectors
	dag := parentComponentSpec.GetDag()
	if dag == nil || dag.GetOutputs() == nil {
		return false
	}

	parameterSelectors := dag.GetOutputs().GetParameters()
	if parameterSelectors == nil {
		return false
	}

	selector, exists := parameterSelectors[parentOutputKey]
	if !exists {
		return false
	}

	// Check if the selector references the child task
	// Check value_from_parameter (single parameter selector)
	if paramSelector := selector.GetValueFromParameter(); paramSelector != nil {
		if paramSelector.GetProducerSubtask() == childTaskName &&
			paramSelector.GetOutputParameterKey() == childOutputKey {
			return true
		}
	}

	// Check value_from_oneof (list of parameter selectors for condition branches)
	if oneofSelector := selector.GetValueFromOneof(); oneofSelector != nil {
		for _, paramSelector := range oneofSelector.GetParameterSelectors() {
			if paramSelector.GetProducerSubtask() == childTaskName &&
				paramSelector.GetOutputParameterKey() == childOutputKey {
				return true
			}
		}
	}

	return false
}

// artifactSelectorMatches checks if a parent output artifact selector matches the child task output
func artifactSelectorMatches(
	parentComponentSpec *pipelinespec.ComponentSpec,
	parentOutputKey string,
	childTaskName string,
	childOutputKey string,
) bool {
	// Check artifact selectors
	dag := parentComponentSpec.GetDag()
	if dag == nil || dag.GetOutputs() == nil {
		return false
	}

	artifactSelectors := dag.GetOutputs().GetArtifacts()
	if artifactSelectors == nil {
		return false
	}

	selector, exists := artifactSelectors[parentOutputKey]
	if !exists {
		return false
	}

	// Check if the selector references the child task
	for _, artifactSelector := range selector.GetArtifactSelectors() {
		if artifactSelector.GetProducerSubtask() == childTaskName &&
			artifactSelector.GetOutputArtifactKey() == childOutputKey {
			return true
		}
	}

	return false
}

// waitForModelcar assumes the Modelcar has already been validated by the init container on the launcher
// pod. This waits for the Modelcar as a sidecar container to be ready.
func waitForModelcar(artifactURI string, localPath string) error {
	glog.Infof("Waiting for the Modelcar %s to be available", artifactURI)

	for {
		_, err := os.Stat(localPath)
		if err == nil {
			glog.Infof("The Modelcar is now available at %s", localPath)

			return nil
		}

		if !os.IsNotExist(err) {
			return fmt.Errorf(
				"failed to see if the artifact %s was ready at %s; ensure the main container and Modelcar "+
					"container have the same UID (can be set with the PIPELINE_RUN_AS_USER environment variable on "+
					"the API server): %v",
				artifactURI, localPath, err)
		}

		time.Sleep(500 * time.Millisecond)
	}
}

func (l *LauncherV2) downloadArtifacts(ctx context.Context) error {
	for artifactKey, artifactList := range l.executorInput.GetInputs().GetArtifacts() {
		for _, artifact := range artifactList.Artifacts {
			// Skip downloading if the artifact is flagged as already present in the workspace
			if artifact.GetMetadata() != nil {
				if v, ok := artifact.GetMetadata().GetFields()["_kfp_workspace"]; ok && v.GetBoolValue() {
					continue
				}
			}
			// Iterating through the artifact list allows for collected artifacts to be properly consumed.
			localPath, err := retrieveArtifactPath(artifact)
			if err != nil {
				glog.Warningf("Input Artifact %q does not have a recognized storage URI %q. Skipping downloading to local path.", artifactKey, artifact.Uri)
				continue
			}
			// OCI artifacts are accessed via shared storage of a Modelcar
			if strings.HasPrefix(artifact.Uri, "oci://") {
				err := waitForModelcar(artifact.Uri, localPath)
				if err != nil {
					return err
				}
				continue
			}

			err = l.objectStore.DownloadArtifact(ctx, artifact.Uri, localPath, artifactKey)
			if err != nil {
				return fmt.Errorf("failed to download input artifact %q from remote storage URI %q: %w", artifactKey, artifact.Uri, err)
			}
		}
	}
	return nil
}

// CompileCmdAndArgs resolves executor input placeholders in a command and its
// arguments.
func CompileCmdAndArgs(executorInput *pipelinespec.ExecutorInput, cmd string, args []string) (string, []string, error) {
	placeholders, err := getPlaceholders(executorInput)
	if err != nil {
		return "", nil, err
	}
	executorInputJSON, err := protojson.Marshal(executorInput)
	if err != nil {
		return "", nil, fmt.Errorf("failed to convert ExecutorInput into JSON: %w", err)
	}
	executorInputJSONKey := "{{$}}"
	executorInputJSONString := string(executorInputJSON)

	compiledCmd := strings.ReplaceAll(cmd, executorInputJSONKey, executorInputJSONString)
	compiledArgs := make([]string, 0, len(args))
	for placeholder, replacement := range placeholders {
		compiledCmd = strings.ReplaceAll(compiledCmd, placeholder, replacement)
	}
	for _, arg := range args {
		compiledArgTemplate := strings.ReplaceAll(arg, executorInputJSONKey, executorInputJSONString)
		for placeholder, replacement := range placeholders {
			compiledArgTemplate = strings.ReplaceAll(compiledArgTemplate, placeholder, replacement)
		}
		compiledArgs = append(compiledArgs, compiledArgTemplate)
	}
	return compiledCmd, compiledArgs, nil
}

// Add executor input placeholders to provided map.
func getPlaceholders(executorInput *pipelinespec.ExecutorInput) (placeholders map[string]string, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("failed to get placeholders: %w", err)
		}
	}()
	placeholders = make(map[string]string)
	if err != nil {
		return nil, fmt.Errorf("failed to convert ExecutorInput into JSON: %w", err)
	}

	// Read input artifact metadata.
	for name, artifactList := range executorInput.GetInputs().GetArtifacts() {
		// Whole-list placeholders use the same artifact JSON representation as ExecutorInput,
		// including camel-case schema fields, and retain an array even for zero or one item.
		artifactsJSON := make([]json.RawMessage, 0, len(artifactList.GetArtifacts()))
		for _, artifact := range artifactList.GetArtifacts() {
			artifactJSON, err := protojson.Marshal(artifact)
			if err != nil {
				return nil, fmt.Errorf("failed to JSON-marshal input artifact %q: %w", name, err)
			}
			artifactsJSON = append(artifactsJSON, artifactJSON)
		}
		listJSON, err := json.Marshal(artifactsJSON)
		if err != nil {
			return nil, fmt.Errorf("failed to JSON-marshal input artifact list %q: %w", name, err)
		}
		placeholders[fmt.Sprintf(`{{$.inputs.artifacts['%s']}}`, name)] = string(listJSON)
		if len(artifactList.Artifacts) == 0 {
			continue
		}
		inputArtifact := artifactList.Artifacts[0]

		// Prepare input uri placeholder.
		key := fmt.Sprintf(`{{$.inputs.artifacts['%s'].uri}}`, name)
		placeholders[key] = inputArtifact.Uri

		// If the artifact is marked as already in the workspace, map to the workspace path
		// with the same shape as LocalPathForURI, but rebased under the workspace mount.
		if inputArtifact.GetMetadata() != nil {
			if v, ok := inputArtifact.GetMetadata().GetFields()["_kfp_workspace"]; ok && v.GetBoolValue() {
				localPath, lerr := LocalWorkspacePathForURI(inputArtifact.Uri)
				if lerr != nil {
					return nil, fmt.Errorf("failed to get local workspace path for input artifact %q: %w", name, lerr)
				}
				key = fmt.Sprintf(`{{$.inputs.artifacts['%s'].path}}`, name)
				placeholders[key] = localPath
				continue
			}
		}

		localPath, err := retrieveArtifactPath(inputArtifact)
		if err != nil {
			// Input Artifact does not have a recognized storage URI
			continue
		}

		// Prepare input path placeholder.
		key = fmt.Sprintf(`{{$.inputs.artifacts['%s'].path}}`, name)
		placeholders[key] = localPath
	}

	// Prepare output artifact placeholders.
	for name, artifactList := range executorInput.GetOutputs().GetArtifacts() {
		if len(artifactList.Artifacts) == 0 {
			continue
		}
		outputArtifact := artifactList.Artifacts[0]
		placeholders[fmt.Sprintf(`{{$.outputs.artifacts['%s'].uri}}`, name)] = outputArtifact.Uri

		localPath, err := retrieveArtifactPath(outputArtifact)
		if err != nil {
			return nil, fmt.Errorf("resolve output artifact %q's local path: %w", name, err)
		}
		placeholders[fmt.Sprintf(`{{$.outputs.artifacts['%s'].path}}`, name)] = localPath
	}

	// Prepare input parameter placeholders.
	for name, parameter := range executorInput.GetInputs().GetParameterValues() {
		key := fmt.Sprintf(`{{$.inputs.parameters['%s']}}`, name)
		switch t := parameter.Kind.(type) {
		case *structpb.Value_StringValue:
			placeholders[key] = parameter.GetStringValue()
		case *structpb.Value_NumberValue:
			placeholders[key] = strconv.FormatFloat(parameter.GetNumberValue(), 'f', -1, 64)
		case *structpb.Value_BoolValue:
			placeholders[key] = strconv.FormatBool(parameter.GetBoolValue())
		case *structpb.Value_ListValue:
			b, err := json.Marshal(parameter.GetListValue())
			if err != nil {
				return nil, fmt.Errorf("failed to JSON-marshal list input parameter %q: %w", name, err)
			}
			placeholders[key] = string(b)
		case *structpb.Value_StructValue:
			b, err := json.Marshal(parameter.GetStructValue())
			if err != nil {
				return nil, fmt.Errorf("failed to JSON-marshal dict input parameter %q: %w", name, err)
			}
			placeholders[key] = string(b)
		default:
			return nil, fmt.Errorf("unknown PipelineSpec Value type %T", t)
		}
	}

	// Prepare output parameter placeholders.
	for name, parameter := range executorInput.GetOutputs().GetParameters() {
		key := fmt.Sprintf(`{{$.outputs.parameters['%s'].output_file}}`, name)
		placeholders[key] = parameter.OutputFile
	}

	return placeholders, nil
}

func getArtifactSchemaType(schema *pipelinespec.ArtifactTypeSchema) (string, error) {
	switch t := schema.Kind.(type) {
	case *pipelinespec.ArtifactTypeSchema_InstanceSchema:
		return t.InstanceSchema, nil
	case *pipelinespec.ArtifactTypeSchema_SchemaTitle:
		return t.SchemaTitle, nil
	case *pipelinespec.ArtifactTypeSchema_SchemaUri:
		return "", fmt.Errorf("SchemaUri is unsupported")
	default:
		return "", fmt.Errorf("unknown type %T in ArtifactTypeSchema %+v", t, schema)
	}
}

// MergeRuntimeArtifacts applies the URI, metadata and custom path reported in
// src to dst.
func MergeRuntimeArtifacts(src, dst *pipelinespec.RuntimeArtifact) {
	if len(src.Uri) > 0 {
		dst.Uri = src.Uri
	}

	if src.Metadata != nil {
		if dst.Metadata == nil {
			dst.Metadata = src.Metadata
		} else {
			for k, v := range src.Metadata.Fields {
				dst.Metadata.Fields[k] = v
			}
		}
	}

	if src.CustomPath != nil && *src.CustomPath != "" {
		dst.CustomPath = src.CustomPath
	}
}

func (l *LauncherV2) getExecutorOutputFile(path string) (*pipelinespec.ExecutorOutput, error) {
	// collect user executor output file
	executorOutput := &pipelinespec.ExecutorOutput{
		ParameterValues: map[string]*structpb.Value{},
		Artifacts:       map[string]*pipelinespec.ArtifactList{},
	}

	_, err := l.fileSystem.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			glog.Infof("output metadata file does not exist in %s", path)
			// If file doesn't exist, return an empty ExecutorOutput.
			return executorOutput, nil
		} else {
			return nil, fmt.Errorf("failed to stat output metadata file %q: %w", path, err)
		}
	}

	b, err := l.fileSystem.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read output metadata file %q: %w", path, err)
	}
	glog.Infof("ExecutorOutput: %s", prettyPrint(string(b)))

	if err := protojson.Unmarshal(b, executorOutput); err != nil {
		return nil, fmt.Errorf("failed to unmarshall ExecutorOutput in file %q: %w", path, err)
	}

	return executorOutput, nil
}

func LocalPathForURI(uri string) (string, error) {
	// Used for local debugging
	rootPath := os.Getenv("ARTIFACT_LOCAL_PATH")

	if strings.HasPrefix(uri, "gs://") {
		return fmt.Sprintf("%s/gcs/", rootPath) + strings.TrimPrefix(uri, "gs://"), nil
	}
	if strings.HasPrefix(uri, "minio://") {
		return fmt.Sprintf("%s/minio/", rootPath) + strings.TrimPrefix(uri, "minio://"), nil
	}
	if strings.HasPrefix(uri, "s3://") {
		return fmt.Sprintf("%s/s3/", rootPath) + strings.TrimPrefix(uri, "s3://"), nil
	}
	if strings.HasPrefix(uri, "oci://") {
		reference, err := ociReference(uri)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s%s/%s/%s/models", rootPath, ociMountRoot, reference, modelcarDir), nil
	}
	// Only map file URIs with a local artifact root. In a pod they name mounted
	// paths that the component reads itself.
	if localPath, isFile := strings.CutPrefix(uri, "file://"); isFile && strings.HasPrefix(localPath, "/") && objectstore.LocalRootEnabled() {
		return rootPath + localPath, nil
	}
	return "", fmt.Errorf("failed to generate local path for URI %s: unsupported storage scheme", uri)
}

const (
	// ociMountRoot holds a directory per image reference. It is separate from the
	// legacy /oci root, so these mounts never overlap the ones older SDKs read.
	ociMountRoot = "/oci-v2"
	// modelcarDir is the mount point inside each reference directory. Image
	// reference segments can't start with ".", so no reference resolves to a path
	// inside another reference's mount.
	modelcarDir = ".kfp-modelcar"
)

// LegacyOCILocalPath returns the local path that older KFP SDKs compute for an
// oci:// URI. They replace every "/" in the image reference with "_", so
// different references can share this path.
func LegacyOCILocalPath(uri string) (string, error) {
	reference, err := ociReference(uri)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/oci/%s/models", os.Getenv("ARTIFACT_LOCAL_PATH"), strings.ReplaceAll(reference, "/", "_")), nil
}

// ociReference returns the image reference of an oci:// URI. The reference
// becomes a directory path under ociMountRoot, so every segment must be
// non-empty and must not start with ".". Valid image references meet both rules.
func ociReference(uri string) (string, error) {
	reference := strings.TrimPrefix(uri, "oci://")
	for _, segment := range strings.Split(reference, "/") {
		if segment == "" || strings.HasPrefix(segment, ".") {
			return "", fmt.Errorf("invalid OCI artifact URI %q: each path segment of the image reference must be non-empty and must not start with \".\"", uri)
		}
	}
	return reference, nil
}

// The contract with the SDK for artifact previews.
const (
	ArtifactPreviewMetadataKey   = "_kfp_preview"
	ArtifactPreviewSiblingSuffix = ".kfp-preview.json"
	ArtifactPreviewMaxBytes      = 64 * 1024
)

// IsSiblingArtifactPreview reports whether metadata advertises an SDK preview
// stored beside, rather than inside, the artifact directory.
func IsSiblingArtifactPreview(metadata map[string]*structpb.Value) bool {
	fields := metadata[ArtifactPreviewMetadataKey].GetStructValue().GetFields()
	return fields["version"].GetNumberValue() == 2 && fields["storage"].GetStringValue() == "sibling"
}

// uploadArtifactPreviewSibling uploads <localPath>.kfp-preview.json to
// <uri>.kfp-preview.json. Trailing slashes are removed first, matching the
// SDK's local path and the UI server's object key. Keeping the preview outside
// the artifact directory means directory readers such as Polars never see a
// non-data file. Previews are optional: any failure drops the descriptor so
// the UI reports no preview instead of a broken one, and the task still
// succeeds.
func (l *LauncherV2) uploadArtifactPreviewSibling(
	ctx context.Context,
	artifactKey, localPath, uri string,
	metadata map[string]*structpb.Value,
) {
	if !IsSiblingArtifactPreview(metadata) {
		return
	}
	localPath = strings.TrimRight(localPath, "/")
	uri = strings.TrimRight(uri, "/")
	previewPath := localPath + ArtifactPreviewSiblingSuffix
	stat := os.Stat
	if l.fileSystem != nil {
		stat = l.fileSystem.Stat
	}
	var err error
	info, statErr := stat(previewPath)
	switch {
	case statErr != nil:
		err = statErr
	case !info.Mode().IsRegular():
		err = fmt.Errorf("%q is not a regular file", previewPath)
	case info.Size() > ArtifactPreviewMaxBytes:
		err = fmt.Errorf("%q exceeds 64 KiB", previewPath)
	default:
		if uploadErr := l.objectStore.UploadArtifact(ctx, previewPath, uri+ArtifactPreviewSiblingSuffix, artifactKey); uploadErr != nil {
			// Object store errors can carry credential details, so log only that the upload failed.
			err = errors.New("the object store upload failed")
		}
	}
	if err != nil {
		glog.Warningf("Skipping the optional preview for output artifact %q; the artifact is unchanged: %v", artifactKey, err)
		delete(metadata, ArtifactPreviewMetadataKey)
	}
}

func retrieveArtifactPath(artifact *pipelinespec.RuntimeArtifact) (string, error) {
	// If artifact custom path is set, use custom path. Otherwise, use URI.
	customPath := artifact.CustomPath
	if customPath != nil {
		return *customPath, nil
	} else if strings.HasPrefix(artifact.Uri, "oci://") {
		return modelcarLocalPath(artifact.Uri)
	} else {
		return LocalPathForURI(artifact.Uri)
	}
}

// modelcarLocalPath returns the local path of an oci:// input artifact. The
// driver image is configured separately from the launcher and may be older, so
// this prefers the current mount and falls back to the legacy mount, the only
// one an older driver creates.
func modelcarLocalPath(uri string) (string, error) {
	localPath, err := LocalPathForURI(uri)
	if err != nil {
		return "", err
	}
	legacyPath, err := LegacyOCILocalPath(uri)
	if err != nil {
		return "", err
	}
	if !isDirectory(strings.TrimSuffix(localPath, "/models")) && isDirectory(strings.TrimSuffix(legacyPath, "/models")) {
		return legacyPath, nil
	}
	return localPath, nil
}

func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// LocalWorkspacePathForURI returns the local workspace path for a given artifact URI.
// It preserves the same path shape as LocalPathForURI, but rebases it under the
// workspace artifacts directory: /kfp-workspace/.artifacts/...
func LocalWorkspacePathForURI(uri string) (string, error) {
	if strings.HasPrefix(uri, "oci://") {
		return "", fmt.Errorf("failed to generate workspace path for URI %s: OCI not supported for workspace artifacts", uri)
	}
	localPath, err := LocalPathForURI(uri)
	if err != nil {
		return "", err
	}
	// Rebase under the workspace mount, stripping the leading '/'
	return filepath.Join(WorkspaceMountPath, ".artifacts", strings.TrimPrefix(localPath, "/")), nil
}

func (l *LauncherV2) prepareOutputFolders(executorInput *pipelinespec.ExecutorInput) error {
	for name, parameter := range executorInput.GetOutputs().GetParameters() {
		dir := filepath.Dir(parameter.OutputFile)
		if err := l.fileSystem.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %q for output parameter %q: %w", dir, name, err)
		}
	}

	for name, artifactList := range executorInput.GetOutputs().GetArtifacts() {
		if len(artifactList.Artifacts) == 0 {
			continue
		}

		for _, outputArtifact := range artifactList.Artifacts {

			localPath, err := retrieveArtifactPath(outputArtifact)
			if err != nil {
				return fmt.Errorf("failed to generate local storage path for output artifact %q: %w", name, err)
			}

			if err := l.fileSystem.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
				return fmt.Errorf("unable to create directory %q for output artifact %q: %w", filepath.Dir(localPath), name, err)
			}
		}
	}

	return nil
}

// AddDefaultParams returns a copy of executorInput with component parameter
// defaults populated for inputs that have no user-provided value.
func AddDefaultParams(
	executorInput *pipelinespec.ExecutorInput,
	component *pipelinespec.ComponentSpec,
) (*pipelinespec.ExecutorInput, error) {
	if executorInput == nil {
		executorInput = &pipelinespec.ExecutorInput{}
	}
	executorInputWithDefaultMsg := proto.Clone(executorInput)
	executorInputWithDefault, ok := executorInputWithDefaultMsg.(*pipelinespec.ExecutorInput)
	if !ok {
		return nil, fmt.Errorf("bug: cloned executor input message does not have expected type")
	}

	if executorInputWithDefault.GetInputs() == nil {
		executorInputWithDefault.Inputs = &pipelinespec.ExecutorInput_Inputs{}
	}
	if executorInputWithDefault.GetInputs().GetParameterValues() == nil {
		executorInputWithDefault.Inputs.ParameterValues = make(map[string]*structpb.Value)
	}
	for name, value := range component.GetInputDefinitions().GetParameters() {
		_, hasInput := executorInputWithDefault.GetInputs().GetParameterValues()[name]
		if value.GetDefaultValue() != nil && !hasInput {
			executorInputWithDefault.GetInputs().GetParameterValues()[name] = value.GetDefaultValue()
		}
	}
	return executorInputWithDefault, nil
}
