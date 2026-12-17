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

package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/golang/glog"
	"github.com/google/uuid"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	"github.com/kubeflow/pipelines/backend/src/v2/driver"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// referenceWrites is how often the recording of a launched workload's
// reference is tried.
const referenceWrites = 3

// recordTimeout bounds the recording of a task's result: a few writes to the
// API, made on a context of their own that the worker's stop does not cancel.
// A stop waits for a record that has begun instead of cutting it short, which
// would store a component that succeeded as failed; the API server serves
// until its worker has stopped. It is the bound a launcher in a pod gives its
// finalization after a SIGTERM, and the API client one write.
const recordTimeout = 30 * time.Second

// Retry defaults of the pipeline spec.
const (
	defaultBackoffFactor      = 2.0
	defaultBackoffMaxDuration = time.Hour
)

// iterationIndex returns the launcher's form of a DAG's iteration index.
func iterationIndex(d dag) *int64 {
	if d.iteration < 0 {
		return nil
	}
	index := int64(d.iteration)
	return &index
}

// launcherOptions returns the options under which a task's result is
// recorded, the same ones its launcher would run with in a pod.
func (r *run) launcherOptions(d dag, options driverOptionsView, attemptID string) *component.LauncherV2Options {
	return &component.LauncherV2Options{
		Namespace:      r.base.Namespace,
		PodName:        "kfp-" + attemptID,
		PodUID:         attemptID,
		PipelineName:   r.base.PipelineName,
		PublishLogs:    r.base.PublishLogs,
		ComponentSpec:  options.component,
		TaskSpec:       options.task,
		ScopePath:      options.scope,
		Run:            options.run,
		ParentTask:     options.parent,
		IterationIndex: iterationIndex(d),
		PipelineSpec:   r.plan.specStruct,
		LauncherConfig: r.launcherConfig,
	}
}

// driverOptionsView is what recording a task needs from its driver options.
type driverOptionsView struct {
	component *pipelinespec.ComponentSpec
	task      *pipelinespec.PipelineTaskSpec
	scope     util.ScopePath
	run       *apiv2.Run
	parent    *apiv2.PipelineTask
}

// executeImporter records an imported artifact. An importer runs no workload:
// the launcher's importer does all of it against the API.
func (r *run) executeImporter(d dag, name string, task *pipelinespec.PipelineTaskSpec, importerComponent *pipelinespec.ComponentSpec, importer *pipelinespec.PipelineDeploymentConfig_ImporterSpec, scope util.ScopePath) outcome {
	options, err := r.driverOptions(d, name, task, importerComponent, scope)
	if err != nil {
		return r.lost(err)
	}
	launcherOptions := r.launcherOptions(d, driverOptionsView{
		component: importerComponent, task: task, scope: scope, run: options.Run, parent: options.ParentTask,
	}, uuid.NewString())
	launcherOptions.ImporterSpec = importer
	launcher, err := component.NewImporterLauncher(launcherOptions, r.coordinator.clients)
	if err != nil {
		return r.fail("task %q failed: %v", name, err)
	}
	if err := launcher.Execute(r.ctx); err != nil {
		return r.failTask(d, name, fmt.Sprintf("task %q failed: %v", name, err))
	}
	return succeeded
}

// failTask fails the run over a task whose driver or importer returned an
// error, once the task itself is stored as over. A driver and an importer
// store their task's failure themselves. When they could not, because the API
// could not be reached at that moment, the task is still stored as running,
// or is not stored at all, and a run recorded as failed over it would
// contradict its own tasks for good.
//
// The task's failure is therefore stored here if it is not yet. If that
// cannot be done either, or no task was created, the run has no outcome: it
// is left unfinished, and whoever continues it ends the task, or starts one
// that was never created.
func (r *run) failTask(d dag, name, message string) outcome {
	current, err := r.freshRun()
	if err != nil {
		return r.lost(fmt.Errorf("%s; whether that is recorded could not be read: %w", message, err))
	}
	var stored *apiv2.PipelineTask
	for _, task := range current.GetTasks() {
		if task.GetParentTaskId() == d.taskID && task.GetName() == name && iterationOf(task) == d.iteration {
			stored = task
			break
		}
	}
	if stored == nil {
		return r.lost(fmt.Errorf("%s, and no task could be recorded for it", message))
	}
	if stored.GetState() == apiv2.PipelineTask_RUNNING {
		if err := r.storeFailure(stored, message); err != nil {
			return r.lost(err)
		}
	}
	return r.fail("%s", message)
}

// storeFailure stores a task that is recorded as running as failed.
func (r *run) storeFailure(task *apiv2.PipelineTask, message string) error {
	task.State = apiv2.PipelineTask_FAILED
	task.StatusMetadata = &apiv2.PipelineTask_StatusMetadata{Message: message}
	task.EndTime = timestamppb.Now()
	if _, err := r.coordinator.options.API.UpdateTask(r.ctx, &apiv2.UpdateTaskRequest{TaskId: task.GetTaskId(), RunId: r.id, Task: task}); err != nil {
		return fmt.Errorf("record the failure of task %q: %w", task.GetName(), err)
	}
	return nil
}

