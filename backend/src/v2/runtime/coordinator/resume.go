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

// A run can be executed more than once: the worker that was executing it may
// stop, and the next one continues it. What the earlier execution recorded is
// the tasks it created and the attempts it had in flight. The later one walks
// the pipeline again and, wherever a task is already recorded, takes it from
// there instead of creating it:
//
//   - a finished task keeps its outcome and is not run again;
//   - a DAG that had started continues with the tasks inside it;
//   - a container task that was running is found through its attempt, whose
//     workload the executor locates, and waited for.

// taskKey is where a task is in a run: the DAG it belongs to, its name there
// and the loop iteration it is part of.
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
	// attempts holds the attempts in flight by task ID. One is removed when
	// its task is continued; what is left at the end belongs to no task this
	// execution reached.
	attempts map[string]Attempt
}

func iterationOf(task *apiv2.PipelineTask) int {
	if attributes := task.GetTypeAttributes(); attributes != nil && attributes.IterationIndex != nil {
		return int(*attributes.IterationIndex)
	}
	return -1
}

// loadProgress reads what an earlier execution of the run recorded. A run
// that was never executed has nothing.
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

// failedIn reports whether a task of the DAG execution d is recorded as
// failed.
func (p *progress) failedIn(d dag, tasks map[string]*pipelinespec.PipelineTaskSpec) bool {
	for name := range tasks {
		if p.task(d, name).GetState() == apiv2.PipelineTask_FAILED {
			return true
		}
	}
	return false
}

// iterations reports what an earlier execution recorded for the count
// iterations of the loop d: which of them had a task that started, and
// whether a task of any of them failed. The recorded tasks are read once,
// however many iterations there are.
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

// takeAttempt returns the attempt that was in flight for the task and marks
// it as continued.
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
	// A DAG is recorded as failed as soon as one of its tasks fails, while
	// others in it may still be running and its exit tasks still be due. So
	// a failed DAG is walked again: what finished keeps its outcome, and the
	// rest is continued as it would have been.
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
		// An importer has no workload to find: its work is done by the
		// worker that stopped, and how far it got is not recorded.
		return r.failRecorded(recorded, fmt.Sprintf("task %q was importing an artifact when the worker stopped; the import was not repeated. Create a new run", name))
	}

	attempt, found := r.before.takeAttempt(recorded.GetTaskId())
	if !found {
		// An attempt is recorded before anything is launched, so none means
		// the task did not run. Its resolved inputs were not kept either.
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

// failRecorded fails the run over a recorded task that cannot be continued,
// once that task is stored as failed: the run must not be over while one of
// its tasks is stored as running. If the task's failure cannot be stored, the
// run is left unfinished.
func (r *run) failRecorded(recorded *apiv2.PipelineTask, message string) outcome {
	if recorded.GetState() == apiv2.PipelineTask_RUNNING {
		if err := r.storeFailure(recorded, message); err != nil {
			return r.lost(err)
		}
	}
	return r.fail("%s", message)
}

// attemptRequest is what is stored with an attempt for a later execution of
// the run to finish it. Everything else that recording a result needs comes
// from the pipeline and the recorded tasks.
type attemptRequest struct {
	// ExecutorInput is the task's executor input as its driver resolved it,
	// before anything specific to one attempt.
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

// find looks for an attempt's workload. With resume it may complete a launch
// that was interrupted, as Recover does. Without, an executor that can look
// without acting is only asked to look.
func find(ctx context.Context, recoverer runtime.LostTaskRecoverer, identity runtime.TaskAttemptIdentity, reference *runtime.ExecutionReference, resume bool) (runtime.RecoveryResult, error) {
	if locator, locates := recoverer.(runtime.WorkloadLocator); locates && !resume {
		return locator.Locate(ctx, identity, reference)
	}
	return recoverer.Recover(ctx, identity, reference)
}

// adopt continues an attempt that an earlier execution of the run started.
// The attempt keeps its identity: its workload is located, not replaced.
// retryDeadline is the end of the time the task's policy allows for retries.
func (r *run) adopt(request runtime.TaskExecutionRequest, executorInput *pipelinespec.ExecutorInput, started Attempt, retryDeadline time.Time) attemptOutcome {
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
		// The executor finds the workload by the attempt's identity, also
		// when the worker stopped before recording a reference.
		// A run that is being stopped must not have a launch completed for
		// it first: its workload is only looked for, to be stopped.
		recovered, err := find(r.ctx, recoverer, request.Identity, reference, !r.stopping())
		// A backend that cannot be asked for a moment, as right after the
		// machine started, says nothing about the workload. It is asked
		// again, as it is when it stops answering later on: the task is not
		// failed for it, and nothing is submitted meanwhile.
		for pause := c.options.ReconcileInterval; err != nil || recovered.State == runtime.RecoveryUnknown; {
			if r.stopping() || r.ctx.Err() != nil || !r.sleep(pause) {
				return attemptOutcome{reference: reference, failure: fmt.Sprintf("the executor cannot tell whether the task's workload still exists; it was not submitted again: %v", err)}
			}
			glog.Warningf("Run %s: the workload of attempt %s cannot be looked for and is looked for again in %s: %v", r.id, request.Identity.AttemptID, pause, err)
			if pause *= 2; pause > maxReconcileInterval {
				pause = maxReconcileInterval
			}
			recovered, err = find(r.ctx, recoverer, request.Identity, reference, !r.stopping())
		}
		if recovered.Reference != nil {
			reference = recovered.Reference
		}
		switch recovered.State {
		case runtime.RecoveryCompleted:
			if recovered.Result != nil {
				// The workload ended while no worker was watching, and its
				// result was kept. It is recorded as it is: nothing is
				// submitted or waited for.
				return r.resultOf(reference, *recovered.Result, executorInput)
			}
		case runtime.RecoveryStopped:
			if started.Reference != "" {
				// The workload was launched, and is gone without a result:
				// removed behind the runtime's back, or lost with its host.
				// Whatever it did, it did. Running the component again is a
				// retry, which only the task's retry policy can allow.
				return attemptOutcome{
					reference: reference, resolved: true, condition: runtime.RetryableInfrastructureFailure,
					failure: "the task's workload is gone and left no result; it disappeared while the worker was not running",
				}
			}
			// No launch was recorded, and the executor confirms that nothing
			// of the attempt exists: it was never submitted.
			reference = nil
		}
	}
	if reference == nil {
		// Nothing was launched. A retry that was waiting waits out what is
		// left.
		if wait := time.Until(started.NotBefore); wait > 0 && !r.sleep(wait) {
			return attemptOutcome{resolved: true, failure: terminatedMessage}
		}
		if started.Retry > 0 && time.Now().After(retryDeadline) {
			// The worker was away for longer than the retry was to wait.
			return attemptOutcome{resolved: true, failure: "the task failed and its retry was not started: the time its retry policy allows for retries, counted from the task's first attempt, passed while the worker was not running"}
		}
		// Submitting is idempotent per attempt, and an executor that cannot
		// tell whether it ran refuses.
		return r.attempt(request, executorInput)
	}

	// A workload that already runs occupies capacity like any other. When
	// the run is being stopped there is none to wait for: observing then
	// ends at once and the workload is stopped.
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
	// An executor without recovery cannot wait for what another worker
	// started. What is left of the workload is ended, which the executor
	// only confirms for a workload it can identify, and the task's retry
	// policy decides whether it runs again.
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

// settleLeftAttempts stops and releases the attempts of an earlier execution
// that this one did not continue, because the DAG they belong to was already
// over. Without this their workloads would keep running for a finished run.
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

// Settle releases what a run that is over still holds: attempts whose
// workload could not be stopped or cleaned up when the run ended, and its
// workspace. It returns how many attempts it released. Whatever it cannot
// release is kept as it is and reported, so that calling it again retries.
//
// It must not be called for a run that is being executed.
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
		// A workload that could not be stopped or cleaned up may still use
		// the workspace.
		return released, errors.Join(problems...)
	}
	if err := c.ReleaseWorkspace(ctx, runID); err != nil {
		problems = append(problems, fmt.Errorf("workspace: %w", err))
	}
	return released, errors.Join(problems...)
}

