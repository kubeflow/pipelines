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
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"google.golang.org/protobuf/encoding/protojson"
)

// A worker can stop mid-run, and the next one continues it by walking the
// pipeline again: finished tasks keep their outcome, started DAGs continue, and
// running containers are located through their attempts.

// taskKey identifies a task by its DAG, name and loop iteration.
type taskKey struct {
	parent    string
	name      string
	iteration int
}

// progress is what an earlier execution of a run recorded.
type progress struct {
	root  *apiv2.PipelineTask
	tasks map[taskKey]*apiv2.PipelineTask

	mutex sync.Mutex
	// attempts maps task IDs to attempts in flight. Continued ones are removed;
	// the rest are settled at the end.
	attempts map[string]Attempt
}

func iterationOf(task *apiv2.PipelineTask) int {
	if attributes := task.GetTypeAttributes(); attributes != nil && attributes.IterationIndex != nil {
		return int(*attributes.IterationIndex)
	}
	return -1
}

// loadProgress reads what an earlier execution recorded, if any.
func (r *run) loadProgress() error {
	current, err := r.freshRun()
	if err != nil {
		return err
	}
	attempts, err := r.coordinator.options.Runs.Attempts(r.id)
	if err != nil {
		return err
	}
	if len(current.GetTasks()) == 0 && len(attempts) == 0 {
		return nil
	}
	before := &progress{tasks: map[taskKey]*apiv2.PipelineTask{}, attempts: map[string]Attempt{}}
	for _, task := range current.GetTasks() {
		if task.GetType() == apiv2.PipelineTask_ROOT {
			before.root = task
			continue
		}
		before.tasks[taskKey{parent: task.GetParentTaskId(), name: task.GetName(), iteration: iterationOf(task)}] = task
	}
	for _, attempt := range attempts {
		before.attempts[attempt.TaskID] = attempt
	}
	glog.Infof("Run %s continues from %d recorded tasks and %d attempts in flight", r.id, len(current.GetTasks()), len(attempts))
	r.before = before
	return nil
}

func (p *progress) rootTask() *apiv2.PipelineTask {
	if p == nil {
		return nil
	}
	return p.root
}

// task returns the task recorded for name in the DAG execution d, or nil.
func (p *progress) task(d dag, name string) *apiv2.PipelineTask {
	if p == nil {
		return nil
	}
	return p.tasks[taskKey{parent: d.taskID, name: name, iteration: d.iteration}]
}

// failedIn reports whether any task of the DAG is recorded as failed.
func (p *progress) failedIn(d dag, tasks map[string]*pipelinespec.PipelineTaskSpec) bool {
	for name := range tasks {
		if p.task(d, name).GetState() == apiv2.PipelineTask_FAILED {
			return true
		}
	}
	return false
}

// iterations reports which iterations of the loop had started, and whether any
// had failed.
func (p *progress) iterations(d dag, count int) (started []bool, failed bool) {
	started = make([]bool, count)
	if p == nil {
		return started, false
	}
	for key, task := range p.tasks {
		if key.parent != d.taskID || key.iteration < 0 || key.iteration >= count {
			continue
		}
		started[key.iteration] = true
		failed = failed || task.GetState() == apiv2.PipelineTask_FAILED
	}
	return started, failed
}

// takeAttempt returns the task's attempt in flight and marks it as continued.
func (p *progress) takeAttempt(taskID string) (Attempt, bool) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	attempt, found := p.attempts[taskID]
	delete(p.attempts, taskID)
	return attempt, found
}

// recordedOutcome returns the outcome of a recorded task that is over.
func recordedOutcome(task *apiv2.PipelineTask) (outcome, bool) {
	switch task.GetState() {
	case apiv2.PipelineTask_SUCCEEDED, apiv2.PipelineTask_CACHED:
		return succeeded, true
	case apiv2.PipelineTask_SKIPPED:
		return skipped, true
	case apiv2.PipelineTask_FAILED:
		return failed, true
	default:
		return 0, false
	}
}

