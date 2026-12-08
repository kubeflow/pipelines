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

// Package coordinator executes pipeline runs on the KFP-owned runtime
// (KEP-15214). It interprets the pipeline and hands each resolved task to a
// workload executor plugin.
//
// Tasks are resolved by the same driver code and recorded by the same
// launcher code that an Argo Workflows deployment runs in pods, so a task
// looks the same to the API and UI whichever engine ran it.
package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/golang/glog"
	"github.com/google/uuid"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	"github.com/kubeflow/pipelines/backend/src/v2/config"
	"github.com/kubeflow/pipelines/backend/src/v2/driver"
	drivercommon "github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"google.golang.org/protobuf/encoding/protojson"
	"k8s.io/client-go/kubernetes"
)

// executorLogsKey is the output artifact the driver declares for a task's
// log. The coordinator fills it; the component never sees it.
const executorLogsKey = "executor-logs"

// RunStore is the durable state the coordinator keeps outside the task and
// artifact APIs.
type RunStore interface {
	// PipelineJob returns the validated job stored when the run was created.
	PipelineJob(ctx context.Context, runID string) (*pipelinespec.PipelineJob, error)
	// SetRunState records a state transition of the run. A final state also
	// records the finish time. message explains a failure to the user.
	SetRunState(ctx context.Context, runID string, state apiv2.RuntimeState, message string) error
	// ClaimRun records the run's executor once and returns the recorded one.
	ClaimRun(runID, executorType string) (string, error)
	// StartAttempt records an attempt before its workload is launched.
	StartAttempt(runID, taskID, attemptID string) error
	// SetAttemptReference records the executor's handle of the workload.
	SetAttemptReference(taskID, attemptID, reference string) error
	// FinishAttempt removes the attempt once nothing is left to recover.
	FinishAttempt(taskID, attemptID string) error
}

// Options configures a Coordinator.
type Options struct {
	API      kfpapi.API
	Runs     RunStore
	Executor runtime.WorkloadExecutorPlugin
	// DefaultPipelineRoot is where runs without their own pipeline root store
	// artifacts.
	DefaultPipelineRoot string
	// CacheDisabled turns task caching off for the deployment.
	CacheDisabled bool
}

// Coordinator executes runs one task at a time.
type Coordinator struct {
	options Options
	clients clients
}

// New returns a Coordinator.
func New(options Options) (*Coordinator, error) {
	if options.API == nil || options.Runs == nil || options.Executor == nil {
		return nil, errors.New("a coordinator needs an API client, a run store and an executor")
	}
	if options.DefaultPipelineRoot == "" {
		return nil, errors.New("a coordinator needs a default pipeline root; configure where artifacts are stored")
	}
	if err := options.Executor.Capabilities().Validate(); err != nil {
		return nil, fmt.Errorf("executor %q declares inconsistent capabilities: %w", options.Executor.Type(), err)
	}
	return &Coordinator{options: options, clients: clients{api: options.API}}, nil
}

// clients gives the driver and launcher their API client. There is no cluster:
// both are configured so that they never ask for the Kubernetes client.
type clients struct {
	api kfpapi.API
}

func (c clients) K8sClient() kubernetes.Interface { return nil }
func (c clients) KFPAPIClient() kfpapi.API        { return c.api }

// publishedElsewhere satisfies the launcher's object store for artifacts that
// the executor already published.
type publishedElsewhere struct{}

func (publishedElsewhere) UploadArtifact(context.Context, string, string, string) error { return nil }
func (publishedElsewhere) DownloadArtifact(context.Context, string, string, string) error {
	return nil
}
func (publishedElsewhere) RefreshSession() error { return nil }

