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

// referenceWrites is how often recording a workload's reference is tried.
const referenceWrites = 3

// recordTimeout bounds recording a result. The context is independent of the
// worker's stop, so that a stop does not turn a success into a failure. It
// matches a launcher's finalization after SIGTERM.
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

// launcherOptions returns the options a task's launcher would have in a pod.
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

// executeImporter records an imported artifact; there is no workload.
func (r *run) executeImporter(d dag, name string, task *pipelinespec.PipelineTaskSpec, importerComponent *pipelinespec.ComponentSpec, importer *pipelinespec.PipelineDeploymentConfig_ImporterSpec, scope util.ScopePath) outcome {
	options, err := r.driverOptions(d, name, task, importerComponent, scope)
	if err != nil {
		return r.lost(err)
	}
	launcherOptions := r.launcherOptions(d, driverOptionsView{
		component: importerComponent, task: task, scope: scope, run: options.Run, parent: options.ParentTask,
	}, uuid.NewString())
	launcherOptions.ImporterSpec = importer
	// An interrupted import is repeated, and reuses the artifact.
	launcherOptions.ArtifactOperationIDPrefix = "importer"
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
// error. They normally store the task's failure themselves; if not, it is
// stored here. If that fails too, or no task exists, the run is left
// unfinished.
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

// executeContainer resolves a container task, runs it with retries, and records
// the result.
func (r *run) executeContainer(d dag, name string, task *pipelinespec.PipelineTaskSpec, containerComponent *pipelinespec.ComponentSpec, container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec, scope util.ScopePath) outcome {
	c := r.coordinator
	options, err := r.driverOptions(d, name, task, containerComponent, scope)
	if err != nil {
		return r.lost(err)
	}
	options.Container = container
	// Separates outputs of different executions, such as loop iterations.
	options.OutputPathPrefix = uuid.NewString()

	// The driver resolves inputs, checks the condition and cache, and creates
	// the task. For errors, see failTask.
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

// containerExecution is a resolved and recorded container task.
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

// runContainer runs the task's attempts and records the result. retry is the
// number of retries used. started, if set, is an attempt to continue instead of
// launching a new one.
func (r *run) runContainer(e containerExecution, retry int, started *Attempt) outcome {
	c := r.coordinator
	taskID := e.recorded.GetTaskId()
	// As when the driver builds a pod. Output placeholders are left for the
	// executor.
	container, err := driver.ResolveContainer(e.container, e.component, e.executorInput)
	if deferred := workspaceParametersLeft(e.executorInput); err == nil && deferred != nil {
		// The executor decides where the workspace is, so parameters naming it
		// are left as placeholders, like outputs.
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

	// Counted from the recorded first submission, also after a restart.
	budget := &retryBudget{limit: retryTimeLimit(e.task.GetRetryPolicy()), allowsRetries: e.task.GetRetryPolicy().GetMaxRetryCount() > 0, created: time.Now()}
	if created := e.recorded.GetCreateTime(); created.GetSeconds() > 0 {
		budget.created = created.AsTime()
	}
	if started != nil {
		budget.start = started.FirstSubmitted
	}
	// The log is the last launched attempt's. A retry given up before launch
	// has none.
	logged := forAttempt(e.executorInput, max(retry-1, 0))

	attemptID := uuid.NewString()
	switch {
	case started != nil && started.RetryDecided:
		// The earlier worker decided the retry but did not record its attempt.
		// Release the previous attempt, then retry.
		identity := runtime.TaskAttemptIdentity{RunID: r.id, TaskID: taskID, AttemptID: started.AttemptID}
		over := attemptOutcome{resolved: true, failure: terminatedMessage}
		if started.Reference != "" {
			over.reference = &runtime.ExecutionReference{}
			if err := json.Unmarshal([]byte(started.Reference), over.reference); err != nil {
				return r.fail("task %q cannot be continued: the execution reference of its attempt is unreadable: %v", e.name, err)
			}
		} else if recoverer, recovers := c.options.Executor.(runtime.LostTaskRecoverer); recovers {
			// Look for the workload by identity, to release it before the
			// record is replaced.
			recovered, err := find(r.ctx, recoverer, identity, nil, false)
			if err != nil || recovered.State == runtime.RecoveryUnknown {
				return r.lost(fmt.Errorf("the workload of the failed attempt of task %q cannot be looked for, and its retry waits until it can: %v", e.name, err))
			}
			if recovered.Reference != nil {
				// Record it before cleanup, which may remove the workload but
				// fail on the staged files.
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
			// Must be durable before submission, so that a crash leaves a
			// trace.
			return r.lost(err)
		}
	}

	var result attemptOutcome
	for ; ; retry++ {
		executorInput := forAttempt(e.executorInput, retry)
		request.Identity = runtime.TaskAttemptIdentity{RunID: r.id, TaskID: taskID, AttemptID: attemptID}
		request.Container = withAttemptEnvironment(container, retry)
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
		judged := withMetricsChecked(result, executorInput)
		wait, again := retryAfter(e.task.GetRetryPolicy(), retry, judged, budget.elapsed(), rand.Float64())
		if !again || r.stopping() {
			break
		}
		if scale := c.options.RetryBackoffScale; scale > 0 {
			wait = time.Duration(float64(wait) * scale)
		}
		// Release the attempt before replacing it. If its log was not copied,
		// wait: the record is the only way back to it.
		if result.logUnretained {
			if !r.retainLogsEventually(*result.reference, executorInput) {
				break
			}
			result.logUnretained = false
		}
		// Record the decision before cleanup: a later worker would otherwise
		// mistake the removed workload for a lost one.
		notBefore := time.Now().Add(wait)
		if err := c.options.Runs.DecideRetry(taskID, attemptID, retry+1, notBefore); err != nil {
			return r.lost(err)
		}
		if !r.cleanUpEventually(request.Identity, result) {
			break
		}
		// Record the retry before waiting, for a worker that takes over.
		attemptID = uuid.NewString()
		if err := c.options.Runs.StartAttempt(r.id, taskID, attemptID, retry+1, stored, notBefore); err != nil {
			return r.lost(err)
		}
		request.Identity.AttemptID = attemptID
		glog.Infof("Run %s: task %q failed (%s); retry %d of %d in %s", r.id, e.name, judged.failure, retry+1, e.task.GetRetryPolicy().GetMaxRetryCount(), wait)
		if !r.sleep(time.Until(notBefore)) {
			// Stopped during the wait: the new attempt launched nothing.
			result = attemptOutcome{resolved: true, failure: terminatedMessage, unlaunched: true}
			break
		}
	}
	return r.record(e, request.Identity.AttemptID, logged, result)
}

// record writes the task's result to the API and releases its last attempt.
func (r *run) record(e containerExecution, attemptID string, executorInput *pipelinespec.ExecutorInput, result attemptOutcome) outcome {
	c := r.coordinator
	if r.ctx.Err() != nil {
		// The worker is stopping. The next one continues from the attempt.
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
	// If cut short, the record is made again and reuses the artifacts.
	launcherOptions.LeaveTaskWhenContextEnds = true
	launcherOptions.ArtifactOperationIDPrefix = attemptID
	launcherOptions.ArtifactsPublished = true
	launcher, err := component.NewLauncherV2(string(encoded), append(append([]string{}, e.container.GetCommand()...), e.container.GetArgs()...), launcherOptions, c.clients)
	if err != nil {
		return r.lost(err)
	}
	launcher.WithObjectStore(publishedElsewhere{})

	var failure error
	if result.failure != "" {
		failure = errors.New(result.failure)
	}
	// See recordTimeout.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), recordTimeout)
	defer cancel()
	recordErr := launcher.RecordExecution(recordCtx, result.output, failure)
	identity := runtime.TaskAttemptIdentity{RunID: r.id, TaskID: e.recorded.GetTaskId(), AttemptID: attemptID}
	// The launcher also returns failures that it did store.
	if errors.Is(recordErr, component.ErrTaskNotRecorded) {
		// The task still reads as running, so keep the attempt and leave the
		// run unfinished. Whoever continues it finds the workload and records
		// the outcome. A run recorded as over would not be continued.
		glog.Warningf("Run %s: the outcome of task %q could not be recorded; its attempt is kept for the run to be continued from: %v", r.id, e.name, recordErr)
		return r.lost(fmt.Errorf("record the outcome of task %q: %w", e.name, recordErr))
	}
	switch {
	case !result.resolved:
		// The workload may still exist, so keep the attempt to find and stop
		// it.
	case result.logUnretained:
		// The workload holds the only copy of the log, so keep the attempt
		// until a later pass copies it.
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

// cleanUp releases an attempt's backend resources, or reports false and keeps
// its row.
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

// attachWorkspace returns what a workload needs to reach the workspace.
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

// release cleans up an attempt and removes its row. It reports false, keeping
// the row, if either fails.
func (r *run) release(identity runtime.TaskAttemptIdentity, result attemptOutcome) bool {
	c := r.coordinator
	if !r.cleanUp(identity, result) {
		return false
	}
	if err := c.options.Runs.FinishAttempt(identity.TaskID, identity.AttemptID); err != nil {
		glog.Warningf("The record of attempt %s could not be removed: %v", identity.AttemptID, err)
		return false
	}
	// The attempt may have kept a slot from an earlier execution.
	c.returnSlot(identity.AttemptID)
	return true
}

// sleep waits out a backoff without holding capacity. It reports false if the
// run was stopped.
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

// retryAfter decides whether a failed attempt is retried, and after how long.
//
// Fatal failures and unknown outcomes are never retried: work could be
// repeated. After an infrastructure failure the wait is at least
// infrastructureBackoff. A retry whose wait would exceed the policy's maximum
// duration, of which elapsed has passed, is not made. Argo Workflows does the
// same.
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
		// Includes policies that name no kind, such as a plain set_retry():
		// KFP's Argo Workflows configuration uses OnError. Also includes
		// OnTransientError: errors a retry cannot fix are already fatal.
		if !infrastructureFailure {
			return 0, false
		}
	}
	factor := policy.GetBackoffFactor()
	if factor <= 0 {
		factor = defaultBackoffFactor
	}
	// Floating point avoids overflow.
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

// retryTimeLimit returns a policy's time limit for retries, counted from the
// first attempt.
func retryTimeLimit(policy *pipelinespec.PipelineTaskSpec_RetryPolicy) time.Duration {
	if policy.GetBackoffMaxDuration() != nil {
		return policy.GetBackoffMaxDuration().AsDuration()
	}
	return defaultBackoffMaxDuration
}

// retryBudget is the time a task's retry policy allows for retries.
type retryBudget struct {
	limit time.Duration
	// allowsRetries is false if the policy allows none; start is then not
	// recorded.
	allowsRetries bool
	// start is when the first attempt was submitted, or zero.
	start time.Time
	// created stands in for start if no submission is recorded.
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

// The minimum wait after an infrastructure failure. It doubles with each retry.
const (
	infrastructureBackoffBase = time.Second
	infrastructureBackoffMax  = time.Minute
)

// infrastructureBackoff returns the minimum wait after an infrastructure
// failure. jitter, in [0, 1), spreads out tasks that failed together.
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
	// logUnretained is set if the log could not be copied. The attempt keeps
	// the workload until it is.
	logUnretained bool
	// unlaunched is set if the attempt was given up before submission.
	unlaunched bool
}

// acquire takes a slot, or reports false if the run was stopped.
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

// attempt submits the task, waits for its result and retains its log. It holds
// capacity until the workload has stopped. retry is 0 for the first attempt.
//
// This is the only place that decides whether to launch, for new and continued
// attempts alike. It decides after acquiring capacity, right before submission:
// nothing is launched for a stopped run, and no retry after the budget's
// deadline.
func (r *run) attempt(request runtime.TaskExecutionRequest, executorInput *pipelinespec.ExecutorInput, retry int, budget *retryBudget) attemptOutcome {
	identity := request.Identity
	if !r.acquire() {
		return attemptOutcome{failure: terminatedMessage, resolved: true, unlaunched: true}
	}
	if r.stopRequested() {
		// The run was stopped, but the wait ended with a free slot.
		r.releaseSlot()
		return attemptOutcome{failure: terminatedMessage, resolved: true, unlaunched: true}
	}
	if retry > 0 && time.Now().After(budget.deadline()) {
		r.releaseSlot()
		return attemptOutcome{resolved: true, unlaunched: true, failure: fmt.Sprintf("the task failed and its retry was not started: the time its retry policy allows for retries, %s from the task's first attempt, was over before the retry could be launched", budget.limit)}
	}
	if retry == 0 && budget.start.IsZero() && budget.allowsRetries {
		// The budget starts now, excluding the wait for capacity. Truncated as
		// it is stored.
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
	// Uses the run's context, so that a stop interrupts a slow submission such
	// as an image pull. Anything left behind is looked for below.
	reference, err := c.options.Executor.Submit(r.active, request)
	if err == nil {
		return r.observe(request.Identity, reference, executorInput)
	}
	condition := runtime.ConditionOf(err)
	// A terminal condition means nothing was launched.
	unstarted := attemptOutcome{failure: fmt.Sprintf("the task could not be started: %v", err), condition: condition, resolved: condition.Terminal()}
	// Report the stop, not a failed start that might be retried.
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
	// The workload may have been launched. Look for it by identity instead of
	// failing or resubmitting. If the run is being stopped, do not complete the
	// launch.
	recovered, recoverErr := find(r.ctx, recoverer, request.Identity, nil, !r.stopping())
	// Keep asking until the backend answers, since the workload may be running.
	// A stopping worker leaves this to the next one; a stopped run asks once
	// more.
	for pause, asked := c.options.ReconcileInterval, r.stopping(); recoverErr != nil || recovered.State == runtime.RecoveryUnknown; {
		if r.ctx.Err() != nil || asked {
			return unstarted
		}
		glog.Warningf("Run %s: the workload of attempt %s, whose submission was uncertain, cannot be looked for and is looked for again in %s: %v", r.id, request.Identity.AttemptID, pause, recoverErr)
		asked = !r.sleep(pause)
		if r.ctx.Err() != nil {
			return unstarted
		}
		pause = nextPause(pause)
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

// releaseSlotOf frees an attempt's slot unless its workload may still exist.
// The slot is then held until the attempt is settled (see returnSlot) or the
// worker restarts.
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
		// The workload runs, so wait for it anyway. The reference only matters
		// to another worker, and not if the executor finds workloads by
		// identity.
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
			// The worker is stopping. The next one finds the workload.
			result.failure = fmt.Sprintf("the worker stopped while the task was running: %v", err)
			return result
		}
		if r.stopping() {
			// The run was stopped. Stop the workload and keep its log.
			cancellation, cancelErr := c.options.Executor.Cancel(r.ctx, reference)
			if cancelErr != nil || cancellation.State != runtime.TerminationConfirmed {
				result.failure = fmt.Sprintf("the run was stopped but the task's workload could not be confirmed stopped (%s): %v", cancellation.State, cancelErr)
				return result
			}
			result.resolved = true
			result.failure = terminatedMessage
			// A workload that never started has no log.
			result.logUnretained = !cancellation.NeverRan && !r.retainLogs(reference, executorInput)
			return result
		}
		recoverer, recovers := c.options.Executor.(runtime.LostTaskRecoverer)
		if runtime.ConditionOf(err) != runtime.ObservationError || !recovers {
			result.failure = fmt.Sprintf("the task's outcome is unknown; its workload was not resubmitted: %v", err)
			result.condition = runtime.ConditionOf(err)
			return result
		}
		// Unknown outcome: ask again; neither fail nor resubmit.
		glog.Warningf("Run %s: the outcome of attempt %s is unknown and is checked again in %s: %v", r.id, identity.AttemptID, pause, err)
		if !r.sleep(pause) {
			continue
		}
		pause = nextPause(pause)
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

// resultOf converts a workload's result into the attempt's outcome and retains
// its log.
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

// withMetricsChecked returns the outcome that the retry policy judges: an
// attempt that reported a metric that is not a number failed. The original is
// what gets recorded, so that the last attempt's valid outputs are kept.
func withMetricsChecked(result attemptOutcome, executorInput *pipelinespec.ExecutorInput) attemptOutcome {
	if result.failure != "" {
		return result
	}
	if err := component.CheckMetrics(executorInput.GetOutputs(), result.output); err != nil {
		result.failure, result.condition = err.Error(), runtime.InvalidDeclaredOutput
	}
	return result
}

// retryIndexEnv is the attempt's retry number, as on Argo Workflows.
const retryIndexEnv = "KFP_RETRY_INDEX"

// withAttemptEnvironment returns the container with the variables that the
// runtime adds. Python then writes output at once, so that it shows in the live
// log; the component's own setting comes later and wins.
func withAttemptEnvironment(container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec, retry int) *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec {
	type variable = pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar
	result := proto.Clone(container).(*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec)
	result.Env = append([]*variable{{Name: "PYTHONUNBUFFERED", Value: "1"}}, result.Env...)
	result.Env = append(result.Env, &variable{Name: retryIndexEnv, Value: fmt.Sprint(retry)})
	return result
}

// forAttempt returns the executor input for a retry, with a log of its own so
// that earlier logs are kept.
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

// withoutLogs removes the log artifact, which the component does not produce.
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

// logCopyAttempts is how often a log copy is tried before a later pass takes
// over.
const logCopyAttempts = 3

// retainLogs copies the attempt's log to its declared artifact and reports
// whether it is retained. If not, the caller must keep the workload, which
// holds the only copy.
func (r *run) retainLogs(reference runtime.ExecutionReference, executorInput *pipelinespec.ExecutorInput) bool {
	c := r.coordinator
	var err error
	for attempt := 1; ; attempt++ {
		// Logs of stopped runs are wanted too, but a hanging copy must not
		// block shutdown.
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

// noPlaceForLog means the log's location can never be written to.
type noPlaceForLog struct{ error }

func (e noPlaceForLog) Unwrap() error { return e.error }

// givenUp reports whether copying a log failed permanently, so that nothing
// waits for it.
func givenUp(attemptID string, err error) bool {
	var nowhere noPlaceForLog
	if !errors.As(err, &nowhere) {
		return false
	}
	glog.Errorf("The log of attempt %s is not retained, because the place declared for it cannot be written to; it is not waited for: %v", attemptID, err)
	return true
}

// cleanUpEventually releases an attempt's resources before its retry, repeating
// with growing pauses. It reports false if the run or worker stops first.
func (r *run) cleanUpEventually(identity runtime.TaskAttemptIdentity, result attemptOutcome) bool {
	pause := r.coordinator.options.ReconcileInterval
	for !r.cleanUp(identity, result) {
		if !r.sleep(pause) || r.ctx.Err() != nil {
			return false
		}
		pause = nextPause(pause)
	}
	return true
}

// retainLogsEventually copies an attempt's log, repeating with growing pauses.
// It reports false if the run or worker stops first.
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
		pause = nextPause(pause)
	}
}

// copyLogs writes the workload's log to its declared artifact, if any.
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

// workspaceParametersLeft replaces the value of parameters that name the
// workspace with their own placeholder, so that resolving leaves them in place.
// It returns nil if there are none.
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

// mentions reports whether any string in value contains text.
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