// executeContainer resolves a container task, runs it on the executor, with
// retries if its policy asks for them, and records the result.
func (r *run) executeContainer(d dag, name string, task *pipelinespec.PipelineTaskSpec, containerComponent *pipelinespec.ComponentSpec, container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec, scope util.ScopePath) outcome {
	c := r.coordinator
	options, err := r.driverOptions(d, name, task, containerComponent, scope)
	if err != nil {
		return r.lost(err)
	}
	options.Container = container
	// Keeps the outputs of this execution apart from those of any other
	// execution of the task, such as another loop iteration's.
	options.OutputPathPrefix = uuid.NewString()

	// The driver resolves inputs, evaluates the condition, checks the cache
	// and creates the task. On an error it records the task as failed, if
	// it can: see failTask.
	execution, err := driver.Container(r.ctx, options, c.clients)
	if err != nil {
		return r.failTask(d, name, fmt.Sprintf("task %q failed: %v", name, err))
	}
	if !execution.WillTrigger() {
		return skipped
	}
	if execution.Cached != nil && *execution.Cached {
		return succeeded
	}
	recorded, err := r.task(execution.TaskID)
	if err != nil {
		return r.lost(err)
	}
	return r.runContainer(containerExecution{
		dag: d, name: name, task: task, component: containerComponent, container: container, scope: scope,
		run: options.Run, parent: options.ParentTask, recorded: recorded, executorInput: execution.ExecutorInput,
	}, 0, nil)
}

// containerExecution is a container task whose inputs are resolved and whose
// task is recorded: everything that running it and recording its result
// needs.
type containerExecution struct {
	dag       dag
	name      string
	task      *pipelinespec.PipelineTaskSpec
	component *pipelinespec.ComponentSpec
	container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
	scope     util.ScopePath
	run       *apiv2.Run
	parent    *apiv2.PipelineTask
	recorded  *apiv2.PipelineTask
	// executorInput is the driver's, before anything specific to an attempt.
	executorInput *pipelinespec.ExecutorInput
}