// Execute runs the pipeline of runID to completion and records the outcome on
// the run. A pipeline failure is recorded, not returned: the returned error
// means the run's outcome could not be recorded and it is still unfinished.
func (c *Coordinator) Execute(ctx context.Context, runID string) error {
	executor, err := c.options.Runs.ClaimRun(runID, c.options.Executor.Type())
	if err != nil {
		return err
	}
	if executor != c.options.Executor.Type() {
		return c.fail(ctx, runID, fmt.Sprintf("executor-mismatch: the run was started with executor %q but this worker is configured with %q; nothing was resubmitted. Restore the original executor to continue the run",
			executor, c.options.Executor.Type()))
	}
	job, err := c.options.Runs.PipelineJob(ctx, runID)
	if err != nil {
		return err
	}
	// The platform spec was checked at submission; the stored job has none.
	planned, err := newPlan(job, nil)
	if err != nil {
		return c.fail(ctx, runID, err.Error())
	}
	if err := c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_RUNNING, ""); err != nil {
		return err
	}

	fullView := apiv2.GetRunRequest_FULL
	run, err := c.options.API.GetRun(ctx, &apiv2.GetRunRequest{RunId: runID, View: &fullView})
	if err != nil {
		return fmt.Errorf("read run %s: %w", runID, err)
	}
	if run.GetNamespace() == "" {
		return c.fail(ctx, runID, "the run has no namespace; set POD_NAMESPACE on the API server")
	}
	scope, err := util.ScopePathFromDotNotationParsed(planned.spec, planned.specStruct, rootScope)
	if err != nil {
		return c.fail(ctx, runID, fmt.Sprintf("the pipeline has no root DAG: %v", err))
	}
	base := drivercommon.Options{
		PipelineName:   planned.spec.GetPipelineInfo().GetName(),
		Run:            run,
		RunName:        runID,
		RunDisplayName: run.GetDisplayName(),
		Namespace:      run.GetNamespace(),
		IterationIndex: -1,
		CacheDisabled:  c.options.CacheDisabled,
		PodName:        "kfp-runtime",
		PodUID:         runID,
		// The runtime retains each task's log itself, in the artifact the
		// driver declares when log publication is on.
		PublishLogs:      "true",
		PluginDispatcher: plugins.NoOpDispatcher{},
		LauncherConfig: func(context.Context, string) (*config.Config, error) {
			return config.NewLocalConfig(c.options.DefaultPipelineRoot), nil
		},
	}

	rootOptions := base
	rootOptions.Component = planned.spec.GetRoot()
	rootOptions.ScopePath = scope
	rootOptions.RuntimeConfig = job.GetRuntimeConfig()
	if rootOptions.RuntimeConfig == nil {
		rootOptions.RuntimeConfig = &pipelinespec.PipelineJob_RuntimeConfig{}
	}
	root, err := driver.RootDAG(ctx, rootOptions, c.clients)
	if err != nil {
		return c.fail(ctx, runID, fmt.Sprintf("failed to start the pipeline: %v", err))
	}
	rootTask, err := c.options.API.GetTask(ctx, &apiv2.GetTaskRequest{TaskId: root.TaskID, RunId: runID})
	if err != nil {
		return fmt.Errorf("read the root task of run %s: %w", runID, err)
	}

	for _, task := range planned.tasks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		taskOptions := base
		if err := c.runTask(ctx, planned, taskOptions, rootTask, task); err != nil {
			var failure *taskFailure
			if errors.As(err, &failure) {
				// The remaining tasks never start: nothing may consume the
				// outputs of a failed task.
				return c.fail(ctx, runID, failure.Error())
			}
			return err
		}
	}
	return c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_SUCCEEDED, "")
}

func (c *Coordinator) fail(ctx context.Context, runID, message string) error {
	glog.Infof("Run %s failed: %s", runID, message)
	return c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_FAILED, message)
}

// taskFailure is a task outcome that fails the run, as opposed to an error
// that leaves the run's outcome unrecorded.
type taskFailure struct {
	task    string
	message string
}

func (f *taskFailure) Error() string {
	return fmt.Sprintf("task %q failed: %s", f.task, f.message)
}