// settleAttempt stops whatever workload an attempt has, releases its
// resources and removes its record.
func (c *Coordinator) settleAttempt(ctx context.Context, runID string, attempt Attempt) error {
	identity := runtime.TaskAttemptIdentity{RunID: runID, TaskID: attempt.TaskID, AttemptID: attempt.AttemptID}
	var reference *runtime.ExecutionReference
	if attempt.Reference != "" {
		reference = &runtime.ExecutionReference{}
		if err := json.Unmarshal([]byte(attempt.Reference), reference); err != nil {
			return fmt.Errorf("its execution reference is unreadable: %w", err)
		}
	}
	// workloadGone means no workload is left to stop; stopped, that one was
	// found and its termination confirmed here.
	workloadGone, stopped := false, false
	if recoverer, ok := c.options.Executor.(runtime.LostTaskRecoverer); ok {
		// Looked for only: what is settled is stopped, never started.
		recovered, err := find(ctx, recoverer, identity, reference, false)
		if err != nil {
			return err
		}
		switch recovered.State {
		case runtime.RecoveryStopped:
			// No workload is left to stop or to take a log from. What it
			// staged may still be there, and is the executor's to remove:
			// the reference of a launch that was recorded is kept for that.
			workloadGone = true
		case runtime.RecoveryUnknown:
			return errors.New("the executor cannot tell whether its workload still exists")
		default:
			if recovered.Reference != nil {
				if attempt.Reference == "" {
					// A launch that was not recorded, found only now. Its
					// reference is recorded before anything is stopped:
					// stopping can remove the workload, and if this pass
					// ends before the cleanup, the reference is all that
					// leads the next one to what was staged for it.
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
			// The workload's resources may be the only place its log is:
			// because the copy failed when the task ended, or because the
			// workload is only stopped now. The log is copied before they
			// go, and they stay if it cannot be.
			if executorInput, err := decodeAttemptRequest(attempt.Request); err == nil {
				if err := c.copyLogs(ctx, *reference, forAttempt(executorInput, attempt.Retry)); err != nil && !givenUp(attempt.AttemptID, err) {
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
		// Its workload is stopped or gone: the capacity it kept is free
		// again. An attempt without a reference, on an executor that cannot
		// look for a workload by the attempt, says nothing about a
		// workload: one may have been launched and never written down. Its
		// record goes, as there is nothing to settle it with, and the
		// capacity stays taken until the worker restarts.
		c.returnSlot(attempt.AttemptID)
	}
	return nil
}