// resumeTask continues a task that an earlier execution recorded.
func (r *run) resumeTask(d dag, name string, task *pipelinespec.PipelineTaskSpec, component *pipelinespec.ComponentSpec, scope util.ScopePath, recorded *apiv2.PipelineTask) outcome {
	result, over := recordedOutcome(recorded)
	// A failed DAG may still have running or exit tasks, so walk it again.
	if over && (component.GetDag() == nil || result != failed) {
		if result == failed {
			return r.fail("task %q failed: %s", name, recorded.GetStatusMetadata().GetMessage())
		}
		return result
	}
	if component.GetDag() != nil {
		nested := dag{component: component, taskID: recorded.GetTaskId(), scope: scope.DotNotation(), iteration: d.iteration}
		var result outcome
		if task.GetParameterIterator() == nil {
			result = r.executeDAG(nested)
		} else {
			// The loop's items were resolved when its task was created.
			count := int(recorded.GetTypeAttributes().GetIterationCount())
			result = r.executeIterations(nested, count, int(task.GetIteratorPolicy().GetParallelismLimit()))
		}
		r.finishDAGTask(recorded.GetTaskId(), result)
		return result
	}
	executor := r.plan.executorOf(component)
	if executor.GetImporter() != nil {
		// Repeating an import continues the same task.
		return r.executeImporter(d, name, task, component, executor.GetImporter(), scope)
	}

	attempt, found := r.before.takeAttempt(recorded.GetTaskId())
	if !found {
		// No attempt means the task never ran, and its resolved inputs are
		// lost.
		return r.failRecorded(recorded, fmt.Sprintf("task %q had been prepared but not started when the worker stopped; it cannot be started from where it was. Create a new run", name))
	}
	stored, err := decodeAttemptRequest(attempt.Request)
	if err != nil {
		return r.fail("task %q cannot be continued: %v", name, err)
	}
	current, err := r.freshRun()
	if err != nil {
		return r.lost(err)
	}
	parent, err := r.task(d.taskID)
	if err != nil {
		return r.lost(err)
	}
	return r.runContainer(containerExecution{
		dag: d, name: name, task: task, component: component, container: executor.GetContainer(), scope: scope,
		run: current, parent: parent, recorded: recorded, executorInput: stored,
	}, attempt.Retry, &attempt)
}

// failRecorded fails the run over a task that cannot be continued, or leaves
// the run unfinished if the task cannot be stored as failed.
func (r *run) failRecorded(recorded *apiv2.PipelineTask, message string) outcome {
	if recorded.GetState() == apiv2.PipelineTask_RUNNING {
		if err := r.storeFailure(recorded, message); err != nil {
			return r.lost(err)
		}
	}
	return r.fail("%s", message)
}

// attemptRequest is stored with an attempt so that a later execution can finish
// it.
type attemptRequest struct {
	// ExecutorInput is the resolved input, before attempt-specific changes.
	ExecutorInput json.RawMessage `json:"executorInput"`
}

func encodeAttemptRequest(executorInput *pipelinespec.ExecutorInput) (string, error) {
	encoded, err := protojson.Marshal(executorInput)
	if err != nil {
		return "", err
	}
	request, err := json.Marshal(attemptRequest{ExecutorInput: encoded})
	return string(request), err
}