// runContainer runs the task's attempts and records its result.
//
// retry is the number of retries already used. started, when not nil, is the
// attempt an earlier execution of the run left in flight: it is continued
// instead of a new one being launched.
func (r *run) runContainer(e containerExecution, retry int, started *Attempt) outcome {
	c := r.coordinator
	taskID := e.recorded.GetTaskId()
	// As the driver does when it builds a pod: the image may be a pipeline
	// parameter, and arguments may be structured or name input parameters.
	// What is left for the executor are the placeholders of outputs.
	container, err := driver.ResolveContainer(e.container, e.component, e.executorInput)
	if deferred := workspaceParametersLeft(e.executorInput); err == nil && deferred != nil {
		// Where the run's workspace is, is for the executor to say: a
		// workload that runs in place of a container is given the directory
		// itself, not the path it is mounted at. An input parameter that
		// names the workspace is therefore left in the command and the
		// arguments as its placeholder, which the executor substitutes with
		// the value its workload sees, as it does the placeholders of
		// outputs.
		var left *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
		if left, err = driver.ResolveContainer(e.container, e.component, deferred); err == nil {
			container.Command, container.Args = left.GetCommand(), left.GetArgs()
		}
	}
	if err != nil {
		// Nothing is launched; the task is recorded as failed.
		return r.record(e, uuid.NewString(), e.executorInput, attemptOutcome{resolved: true, failure: err.Error(), condition: runtime.FatalInfrastructureFailure})
	}
	request := runtime.TaskExecutionRequest{
		Container:            container,
		OutputParameterTypes: map[string]pipelinespec.ParameterType_ParameterTypeEnum{},
	}
	for parameter, definition := range e.component.GetOutputDefinitions().GetParameters() {
		request.OutputParameterTypes[parameter] = definition.GetParameterType()
	}
	if driver.NeedsWorkspaceMount(e.executorInput) {
		attachment, err := r.attachWorkspace()
		if err != nil {
			// Nothing is launched; the task is recorded as failed.
			return r.record(e, uuid.NewString(), e.executorInput, attemptOutcome{resolved: true, failure: err.Error(), condition: runtime.FatalInfrastructureFailure})
		}
		request.Workspace = attachment
	}
	stored, err := encodeAttemptRequest(e.executorInput)
	if err != nil {
		return r.lost(err)
	}

	// The time the policy allows for retries is counted from the submission
	// of the task's first attempt, which is recorded with the task's
	// attempts: a worker that takes over counts from the same moment.
	budget := &retryBudget{limit: retryTimeLimit(e.task.GetRetryPolicy()), allowsRetries: e.task.GetRetryPolicy().GetMaxRetryCount() > 0, created: time.Now()}
	if created := e.recorded.GetCreateTime(); created.GetSeconds() > 0 {
		budget.created = created.AsTime()
	}
	if started != nil {
		budget.start = started.FirstSubmitted
	}
	// The task's log is the one of the last attempt that was launched. A
	// retry that is given up before it is launched has none: the attempt
	// before it ran, and its log is the task's.
	logged := forAttempt(e.executorInput, max(retry-1, 0))

	attemptID := uuid.NewString()
	switch {
	case started != nil && started.RetryDecided:
		// The earlier worker stopped between deciding the retry and
		// recording its attempt. What the attempt before it holds is
		// released, if it was not yet, and the retry takes its place.
		identity := runtime.TaskAttemptIdentity{RunID: r.id, TaskID: taskID, AttemptID: started.AttemptID}
		over := attemptOutcome{resolved: true, failure: terminatedMessage}
		if started.Reference != "" {
			over.reference = &runtime.ExecutionReference{}
			if err := json.Unmarshal([]byte(started.Reference), over.reference); err != nil {
				return r.fail("task %q cannot be continued: the execution reference of its attempt is unreadable: %v", e.name, err)
			}
		} else if recoverer, recovers := c.options.Executor.(runtime.LostTaskRecoverer); recovers {
			// No reference was recorded. The workload is looked for by its
			// attempt, as settling an attempt does, so that what it left is
			// released before the retry replaces the attempt's record.
			recovered, err := find(r.ctx, recoverer, identity, nil, false)
			if err != nil || recovered.State == runtime.RecoveryUnknown {
				return r.lost(fmt.Errorf("the workload of the failed attempt of task %q cannot be looked for, and its retry waits until it can: %v", e.name, err))
			}
			if recovered.Reference != nil {
				// Recorded before the cleanup, which can remove the workload
				// and fail on the rest: the reference is then all that leads
				// the next worker to what was staged for it.
				encoded, err := json.Marshal(recovered.Reference)
				if err == nil {
					err = c.options.Runs.SetAttemptReference(taskID, started.AttemptID, string(encoded))
				}
				if err != nil {
					return r.lost(fmt.Errorf("record the reference of the failed attempt of task %q: %w", e.name, err))
				}
			}
			over.reference = recovered.Reference
		}
		if !r.cleanUpEventually(identity, over) {
			// The run was stopped meanwhile, or the worker is stopping.
			return r.record(e, started.AttemptID, logged, over)
		}
		if err := c.options.Runs.StartAttempt(r.id, taskID, attemptID, retry, stored, started.NotBefore); err != nil {
			return r.lost(err)
		}
		started = &Attempt{TaskID: taskID, AttemptID: attemptID, Retry: retry, Request: started.Request, NotBefore: started.NotBefore}
	case started != nil:
		attemptID = started.AttemptID
	default:
		if err := c.options.Runs.StartAttempt(r.id, taskID, attemptID, retry, stored, time.Time{}); err != nil {
			// Durable before submission: a crash after launch must leave a
			// trace of the workload.
			return r.lost(err)
		}
	}

	var result attemptOutcome
	for ; ; retry++ {
		executorInput := forAttempt(e.executorInput, retry)
		request.Identity = runtime.TaskAttemptIdentity{RunID: r.id, TaskID: taskID, AttemptID: attemptID}
		request.Container = withRetryIndex(container, retry)
		request.ExecutorInput = withoutLogs(executorInput)
		if started != nil {
			result = r.adopt(request, executorInput, *started, budget)
			started = nil
		} else {
			result = r.attempt(request, executorInput, retry, budget)
		}
		if !result.unlaunched {
			logged = executorInput
		}
		wait, again := retryAfter(e.task.GetRetryPolicy(), retry, result, budget.elapsed(), rand.Float64())
		if !again || r.stopping() {
			break
		}
		if scale := c.options.RetryBackoffScale; scale > 0 {
			wait = time.Duration(float64(wait) * scale)
		}
		// The attempt is over and will be replaced: release what it holds.
		// Its log was retained under its own name. If it was not, the retry
		// waits until it is: a task has one recorded attempt, and replacing
		// this one would leave its workload, and its log, without a record.
		// Trouble with the log store postpones the retry; it does not
		// change what the pipeline does.
		if result.logUnretained {
			if !r.retainLogsEventually(*result.reference, executorInput) {
				break
			}
			result.logUnretained = false
		}
		// That the task is retried is recorded before the attempt is cleaned
		// up. What is left of a workload is the only other record of how it
		// ended, and a worker that takes over once it is gone would take it
		// for a workload that was lost.
		notBefore := time.Now().Add(wait)
		if err := c.options.Runs.DecideRetry(taskID, attemptID, retry+1, notBefore); err != nil {
			return r.lost(err)
		}
		if !r.cleanUpEventually(request.Identity, result) {
			break
		}
		// The next attempt is recorded before the wait, in place of this
		// one, so that a worker that takes over during the wait finds the
		// retry to continue with.
		attemptID = uuid.NewString()
		if err := c.options.Runs.StartAttempt(r.id, taskID, attemptID, retry+1, stored, notBefore); err != nil {
			return r.lost(err)
		}
		request.Identity.AttemptID = attemptID
		glog.Infof("Run %s: task %q failed (%s); retry %d of %d in %s", r.id, e.name, result.failure, retry+1, e.task.GetRetryPolicy().GetMaxRetryCount(), wait)
		if !r.sleep(time.Until(notBefore)) {
			// Stopped during the wait: the new attempt launched nothing.
			result = attemptOutcome{resolved: true, failure: terminatedMessage, unlaunched: true}
			break
		}
	}
	return r.record(e, request.Identity.AttemptID, logged, result)
}