// runTask resolves, executes and records one task.
func (c *Coordinator) runTask(ctx context.Context, planned *plan, options drivercommon.Options, rootTask *apiv2.PipelineTask, task plannedTask) error {
	runID := options.Run.GetRunId()
	scope, err := util.ScopePathFromStringPathWithNewTaskParsed(planned.spec, planned.specStruct, rootScope, task.name)
	if err != nil {
		return &taskFailure{task: task.name, message: err.Error()}
	}
	// The driver resolves a task's inputs from the tasks listed on the run,
	// so each task needs the run as it is now, with its predecessors' outputs.
	fullView := apiv2.GetRunRequest_FULL
	options.Run, err = c.options.API.GetRun(ctx, &apiv2.GetRunRequest{RunId: runID, View: &fullView})
	if err != nil {
		return fmt.Errorf("read run %s: %w", runID, err)
	}
	attemptID := uuid.NewString()
	options.Component = task.component
	options.Task = task.spec
	options.TaskName = task.name
	options.Container = task.container
	options.ParentTask = rootTask
	options.ScopePath = scope
	// Keeps an attempt's outputs apart from those of any other attempt.
	options.OutputPathPrefix = attemptID

	// The driver resolves inputs, checks the cache and creates the task. On an
	// error it has already recorded the task as failed.
	execution, err := driver.Container(ctx, options, c.clients)
	if err != nil {
		return &taskFailure{task: task.name, message: err.Error()}
	}
	if !execution.WillTrigger() || (execution.Cached != nil && *execution.Cached) {
		return nil
	}
	recorded, err := c.options.API.GetTask(ctx, &apiv2.GetTaskRequest{TaskId: execution.TaskID, RunId: runID})
	if err != nil {
		return fmt.Errorf("read task %s of run %s: %w", execution.TaskID, runID, err)
	}

	identity := runtime.TaskAttemptIdentity{RunID: runID, TaskID: execution.TaskID, AttemptID: attemptID}
	// Durable before submission: a crash after launch must leave a trace of
	// the workload.
	if err := c.options.Runs.StartAttempt(runID, identity.TaskID, attemptID); err != nil {
		return err
	}
	outcome := c.attempt(ctx, identity, task, execution.ExecutorInput)

	executorInput, err := protojson.Marshal(execution.ExecutorInput)
	if err != nil {
		return err
	}
	launcher, err := component.NewLauncherV2(string(executorInput), append(append([]string{}, task.container.GetCommand()...), task.container.GetArgs()...),
		&component.LauncherV2Options{
			Namespace:     options.Namespace,
			PodName:       "kfp-" + attemptID,
			PodUID:        attemptID,
			PipelineName:  options.PipelineName,
			PublishLogs:   options.PublishLogs,
			ComponentSpec: task.component,
			TaskSpec:      task.spec,
			ScopePath:     scope,
			Run:           options.Run,
			ParentTask:    rootTask,
			Task:          recorded,
			PipelineSpec:  planned.specStruct,
		}, c.clients)
	if err != nil {
		return err
	}
	launcher.WithObjectStore(publishedElsewhere{})

	var failure error
	if outcome.failure != "" {
		failure = errors.New(outcome.failure)
	}
	recordErr := launcher.RecordExecution(ctx, outcome.output, failure)
	if !outcome.resolved {
		// The workload may still exist. Its attempt row and backend resources
		// are kept so that it can be found and stopped.
		return &taskFailure{task: task.name, message: outcome.failure}
	}
	if outcome.reference != nil {
		if err := c.options.Executor.Cleanup(ctx, *outcome.reference); err != nil {
			glog.Warningf("Attempt %s of task %s could not be cleaned up and is kept for a later retry: %v", attemptID, task.name, err)
			if failure == nil && recordErr == nil {
				return nil
			}
			return &taskFailure{task: task.name, message: firstMessage(failure, recordErr)}
		}
	}
	if err := c.options.Runs.FinishAttempt(identity.TaskID, attemptID); err != nil {
		return err
	}
	if failure != nil || recordErr != nil {
		return &taskFailure{task: task.name, message: firstMessage(failure, recordErr)}
	}
	return nil
}

func firstMessage(errs ...error) string {
	for _, err := range errs {
		if err != nil {
			return err.Error()
		}
	}
	return ""
}

// attemptOutcome is what one attempt produced.
type attemptOutcome struct {
	// output is set when the component succeeded.
	output *pipelinespec.ExecutorOutput
	// failure explains an unsuccessful attempt.
	failure string
	// resolved is false when the workload's fate is unknown.
	resolved bool
	// reference is set once the executor has launched a workload.
	reference *runtime.ExecutionReference
}