func decodeAttemptRequest(request string) (*pipelinespec.ExecutorInput, error) {
	var stored attemptRequest
	if err := json.Unmarshal([]byte(request), &stored); err != nil || len(stored.ExecutorInput) == 0 {
		return nil, fmt.Errorf("its attempt has no readable request, as one started by an older version of the runtime: %v", err)
	}
	executorInput := &pipelinespec.ExecutorInput{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(stored.ExecutorInput, executorInput); err != nil {
		return nil, fmt.Errorf("its attempt's request is unreadable: %w", err)
	}
	return executorInput, nil
}

// find looks for an attempt's workload. With resume it may complete an
// interrupted launch; otherwise it only looks, if the executor supports that.
func find(ctx context.Context, recoverer runtime.LostTaskRecoverer, identity runtime.TaskAttemptIdentity, reference *runtime.ExecutionReference, resume bool) (runtime.RecoveryResult, error) {
	if locator, locates := recoverer.(runtime.WorkloadLocator); locates && !resume {
		return locator.Locate(ctx, identity, reference)
	}
	return recoverer.Recover(ctx, identity, reference)
}

// adopt continues an attempt from an earlier execution, keeping its identity.
// If it was never launched, it is launched within the retry budget.
func (r *run) adopt(request runtime.TaskExecutionRequest, executorInput *pipelinespec.ExecutorInput, started Attempt, budget *retryBudget) attemptOutcome {
	c := r.coordinator
	var reference *runtime.ExecutionReference
	if started.Reference != "" {
		reference = &runtime.ExecutionReference{}
		if err := json.Unmarshal([]byte(started.Reference), reference); err != nil {
			return attemptOutcome{failure: fmt.Sprintf("the task's execution reference is unreadable, so its workload cannot be located: %v", err)}
		}
	}
	recoverer, recovers := c.options.Executor.(runtime.LostTaskRecoverer)
	if recovers {
		// Found by identity, even without a reference. When stopping, do not
		// complete a launch.
		recovered, err := find(r.ctx, recoverer, request.Identity, reference, !r.stopping())
		// Keep asking while the backend is unreachable, for example after a
		// reboot: that says nothing about the workload.
		for pause := c.options.ReconcileInterval; err != nil || recovered.State == runtime.RecoveryUnknown; {
			if r.stopping() || r.ctx.Err() != nil || !r.sleep(pause) {
				return attemptOutcome{reference: reference, failure: fmt.Sprintf("the executor cannot tell whether the task's workload still exists; it was not submitted again: %v", err)}
			}
			glog.Warningf("Run %s: the workload of attempt %s cannot be looked for and is looked for again in %s: %v", r.id, request.Identity.AttemptID, pause, err)
			pause = nextPause(pause)
			recovered, err = find(r.ctx, recoverer, request.Identity, reference, !r.stopping())
		}
		if recovered.Reference != nil {
			reference = recovered.Reference
		}
		switch recovered.State {
		case runtime.RecoveryCompleted:
			if recovered.Result != nil {
				// The workload ended unwatched, but its result was kept.
				return r.resultOf(reference, *recovered.Result, executorInput)
			}
		case runtime.RecoveryStopped:
			if started.Reference != "" {
				// The workload is gone without a result. Running it again is a
				// retry, so the policy decides.
				return attemptOutcome{
					reference: reference, resolved: true, condition: runtime.RetryableInfrastructureFailure,
					failure: "the task's workload is gone and left no result; it disappeared while the worker was not running",
				}
			}
			// Nothing was recorded or found: it was never submitted.
			reference = nil
		}
	}
	if reference == nil {
		// Wait out what is left of the retry's delay.
		if wait := time.Until(started.NotBefore); wait > 0 && !r.sleep(wait) {
			return attemptOutcome{resolved: true, failure: terminatedMessage, unlaunched: true}
		}
		// Submitting is idempotent per attempt.
		return r.attempt(request, executorInput, started.Retry, budget)
	}

	// A running workload needs a slot. When stopping, do not wait for one.
	holdsSlot := r.acquire()
	result := r.observe(request.Identity, *reference, executorInput)
	defer func() {
		if holdsSlot {
			r.releaseSlotOf(request.Identity, result)
		}
	}()
	if result.resolved || recovers || r.stopping() {
		return result
	}
	// Without recovery the workload cannot be waited for. Stop it and let the
	// retry policy decide.
	cancellation, err := c.options.Executor.Cancel(r.ctx, *reference)
	if err != nil || cancellation.State != runtime.TerminationConfirmed {
		return result
	}
	result.logUnretained = !r.retainLogs(*reference, executorInput)
	result.resolved = true
	result.condition = runtime.RetryableInfrastructureFailure
	result.failure = fmt.Sprintf("the worker stopped while the task was running, and the %s executor cannot continue a task another worker started; the task was ended", c.options.Executor.Type())
	return result
}

// settleLeftAttempts stops and releases earlier attempts that were not
// continued because their DAG was already over.
func (r *run) settleLeftAttempts() {
	if r.before == nil {
		return
	}
	r.before.mutex.Lock()
	left := r.before.attempts
	r.before.attempts = map[string]Attempt{}
	r.before.mutex.Unlock()
	for _, attempt := range left {
		if err := r.coordinator.settleAttempt(r.ctx, r.id, attempt); err != nil {
			glog.Warningf("Attempt %s of run %s is kept for a later start: %v", attempt.AttemptID, r.id, err)
		}
	}
}

// Settle releases the attempts and workspace that a finished run still holds,
// and returns how many attempts it released. Calling it again retries the rest.
//
// It must not be called while the run is executing.
func (c *Coordinator) Settle(ctx context.Context, runID string) (int, error) {
	attempts, err := c.options.Runs.Attempts(runID)
	if err != nil {
		return 0, err
	}
	released := 0
	var problems []error
	for _, attempt := range attempts {
		if err := c.settleAttempt(ctx, runID, attempt); err != nil {
			problems = append(problems, fmt.Errorf("attempt %s of task %s: %w", attempt.AttemptID, attempt.TaskID, err))
			continue
		}
		released++
	}
	if len(problems) > 0 {
		// A remaining workload may still use the workspace.
		return released, errors.Join(problems...)
	}
	if err := c.ReleaseWorkspace(ctx, runID); err != nil {
		problems = append(problems, fmt.Errorf("workspace: %w", err))
	}
	return released, errors.Join(problems...)
}

// settleAttempt stops an attempt's workload, releases its resources and removes
// its record.
func (c *Coordinator) settleAttempt(ctx context.Context, runID string, attempt Attempt) error {
	identity := runtime.TaskAttemptIdentity{RunID: runID, TaskID: attempt.TaskID, AttemptID: attempt.AttemptID}
	var reference *runtime.ExecutionReference
	if attempt.Reference != "" {
		reference = &runtime.ExecutionReference{}
		if err := json.Unmarshal([]byte(attempt.Reference), reference); err != nil {
			return fmt.Errorf("its execution reference is unreadable: %w", err)
		}
	}
	// workloadGone: none is left to stop. stopped: it was stopped here.
	workloadGone, stopped := false, false
	if recoverer, ok := c.options.Executor.(runtime.LostTaskRecoverer); ok {
		// Looked for only: what is settled is stopped, never started.
		recovered, err := find(ctx, recoverer, identity, reference, false)
		if err != nil {
			return err
		}
		switch recovered.State {
		case runtime.RecoveryStopped:
			// No workload, but its staged files may remain, so keep the
			// reference for cleanup.
			workloadGone = true
		case runtime.RecoveryUnknown:
			return errors.New("the executor cannot tell whether its workload still exists")
		default:
			if recovered.Reference != nil {
				if attempt.Reference == "" {
					// Record the reference before stopping: if this pass is
					// interrupted, it is the only way to find the staged files.
					encoded, err := json.Marshal(recovered.Reference)
					if err == nil {
						err = c.options.Runs.SetAttemptReference(attempt.TaskID, attempt.AttemptID, string(encoded))
					}
					if err != nil {
						return fmt.Errorf("the reference of its workload could not be recorded: %w", err)
					}
				}
				reference = recovered.Reference
			}
		}
	}
	if reference != nil {
		if !workloadGone {
			cancellation, err := c.options.Executor.Cancel(ctx, *reference)
			if err != nil {
				return err
			}
			if cancellation.State != runtime.TerminationConfirmed {
				return fmt.Errorf("its workload has not stopped yet (%s)", cancellation.State)
			}
			stopped = true
			// A workload that never ran has no log, and is gone.
			workloadGone = cancellation.NeverRan
		}
		if !workloadGone {
			// Copy the log before cleanup, which may delete the only copy.
			retry := attempt.Retry
			if attempt.RetryDecided {
				// The recorded count is the retry's, not this attempt's.
				retry--
			}
			if executorInput, err := decodeAttemptRequest(attempt.Request); err == nil {
				if err := c.copyLogs(ctx, *reference, forAttempt(executorInput, retry)); err != nil && !givenUp(attempt.AttemptID, err) {
					return fmt.Errorf("its log could not be retained, and is kept with its workload: %w", err)
				}
			}
		}
		if err := c.options.Executor.Cleanup(ctx, *reference); err != nil {
			return err
		}
	}
	if err := c.options.Runs.FinishAttempt(attempt.TaskID, attempt.AttemptID); err != nil {
		return err
	}
	if workloadGone || stopped {
		// Free the slot, unless the workload could not be looked for and may
		// still run.
		c.returnSlot(attempt.AttemptID)
	}
	return nil
}