// record writes a container task's result to the API and releases its last
// attempt.
func (r *run) record(e containerExecution, attemptID string, executorInput *pipelinespec.ExecutorInput, result attemptOutcome) outcome {
	c := r.coordinator
	if r.ctx.Err() != nil {
		// The worker is stopping, and nothing can be recorded any more. The
		// task stays running, with its attempt, for the next worker, which
		// finds the workload or its result through the executor.
		return failed
	}
	encoded, err := protojson.Marshal(executorInput)
	if err != nil {
		return r.lost(err)
	}
	launcherOptions := r.launcherOptions(e.dag, driverOptionsView{
		component: e.component, task: e.task, scope: e.scope, run: e.run, parent: e.parent,
	}, attemptID)
	launcherOptions.Task = e.recorded
	// A record that is cut short is made again from the attempt, which is
	// kept for it: the task is not stored as failed over it, and the record
	// made again gets back the artifacts the first one created.
	launcherOptions.LeaveTaskWhenContextEnds = true
	launcherOptions.ArtifactOperationIDPrefix = attemptID
	launcher, err := component.NewLauncherV2(string(encoded), append(append([]string{}, e.container.GetCommand()...), e.container.GetArgs()...), launcherOptions, c.clients)
	if err != nil {
		return r.lost(err)
	}
	launcher.WithObjectStore(publishedElsewhere{})

	var failure error
	if result.failure != "" {
		failure = errors.New(result.failure)
	}
	// See recordTimeout. A record that is not over in time does not store the
	// task as failed: its attempt is kept, and the record is made again.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), recordTimeout)
	defer cancel()
	recordErr := launcher.RecordExecution(recordCtx, result.output, failure)
	identity := runtime.TaskAttemptIdentity{RunID: r.id, TaskID: e.recorded.GetTaskId(), AttemptID: attemptID}
	// Whether the task's final state is stored is a question of its own. The
	// launcher returns a failed task's failure also when it stored it, so an
	// error alone does not say.
	if errors.Is(recordErr, component.ErrTaskNotRecorded) {
		// Nothing of the outcome is stored: the task is still recorded as
		// running. The attempt is the only thing that leads back to what its
		// workload did, so it is kept, with the workload's resources, and
		// the run is left unfinished. Whoever continues the run finds the
		// workload through the attempt and records its outcome then, whether
		// the component succeeded or failed. That holds as well for an
		// attempt whose workload could not be confirmed stopped: a run
		// recorded as canceled or failed over a task stored as running
		// would not be continued by anyone.
		glog.Warningf("Run %s: the outcome of task %q could not be recorded; its attempt is kept for the run to be continued from: %v", r.id, e.name, recordErr)
		return r.lost(fmt.Errorf("record the outcome of task %q: %w", e.name, recordErr))
	}
	switch {
	case !result.resolved:
		// An attempt whose workload may still exist keeps its row and
		// resources, so that it can be found and stopped.
	case result.logUnretained:
		// The workload's resources are the only place its log is. The
		// attempt stays recorded, and whoever settles the run's attempts
		// copies the log before releasing them.
	default:
		r.release(identity, result)
	}
	switch {
	case failure != nil:
		return r.fail("task %q failed: %s", e.name, result.failure)
	case recordErr != nil:
		// The launcher stored the task as failed, with this reason.
		return r.fail("task %q succeeded but its result could not be recorded: %v", e.name, recordErr)
	default:
		return succeeded
	}
}

// cleanUp releases the backend resources of a settled attempt. It reports
// false, and keeps the attempt's row, when that failed.
func (r *run) cleanUp(identity runtime.TaskAttemptIdentity, result attemptOutcome) bool {
	if result.reference == nil {
		return true
	}
	if err := r.coordinator.options.Executor.Cleanup(r.ctx, *result.reference); err != nil {
		glog.Warningf("Attempt %s could not be cleaned up and is kept for a later retry: %v", identity.AttemptID, err)
		return false
	}
	return true
}

// attachWorkspace returns what a task's workload needs to reach the run's
// workspace.
func (r *run) attachWorkspace() (*runtime.WorkspaceAttachment, error) {
	if r.workspace == nil {
		return nil, errors.New("the task uses the pipeline run workspace, but the pipeline does not configure one; set a workspace in the pipeline's configuration")
	}
	target := runtime.ExecutionTarget{Executor: r.coordinator.options.Executor.Type()}
	attachment, err := r.workspace.provisioner.ResolveAttachment(r.ctx, r.workspace.reference, target)
	if err != nil {
		return nil, fmt.Errorf("failed to attach the run's workspace: %w", err)
	}
	return &attachment, nil
}

// release cleans up a settled attempt's backend resources and removes its
// row. It reports whether both happened; if not, the row is kept so that the
// cleanup can be retried.
func (r *run) release(identity runtime.TaskAttemptIdentity, result attemptOutcome) bool {
	c := r.coordinator
	if !r.cleanUp(identity, result) {
		return false
	}
	if err := c.options.Runs.FinishAttempt(identity.TaskID, identity.AttemptID); err != nil {
		glog.Warningf("The record of attempt %s could not be removed: %v", identity.AttemptID, err)
		return false
	}
	// An attempt that kept its capacity when an earlier execution of the
	// run left it, and was continued here without acquiring any, gives that
	// capacity back now that its workload is over.
	c.returnSlot(identity.AttemptID)
	return true
}

// sleep waits for a retry's backoff. It reports false if the run was stopped
// meanwhile. Waiting occupies no executor capacity.
func (r *run) sleep(wait time.Duration) bool {
	if wait <= 0 {
		return !r.stopping()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-r.active.Done():
		return false
	}
}

// retryAfter decides whether a failed attempt is retried and after how long.
//
// A task without a policy, or with a zero count, is never retried. A failure
// the executor marked fatal, or an outcome that is unknown, is never retried
// automatically under any policy: repeating it could repeat work that
// already happened.
//
// The wait is the policy's backoff, which grows by its factor with each
// retry. After an infrastructure failure it is at least
// infrastructureBackoff, which jitter spreads: whatever the pipeline asks
// for, a failing backend is given time before it is tried again.
//
// The policy's maximum duration is the time it allows for retries, counted
// from the task's first attempt, of which elapsed has passed. A retry whose
// wait would end after it is not made. Argo Workflows decides the same way.
func retryAfter(policy *pipelinespec.PipelineTaskSpec_RetryPolicy, retriesUsed int, result attemptOutcome, elapsed time.Duration, jitter float64) (time.Duration, bool) {
	if result.failure == "" || !result.resolved || retriesUsed >= int(policy.GetMaxRetryCount()) {
		return 0, false
	}
	userFailure := result.condition == runtime.UserWorkloadFailure || result.condition == runtime.InvalidDeclaredOutput
	infrastructureFailure := result.condition == runtime.RetryableInfrastructureFailure
	switch policy.GetPolicy() {
	case pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE:
		if !userFailure {
			return 0, false
		}
	case pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ALWAYS:
		if !userFailure && !infrastructureFailure {
			return 0, false
		}
	default:
		// ON_ERROR, ON_TRANSIENT_ERROR, and a policy that names no kind,
		// as set_retry() in the SDK leaves it without its policy argument.
		// That one is the deployment's to decide, and KFP's bundled Argo
		// Workflows configuration decides OnError.
		if !infrastructureFailure {
			return 0, false
		}
	}
	factor := policy.GetBackoffFactor()
	if factor <= 0 {
		factor = defaultBackoffFactor
	}
	// In floating point, which a wait that has grown beyond any duration
	// does not overflow.
	wait := 0.0
	if base := policy.GetBackoffDuration().AsDuration(); base > 0 {
		wait = float64(base) * math.Pow(factor, float64(retriesUsed))
	}
	if infrastructureFailure {
		wait = math.Max(wait, float64(infrastructureBackoff(retriesUsed, jitter)))
	}
	if float64(max(elapsed, 0))+wait > float64(retryTimeLimit(policy)) {
		return 0, false
	}
	return time.Duration(wait), true
}