// attempt submits the task to the executor, waits for its result and retains
// its log.
func (c *Coordinator) attempt(ctx context.Context, identity runtime.TaskAttemptIdentity, task plannedTask, executorInput *pipelinespec.ExecutorInput) attemptOutcome {
	request := runtime.TaskExecutionRequest{
		Identity:             identity,
		Container:            task.container,
		ExecutorInput:        withoutLogs(executorInput),
		OutputParameterTypes: map[string]pipelinespec.ParameterType_ParameterTypeEnum{},
	}
	for name, parameter := range task.component.GetOutputDefinitions().GetParameters() {
		request.OutputParameterTypes[name] = parameter.GetParameterType()
	}

	reference, err := c.options.Executor.Submit(ctx, request)
	if err != nil {
		// A terminal condition means nothing was launched.
		return attemptOutcome{failure: fmt.Sprintf("the task could not be started: %v", err), resolved: runtime.ConditionOf(err).Terminal()}
	}
	outcome := attemptOutcome{reference: &reference}
	encoded, err := json.Marshal(reference)
	if err == nil {
		err = c.options.Runs.SetAttemptReference(identity.TaskID, identity.AttemptID, string(encoded))
	}
	if err != nil {
		outcome.failure = fmt.Sprintf("the task was started but its execution reference could not be recorded: %v", err)
		return outcome
	}

	result, err := c.options.Executor.Wait(ctx, reference)
	if err != nil {
		outcome.failure = fmt.Sprintf("the task's outcome is unknown; its workload was not resubmitted: %v", err)
		return outcome
	}
	outcome.resolved = true
	if err := c.retainLogs(ctx, reference, executorInput); err != nil {
		// A task is not failed for its log, but the gap must be visible.
		glog.Warningf("The log of attempt %s could not be retained: %v", identity.AttemptID, err)
	}
	if result.Failure != nil {
		outcome.failure = result.Failure.Message
		return outcome
	}
	outcome.output = &pipelinespec.ExecutorOutput{ParameterValues: result.OutputParameters, Artifacts: result.OutputArtifacts}
	return outcome
}

// withoutLogs returns the executor input without the log artifact, which is
// not something the component produces.
func withoutLogs(executorInput *pipelinespec.ExecutorInput) *pipelinespec.ExecutorInput {
	if _, declared := executorInput.GetOutputs().GetArtifacts()[executorLogsKey]; !declared {
		return executorInput
	}
	stripped := &pipelinespec.ExecutorInput{Inputs: executorInput.GetInputs(), Outputs: &pipelinespec.ExecutorInput_Outputs{
		Parameters: executorInput.GetOutputs().GetParameters(),
		OutputFile: executorInput.GetOutputs().GetOutputFile(),
		Artifacts:  map[string]*pipelinespec.ArtifactList{},
	}}
	for key, artifacts := range executorInput.GetOutputs().GetArtifacts() {
		if key != executorLogsKey {
			stripped.Outputs.Artifacts[key] = artifacts
		}
	}
	return stripped
}

// retainLogs copies the attempt's log to the artifact the driver declared for
// it, so that the log outlives the executor's resources.
func (c *Coordinator) retainLogs(ctx context.Context, reference runtime.ExecutionReference, executorInput *pipelinespec.ExecutorInput) error {
	declared := executorInput.GetOutputs().GetArtifacts()[executorLogsKey].GetArtifacts()
	if len(declared) != 1 {
		return nil
	}
	source, err := c.options.Executor.Logs(ctx, reference)
	if err != nil {
		return err
	}
	prefix, key, err := objectstore.SplitObjectURI(declared[0].GetUri())
	if err != nil {
		return err
	}
	bucketConfig, err := objectstore.ParseBucketPathToConfig(prefix)
	if err != nil {
		return err
	}
	bucket, err := objectstore.OpenBucket(ctx, nil, "", bucketConfig, nil)
	if err != nil {
		return err
	}
	defer bucket.Close()
	writer, err := bucket.NewWriter(ctx, key, nil)
	if err != nil {
		return err
	}
	if err := source.Stream(ctx, false, writer); err != nil {
		_ = writer.Close()
		return err
	}
	return writer.Close()
}