// retryTimeLimit returns the time a policy allows for retries, counted from
// the task's first attempt.
func retryTimeLimit(policy *pipelinespec.PipelineTaskSpec_RetryPolicy) time.Duration {
	if policy.GetBackoffMaxDuration() != nil {
		return policy.GetBackoffMaxDuration().AsDuration()
	}
	return defaultBackoffMaxDuration
}

// retryBudget is the time a task's retry policy allows for retries.
type retryBudget struct {
	limit time.Duration
	// allowsRetries is false for a policy that allows none. Such a budget is
	// never used, and its start is not written.
	allowsRetries bool
	// start is when the task's first attempt was submitted, to the second,
	// or zero before that.
	start time.Time
	// created is when the task was created. It stands in for start when no
	// submission of the task is recorded.
	created time.Time
}

// begun returns when the budget started.
func (b *retryBudget) begun() time.Time {
	if b.start.IsZero() {
		return b.created
	}
	return b.start
}

// elapsed returns how much of the budget has passed.
func (b *retryBudget) elapsed() time.Duration {
	return time.Since(b.begun())
}

// deadline returns when the budget is over: no retry is launched after it.
func (b *retryBudget) deadline() time.Time {
	return b.begun().Add(b.limit)
}

// Retries after an infrastructure failure wait at least this long, doubling
// with each retry, whatever the pipeline's own backoff says.
const (
	infrastructureBackoffBase = time.Second
	infrastructureBackoffMax  = time.Minute
)

// infrastructureBackoff returns the least wait before the retry that follows
// an infrastructure failure. jitter, in [0, 1), spreads it over the upper half
// of the doubled base, so that tasks that failed together do not all come
// back together.
func infrastructureBackoff(retriesUsed int, jitter float64) time.Duration {
	wait := time.Duration(float64(infrastructureBackoffBase) * math.Pow(2, float64(retriesUsed)))
	if wait > infrastructureBackoffMax || wait <= 0 {
		wait = infrastructureBackoffMax
	}
	return wait/2 + time.Duration(jitter*float64(wait/2))
}

// attemptOutcome is what one attempt produced.
type attemptOutcome struct {
	// output is set when the component succeeded.
	output *pipelinespec.ExecutorOutput
	// failure explains an unsuccessful attempt.
	failure string
	// condition classifies the failure.
	condition runtime.FailureCondition
	// resolved is false when the workload's fate is unknown.
	resolved bool
	// reference is set once the executor has launched a workload.
	reference *runtime.ExecutionReference
	// logUnretained is set when the workload's log could not be copied to
	// its artifact. The executor's copy is then the only one, and the
	// attempt keeps the workload's resources until the copy succeeds.
	logUnretained bool
	// unlaunched is set when the attempt was given up before it was
	// submitted: nothing of it exists, not even a log.
	unlaunched bool
}

// acquire takes one unit of executor capacity. It reports false if the run
// was stopped while waiting.
func (r *run) acquire() bool {
	slots := r.coordinator.slots
	if slots == nil {
		return !r.stopping()
	}
	select {
	case slots <- struct{}{}:
		return true
	case <-r.active.Done():
		return false
	}
}

func (r *run) releaseSlot() {
	if slots := r.coordinator.slots; slots != nil {
		<-slots
	}
}

// attempt submits the task to the executor, waits for its result and retains
// its log. It holds executor capacity from submission until the workload is
// known to have stopped. retry is the number of the attempt: 0 for the first.
//
// Whether a new attempt is launched is decided here, and only here, for every
// path that submits one: a first attempt or a retry, in an uninterrupted
// execution or taken over with an attempt that was recorded and not
// launched. It is decided once capacity is held, immediately before the
// submission, since an attempt can wait long before that: for its backoff,
// the log and the cleanup of the attempt before it, a worker that was not
// running, and capacity. Nothing is launched for a run that is being
// stopped, and no retry after the budget's deadline.
func (r *run) attempt(request runtime.TaskExecutionRequest, executorInput *pipelinespec.ExecutorInput, retry int, budget *retryBudget) attemptOutcome {
	identity := request.Identity
	if !r.acquire() {
		return attemptOutcome{failure: terminatedMessage, resolved: true, unlaunched: true}
	}
	if r.stopping() {
		// The run was stopped while the task waited for capacity, and the
		// wait happened to end with a free slot instead of with the stop.
		// Nothing is started for a stopped run, and stopping a workload
		// after the fact does not undo its having started.
		r.releaseSlot()
		return attemptOutcome{failure: terminatedMessage, resolved: true, unlaunched: true}
	}
	if retry > 0 && time.Now().After(budget.deadline()) {
		r.releaseSlot()
		return attemptOutcome{resolved: true, unlaunched: true, failure: fmt.Sprintf("the task failed and its retry was not started: the time its retry policy allows for retries, %s from the task's first attempt, was over before the retry could be launched", budget.limit)}
	}
	if retry == 0 && budget.start.IsZero() && budget.allowsRetries {
		// The budget starts here, not when the task was created: the time
		// the task waited for capacity is not the retries'. It is kept to the
		// second, as it is stored.
		budget.start = time.Now().Truncate(time.Second)
		if err := r.coordinator.options.Runs.SetFirstSubmission(identity.TaskID, identity.AttemptID, budget.start); err != nil {
			glog.Warningf("Run %s: when task %s was first submitted could not be recorded; a worker that takes over counts the time for its retries from when it was created: %v", r.id, identity.TaskID, err)
		}
	}
	result := r.submitAndObserve(request, executorInput)
	r.releaseSlotOf(identity, result)
	return result
}

func (r *run) submitAndObserve(request runtime.TaskExecutionRequest, executorInput *pipelinespec.ExecutorInput) attemptOutcome {
	c := r.coordinator
	// With the run's context, not the worker's: a submission can take as
	// long as pulling an image takes, and a run that is stopped meanwhile
	// does not wait for it. What a submission that was given up left
	// behind, if anything, is looked for below like that of any other whose
	// outcome is not known.
	reference, err := c.options.Executor.Submit(r.active, request)
	if err == nil {
		return r.observe(request.Identity, reference, executorInput)
	}
	condition := runtime.ConditionOf(err)
	// A terminal condition means nothing was launched.
	unstarted := attemptOutcome{failure: fmt.Sprintf("the task could not be started: %v", err), condition: condition, resolved: condition.Terminal()}
	// When the run was stopped, that is why: the task is one of a stopped
	// run, not one that failed to start and might be retried.
	givenUp := func(outcome attemptOutcome) attemptOutcome {
		if outcome.resolved && r.ctx.Err() == nil && r.stopping() {
			return attemptOutcome{failure: terminatedMessage, resolved: true}
		}
		return outcome
	}
	recoverer, recovers := c.options.Executor.(runtime.LostTaskRecoverer)
	if condition != runtime.UncertainSubmission || !recovers {
		return givenUp(unstarted)
	}
	// The executor does not know whether the workload was launched: its
	// backend accepted the request, say, and the answer was lost. The
	// attempt's identity is recorded, so the executor can look for the
	// workload by it. The task is not failed over a workload that runs,
	// and no second one is submitted.
	// A run that is being stopped must not have its launch completed: the
	// workload is only looked for then, to be stopped.
	recovered, recoverErr := find(r.ctx, recoverer, request.Identity, nil, !r.stopping())
	// A backend that lost an answer may not give the next one either. It is
	// asked again until it says what became of the workload: until then the
	// workload may run, and the task must not be failed over it. Only a
	// worker that stops gives up, and leaves the attempt for the next one.
	// A run that is stopped meanwhile asks once more, to stop what it finds.
	for pause, asked := c.options.ReconcileInterval, r.stopping(); recoverErr != nil || recovered.State == runtime.RecoveryUnknown; {
		if r.ctx.Err() != nil || asked {
			return unstarted
		}
		glog.Warningf("Run %s: the workload of attempt %s, whose submission was uncertain, cannot be looked for and is looked for again in %s: %v", r.id, request.Identity.AttemptID, pause, recoverErr)
		asked = !r.sleep(pause)
		if r.ctx.Err() != nil {
			return unstarted
		}
		if pause *= 2; pause > maxReconcileInterval {
			pause = maxReconcileInterval
		}
		recovered, recoverErr = find(r.ctx, recoverer, request.Identity, nil, !r.stopping())
	}
	switch {
	case recovered.State == runtime.RecoveryStopped:
		// Nothing of the attempt exists: the submission did not happen.
		unstarted.resolved = true
		unstarted.condition = runtime.RetryableInfrastructureFailure
		return givenUp(unstarted)
	case recovered.State == runtime.RecoveryCompleted && recovered.Result != nil:
		return r.resultOf(recovered.Reference, *recovered.Result, executorInput)
	case recovered.Reference == nil:
		return unstarted
	}
	glog.Infof("Run %s: the submission of attempt %s was uncertain, and its workload was found: %v", r.id, request.Identity.AttemptID, err)
	return r.observe(request.Identity, *recovered.Reference, executorInput)
}

// releaseSlotOf returns an attempt's unit of executor capacity, unless its
// workload may still exist: capacity is only free again once the workload is
// known to have ended. The unit of a workload whose fate stays unknown is
// held until its attempt is settled, see returnSlot, or the worker restarts
// and counts what is running afresh.
func (r *run) releaseSlotOf(identity runtime.TaskAttemptIdentity, result attemptOutcome) {
	if result.resolved || r.ctx.Err() != nil {
		r.releaseSlot()
		return
	}
	glog.Warningf("Run %s: attempt %s keeps its executor capacity, because its workload may still be running", r.id, identity.AttemptID)
	r.coordinator.holdSlot(identity.AttemptID)
}

// observe records the workload's reference, waits for its result and retains
// its log.
func (r *run) observe(identity runtime.TaskAttemptIdentity, reference runtime.ExecutionReference, executorInput *pipelinespec.ExecutorInput) attemptOutcome {
	c := r.coordinator
	result := attemptOutcome{reference: &reference}
	encoded, err := json.Marshal(reference)
	for try := 1; err == nil; try++ {
		if err = c.options.Runs.SetAttemptReference(identity.TaskID, identity.AttemptID, string(encoded)); err == nil {
			break
		}
		if try == referenceWrites || !r.sleep(c.options.ReconcileInterval) {
			break
		}
		err = nil
	}
	if err != nil {
		// The workload runs, and may well succeed. It is waited for with
		// the reference at hand: failing the task now would leave a workload
		// running that nobody watches or stops. What is lost without the
		// record is only the way back to it for another worker, if this one
		// stops first, and an executor that finds a workload by its attempt
		// does not need the reference even then.
		glog.Warningf("Run %s: the execution reference of attempt %s could not be recorded; its workload is waited for all the same: %v", r.id, identity.AttemptID, err)
	}

	var executed runtime.TaskExecutionResult
	pause := c.options.ReconcileInterval
	for {
		executed, err = c.options.Executor.Wait(r.active, reference)
		if err == nil {
			break
		}
		if r.ctx.Err() != nil {
			// The worker is stopping. The workload goes on, and the next
			// worker finds it through this attempt.
			result.failure = fmt.Sprintf("the worker stopped while the task was running: %v", err)
			return result
		}
		if r.stopping() {
			// The user stopped the run. The workload is stopped too, and its
			// log kept: it shows how far the task got.
			cancellation, cancelErr := c.options.Executor.Cancel(r.ctx, reference)
			if cancelErr != nil || cancellation.State != runtime.TerminationConfirmed {
				result.failure = fmt.Sprintf("the run was stopped but the task's workload could not be confirmed stopped (%s): %v", cancellation.State, cancelErr)
				return result
			}
			result.resolved = true
			result.failure = terminatedMessage
			// A workload that was removed before it started has no log,
			// and nothing is left to ask for one.
			result.logUnretained = !cancellation.NeverRan && !r.retainLogs(reference, executorInput)
			return result
		}
		recoverer, recovers := c.options.Executor.(runtime.LostTaskRecoverer)
		if runtime.ConditionOf(err) != runtime.ObservationError || !recovers {
			result.failure = fmt.Sprintf("the task's outcome is unknown; its workload was not resubmitted: %v", err)
			result.condition = runtime.ConditionOf(err)
			return result
		}
		// The executor's backend could not be asked, which says nothing
		// about the workload. The task stays as it is while the backend is
		// asked again; it is neither failed nor submitted a second time.
		glog.Warningf("Run %s: the outcome of attempt %s is unknown and is checked again in %s: %v", r.id, identity.AttemptID, pause, err)
		if !r.sleep(pause) {
			continue
		}
		if pause *= 2; pause > maxReconcileInterval {
			pause = maxReconcileInterval
		}
		recovered, recoverErr := recoverer.Recover(r.ctx, identity, &reference)
		switch {
		case recoverErr != nil || recovered.State == runtime.RecoveryUnknown:
			// Still unreachable: ask again.
		case recovered.State == runtime.RecoveryCompleted && recovered.Result != nil:
			if recovered.Reference != nil {
				reference = *recovered.Reference
			}
			return r.resultOf(&reference, *recovered.Result, executorInput)
		case recovered.State == runtime.RecoveryStopped:
			result.resolved = true
			result.condition = runtime.RetryableInfrastructureFailure
			result.failure = "the task's workload is gone and left no result; it was removed outside the runtime"
			return result
		case recovered.Reference != nil:
			reference = *recovered.Reference
			result.reference = &reference
		}
	}
	return r.resultOf(&reference, executed, executorInput)
}

// resultOf turns what a workload ended with into the attempt's outcome, and
// retains the workload's log.
func (r *run) resultOf(reference *runtime.ExecutionReference, executed runtime.TaskExecutionResult, executorInput *pipelinespec.ExecutorInput) attemptOutcome {
	result := attemptOutcome{reference: reference, resolved: true}
	if reference != nil {
		result.logUnretained = !r.retainLogs(*reference, executorInput)
	}
	if executed.Failure != nil {
		result.failure = executed.Failure.Message
		result.condition = executed.Failure.Condition
		return result
	}
	result.output = &pipelinespec.ExecutorOutput{ParameterValues: executed.OutputParameters, Artifacts: executed.OutputArtifacts}
	return result
}

// retryIndexEnv tells a component which attempt it is: 0 for the first, then
// the retry number. Components use it as they do under Argo Workflows.
const retryIndexEnv = "KFP_RETRY_INDEX"

// withRetryIndex returns the container with the attempt's retry index in its
// environment.
func withRetryIndex(container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec, retry int) *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec {
	indexed := proto.Clone(container).(*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec)
	indexed.Env = append(indexed.Env, &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{Name: retryIndexEnv, Value: fmt.Sprint(retry)})
	return indexed
}

// forAttempt returns the executor input for the given retry of a task. A
// retry keeps the task's output locations but gets its own log, so that the
// log of an earlier attempt is not overwritten.
func forAttempt(executorInput *pipelinespec.ExecutorInput, retry int) *pipelinespec.ExecutorInput {
	logs := executorInput.GetOutputs().GetArtifacts()[executorLogsKey].GetArtifacts()
	if retry == 0 || len(logs) != 1 {
		return executorInput
	}
	retried := proto.Clone(executorInput).(*pipelinespec.ExecutorInput)
	// The UI shows the log with the highest numeric suffix.
	retried.GetOutputs().GetArtifacts()[executorLogsKey].GetArtifacts()[0].Uri = fmt.Sprintf("%s-%d", logs[0].GetUri(), retry)
	return retried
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

// logCopyAttempts is how often a log is copied before the attempt is left
// holding it for a later pass.
const logCopyAttempts = 3

// retainLogs copies the attempt's log to the artifact the driver declared for
// it, so that the log outlives the executor's resources. It reports whether
// the log is retained. A task is not failed for its log: when the copy keeps
// failing, the caller keeps the attempt and the workload's resources, which
// are then the log's only source, for a later pass to copy from.
func (r *run) retainLogs(reference runtime.ExecutionReference, executorInput *pipelinespec.ExecutorInput) bool {
	c := r.coordinator
	var err error
	for attempt := 1; ; attempt++ {
		// The worker's context, not the run's: a log is wanted also of a run
		// that was stopped, but a copy that hangs must not keep a worker
		// that is shutting down from doing so.
		if err = c.copyLogs(r.ctx, reference, executorInput); err == nil || givenUp(reference.Identity.AttemptID, err) {
			return true
		}
		if attempt == logCopyAttempts || r.ctx.Err() != nil {
			break
		}
		select {
		case <-time.After(c.options.ReconcileInterval):
		case <-r.ctx.Done():
		}
	}
	glog.Warningf("The log of attempt %s could not be retained and stays with the %s executor until it can: %v", reference.Identity.AttemptID, c.options.Executor.Type(), err)
	return false
}

// noPlaceForLog is the error of a log whose declared location can never be
// written to, such as a file root this server does not serve. Trying again
// does not change it.
type noPlaceForLog struct{ error }

func (e noPlaceForLog) Unwrap() error { return e.error }

// givenUp reports whether a log's copy failed for good, and says so: the
// log is then not waited for, by a retry or by the cleanup of its workload,
// neither of which it could ever let through.
func givenUp(attemptID string, err error) bool {
	var nowhere noPlaceForLog
	if !errors.As(err, &nowhere) {
		return false
	}
	glog.Errorf("The log of attempt %s is not retained, because the place declared for it cannot be written to; it is not waited for: %v", attemptID, err)
	return true
}

// cleanUpEventually releases the backend resources of an attempt that is to
// be replaced by a retry, again and again with growing pauses, until that
// worked. A cleanup that fails for a moment, because the backend is busy,
// postpones the retry; it does not cost the task the retry its policy
// allows. It reports false if the run was stopped or the worker is stopping
// first; the attempt then still holds its resources.
func (r *run) cleanUpEventually(identity runtime.TaskAttemptIdentity, result attemptOutcome) bool {
	pause := r.coordinator.options.ReconcileInterval
	for !r.cleanUp(identity, result) {
		if !r.sleep(pause) || r.ctx.Err() != nil {
			return false
		}
		if pause *= 2; pause > maxReconcileInterval {
			pause = maxReconcileInterval
		}
	}
	return true
}

// retainLogsEventually copies an attempt's log, again and again with growing
// pauses, until it is retained. It reports false if the run was stopped or
// the worker is stopping first; the attempt then still holds its log.
func (r *run) retainLogsEventually(reference runtime.ExecutionReference, executorInput *pipelinespec.ExecutorInput) bool {
	c := r.coordinator
	pause := c.options.ReconcileInterval
	for {
		if !r.sleep(pause) || r.ctx.Err() != nil {
			return false
		}
		err := c.copyLogs(r.ctx, reference, executorInput)
		if err == nil || givenUp(reference.Identity.AttemptID, err) {
			return true
		}
		glog.Warningf("Run %s: the retry of a task waits for the log of attempt %s to be retained, which is tried again in %s: %v", r.id, reference.Identity.AttemptID, pause, err)
		if pause *= 2; pause > maxReconcileInterval {
			pause = maxReconcileInterval
		}
	}
}

// copyLogs writes the log of an attempt's workload to the artifact declared
// for it in executorInput. It does nothing for a task that declares none.
func (c *Coordinator) copyLogs(ctx context.Context, reference runtime.ExecutionReference, executorInput *pipelinespec.ExecutorInput) error {
	declared := executorInput.GetOutputs().GetArtifacts()[executorLogsKey].GetArtifacts()
	if len(declared) != 1 {
		return nil
	}
	// Before the log is asked for: where it cannot go, it need not be read.
	prefix, key, err := objectstore.SplitObjectURI(declared[0].GetUri())
	if err != nil {
		return noPlaceForLog{err}
	}
	bucketConfig, err := objectstore.ParseBucketPathToConfig(prefix)
	if err != nil {
		return noPlaceForLog{err}
	}
	source, err := c.options.Executor.Logs(ctx, reference)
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

// workspaceParametersLeft returns the executor input with each input
// parameter whose value names the run's workspace replaced by the parameter's
// own placeholder, so that resolving against it leaves that placeholder where
// it is. It returns nil when no parameter names the workspace.
func workspaceParametersLeft(executorInput *pipelinespec.ExecutorInput) *pipelinespec.ExecutorInput {
	var left *pipelinespec.ExecutorInput
	for name, value := range executorInput.GetInputs().GetParameterValues() {
		if !mentions(value, component.WorkspaceMountPath) {
			continue
		}
		if left == nil {
			left = proto.Clone(executorInput).(*pipelinespec.ExecutorInput)
		}
		left.Inputs.ParameterValues[name] = structpb.NewStringValue(fmt.Sprintf("{{$.inputs.parameters['%s']}}", name))
	}
	return left
}

// mentions reports whether a string held by value, at any depth, contains
// text.
func mentions(value *structpb.Value, text string) bool {
	switch kind := value.GetKind().(type) {
	case *structpb.Value_StringValue:
		return strings.Contains(kind.StringValue, text)
	case *structpb.Value_ListValue:
		for _, element := range kind.ListValue.GetValues() {
			if mentions(element, text) {
				return true
			}
		}
	case *structpb.Value_StructValue:
		for _, field := range kind.StructValue.GetFields() {
			if mentions(field, text) {
				return true
			}
		}
	}
	return false
}
