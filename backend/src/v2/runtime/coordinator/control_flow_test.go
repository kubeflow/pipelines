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
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// These tests run pipelines the SDK compiled, from the repository's test
// data, so that the coordinator is exercised on the shapes the compiler
// really emits for conditions, loops and exit handlers.

// compiledJob reads a compiled pipeline from the repository's test data.
func compiledJob(t *testing.T, name string) *pipelinespec.PipelineJob {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(compiledPipelines, name))
	require.NoError(t, err)
	return jobFromYAML(t, strings.Split(string(content), "\n---\n")[0])
}

func returns(value *structpb.Value) behavior {
	return func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		result := defaultOutputs(request)
		result.OutputParameters["Output"] = value
		return result, nil
	}
}

func fails(message string) behavior {
	return func(runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		return runtime.TaskExecutionResult{Failure: &runtime.TaskFailure{Condition: runtime.UserWorkloadFailure, Message: message}}, nil
	}
}

// taskStates returns the state of each task by name. Tasks that share a name,
// as loop iterations do, are joined in sorted order.
func (f *fixture) taskStates(t *testing.T) map[string]string {
	t.Helper()
	response, err := f.api.ListTasks(context.Background(), &apiv2.ListTasksRequest{RunId: "run-1"})
	require.NoError(t, err)
	byName := map[string][]string{}
	for _, task := range response.GetTasks() {
		byName[task.GetName()] = append(byName[task.GetName()], task.GetState().String())
	}
	joined := map[string]string{}
	for name, taskStates := range byName {
		sort.Strings(taskStates)
		joined[name] = strings.Join(taskStates, ",")
	}
	return joined
}

func (f *fixture) transitions() []string {
	f.runs.mutex.Lock()
	defer f.runs.mutex.Unlock()
	return append([]string{}, f.runs.transitions...)
}

func TestExecute_ConditionsRunOnlyTheBranchThatHolds(t *testing.T) {
	const pipeline = "essential/pipeline_with_condition.yaml"
	// The pipeline runs "condition-1" only if a coin flip gives heads.
	f := newFixtureForJob(t, compiledJob(t, pipeline), nil)
	f.executor.behaviors["flip_coin_op"] = returns(structpb.NewStringValue("heads"))
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions())
	withHeads := f.taskStates(t)
	assert.Equal(t, "SUCCEEDED", withHeads["ROOT"])
	assert.Equal(t, "SUCCEEDED", withHeads["condition-1"])
	assert.Equal(t, "SUCCEEDED", withHeads["flip-coin-op-2"], "a task inside the branch")

	// With tails the condition is false: the branch is recorded as skipped
	// and nothing inside it runs, yet the run still succeeds.
	g := newFixtureForJob(t, compiledJob(t, pipeline), nil)
	g.executor.behaviors["flip_coin_op"] = returns(structpb.NewStringValue("tails"))
	require.NoError(t, g.coordinator.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, g.transitions())
	withTails := g.taskStates(t)
	assert.Equal(t, "SKIPPED", withTails["condition-1"])
	assert.Equal(t, "SUCCEEDED", withTails["ROOT"], "a skipped branch does not fail the pipeline")
	assert.NotContains(t, withTails, "flip-coin-op-2", "a task inside a skipped branch is never created")
	assert.Less(t, len(g.executor.ran()), len(f.executor.ran()), "the skipped branch's tasks must not run")
}

func TestExecute_LoopsRunEveryIterationAndFanIn(t *testing.T) {
	f := newFixtureForJob(t, compiledJob(t, "parallel_and_nested/pipeline_with_loops.yaml"), nil)
	items, err := structpb.NewList([]any{
		map[string]any{"A_a": "1", "B_b": "2"},
		map[string]any{"A_a": "10", "B_b": "20"},
		map[string]any{"A_a": "100", "B_b": "200"},
	})
	require.NoError(t, err)
	// for-loop-2 iterates over this task's output.
	f.executor.behaviors["args_generator_op"] = returns(structpb.NewListValue(items))

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions())

	taskStates := f.taskStates(t)
	for _, loop := range []string{"for-loop-1", "for-loop-2", "for-loop-4"} {
		assert.Equal(t, "SUCCEEDED", taskStates[loop], loop)
	}
	// One body task per item of the list the upstream task produced.
	assert.Equal(t, "SUCCEEDED,SUCCEEDED,SUCCEEDED", taskStates["print-struct"])
	// Each iteration received its own item.
	received := map[string]bool{}
	for _, request := range f.executor.submitted {
		if componentOf(request) == "print_struct" {
			for _, value := range request.ExecutorInput.GetInputs().GetParameterValues() {
				received[value.GetStructValue().GetFields()["A_a"].GetStringValue()] = true
			}
		}
	}
	for _, item := range []string{"1", "10", "100"} {
		assert.True(t, received[item], "no iteration received item %s", item)
	}
	assert.Empty(t, f.runs.attempts)
}

// limitedLoop runs one task per item of a six-item list, at most two at a
// time.
const limitedLoop = `
components:
  comp-for-loop-1:
    dag:
      tasks:
        work:
          componentRef: {name: comp-work}
          inputs:
            parameters:
              item: {componentInputParameter: pipelinechannel--loop-item-param-1}
          taskInfo: {name: work}
    inputDefinitions:
      parameters:
        pipelinechannel--loop-item-param-1: {parameterType: NUMBER_INTEGER}
  comp-work:
    executorLabel: exec-work
    inputDefinitions:
      parameters:
        item: {parameterType: NUMBER_INTEGER}
deploymentSpec:
  executors:
    exec-work:
      container: {image: work, command: [work]}
pipelineInfo: {name: limited-loop}
root:
  dag:
    tasks:
      for-loop-1:
        componentRef: {name: comp-for-loop-1}
        iteratorPolicy: {parallelismLimit: 2}
        parameterIterator:
          itemInput: pipelinechannel--loop-item-param-1
          items: {raw: '[1, 2, 3, 4, 5, 6]'}
        taskInfo: {name: for-loop-1}
schemaVersion: 2.1.0
sdkVersion: kfp-2.14.6
`

func TestExecute_LoopParallelismLimitBoundsConcurrentIterations(t *testing.T) {
	f := newFixtureForJob(t, jobFromYAML(t, limitedLoop), nil)
	// Long enough for iterations to overlap if nothing held them back.
	f.executor.behaviors["work"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		time.Sleep(20 * time.Millisecond)
		return defaultOutputs(request), nil
	}

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions())
	assert.Len(t, f.executor.ran(), 6)
	assert.Equal(t, 2, f.executor.maxActive, "the loop allows two iterations at a time")
	items := map[float64]bool{}
	for _, request := range f.executor.submitted {
		items[request.ExecutorInput.GetInputs().GetParameterValues()["item"].GetNumberValue()] = true
	}
	assert.Len(t, items, 6, "each iteration received its own item")
	assert.Equal(t, "SUCCEEDED", f.taskStates(t)["for-loop-1"])
}

func TestExecute_FailedIterationFailsTheLoopAndStopsStartingOthers(t *testing.T) {
	sequentialLoop := strings.Replace(limitedLoop, "parallelismLimit: 2", "parallelismLimit: 1", 1)
	f := newFixtureForJob(t, jobFromYAML(t, sequentialLoop), nil)
	f.executor.behaviors["work"] = fails("the component exited with code 1")

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Contains(t, f.transitions()[1], "FAILED")
	assert.Len(t, f.executor.ran(), 1, "no iteration starts after one failed")
	assert.Equal(t, "FAILED", f.taskStates(t)["for-loop-1"])
	assert.Equal(t, "FAILED", f.taskStates(t)["ROOT"])
}

func TestExecute_ExecutorCapacityBoundsConcurrentWorkloads(t *testing.T) {
	one := 1
	sequential := newFixtureForJob(t, compiledJob(t, "parallel_and_nested/pipeline_with_loops.yaml"), func(executor *fakeExecutor, _ *Options) {
		executor.capacity = &one
	})
	require.NoError(t, sequential.coordinator.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, sequential.transitions())
	assert.Equal(t, 1, sequential.executor.maxActive, "no more workloads may run than the executor has capacity for")

	// Without a limit, independent tasks and iterations overlap.
	concurrent := newFixtureForJob(t, compiledJob(t, "parallel_and_nested/pipeline_with_loops.yaml"), func(executor *fakeExecutor, _ *Options) {
		executor.hold = make(chan struct{})
	})
	done := make(chan error, 1)
	go func() { done <- concurrent.coordinator.Execute(context.Background(), "run-1") }()
	require.Eventually(t, func() bool {
		concurrent.executor.mutex.Lock()
		defer concurrent.executor.mutex.Unlock()
		return concurrent.executor.active > 1
	}, 5*time.Second, time.Millisecond, "independent tasks must run at the same time")
	close(concurrent.executor.hold)
	require.NoError(t, <-done)
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, concurrent.transitions())
}

func TestExecute_ExitHandlerRunsAfterAFailure(t *testing.T) {
	f := newFixtureForJob(t, compiledJob(t, "failing/pipeline_with_exit_handler.yaml"), nil)
	f.executor.behaviors["fail_op"] = fails("the component exited with code 1")

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	transitions := f.transitions()
	require.Len(t, transitions, 2)
	assert.Contains(t, transitions[1], "FAILED")
	assert.Contains(t, transitions[1], `task "fail-op" failed`)

	taskStates := f.taskStates(t)
	assert.Equal(t, "FAILED", taskStates["fail-op"])
	assert.Equal(t, "FAILED", taskStates["exit-handler-1"])
	assert.Equal(t, "FAILED", taskStates["ROOT"])
	// The exit task is "print-op" at the root; it runs although the group it
	// guards failed, and after that group finished.
	ran := f.executor.ran()
	require.Contains(t, ran, "fail_op")
	assert.Equal(t, "print_op", ran[len(ran)-1], "the exit task runs last: %v", ran)
	assert.Equal(t, "SUCCEEDED", taskStates["print-op"])
}

// An exit task is told how the tasks it follows ended. While the outcome of
// one of them could not be stored, that task is still stored as running, and
// an exit task started then is told so and keeps that answer for good. It is
// not started: the run is left unfinished, and the exit task runs when the
// run is continued and the outcome is stored.
func TestExecute_ExitHandlerWaitsForAnOutcomeThatCouldNotBeStored(t *testing.T) {
	f := newFixtureForJob(t, compiledJob(t, "failing/pipeline_with_exit_handler.yaml"), nil)
	var outage sync.Once
	f.executor.behaviors["fail_op"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		// The API is away for the writes that record this task, and back
		// for everything after. The task beside it is recorded first, so
		// that the outage is this task's alone.
		// This is not the test's goroutine: a missed prerequisite is
		// reported and returned as an error, since ending this goroutine
		// would leave the run waiting for its result.
		var prerequisite error
		outage.Do(func() {
			if !assert.Eventually(t, func() bool { return f.taskStates(t)["print-op-2"] == "SUCCEEDED" }, 10*time.Second, time.Millisecond) {
				prerequisite = errors.New("print-op-2 was not recorded as succeeded")
				return
			}
			f.api.failingUpdates.Store(2)
		})
		if prerequisite != nil {
			return runtime.TaskExecutionResult{}, prerequisite
		}
		return fails("the component exited with code 1")(request)
	}

	require.ErrorContains(t, f.coordinator.Execute(context.Background(), "run-1"), `record the outcome of task "fail-op"`)

	assert.Equal(t, apiv2.PipelineTask_RUNNING, f.tasks(t)["fail-op"].GetState())
	_, exitTaskStarted := f.taskStates(t)["print-op"]
	assert.False(t, exitTaskStarted, "the exit task ran while the task it follows was still stored as running: %v", f.executor.ran())

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	ran := f.executor.ran()
	assert.Equal(t, "print_op", ran[len(ran)-1], "the exit task runs once the outcome is stored: %v", ran)
	taskStates := f.taskStates(t)
	assert.Equal(t, "FAILED", taskStates["fail-op"])
	assert.Equal(t, "SUCCEEDED", taskStates["print-op"])
	assert.Contains(t, f.transitions()[len(f.transitions())-1], "FAILED")
}

// retryOnFailure gives a task's retry policy the kind that retries what its
// component does. A policy that names no kind, as set_retry() compiles it
// without its policy argument, retries only what the runtime could not do.
func retryOnFailure(t *testing.T, job *pipelinespec.PipelineJob, task string) *pipelinespec.PipelineJob {
	t.Helper()
	fields := func(of *structpb.Value, name string) *structpb.Value {
		return of.GetStructValue().GetFields()[name]
	}
	tasks := fields(fields(job.GetPipelineSpec().GetFields()["root"], "dag"), "tasks")
	policy := fields(fields(tasks, task), "retryPolicy").GetStructValue()
	require.NotNil(t, policy, "task %s has no retry policy", task)
	policy.Fields["policy"] = structpb.NewStringValue(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE.String())
	return job
}

// set_retry() without a policy leaves the kind of failure to the deployment,
// and KFP's bundled Argo Workflows configuration retries errors, not a
// component that fails. The runtime does the same.
func TestExecute_APolicyThatNamesNoKindDoesNotRetryAComponentThatFails(t *testing.T) {
	f := newFixtureForJob(t, compiledJob(t, "driver_plugin/pipeline_with_flaky_retry.yaml"), nil)
	f.executor.behaviors["flaky_add"] = fails("the component exited with code 1")

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	attempts := 0
	for _, component := range f.executor.ran() {
		if component == "flaky_add" {
			attempts++
		}
	}
	assert.Equal(t, 1, attempts, "the pipeline allows two retries, of errors")
	assert.Contains(t, f.transitions()[1], "FAILED")
}

func TestExecute_RetriesAFailedTaskWithItsOwnLogAndIndex(t *testing.T) {
	f := newFixtureForJob(t, retryOnFailure(t, compiledJob(t, "driver_plugin/pipeline_with_flaky_retry.yaml"), "flaky-add"), nil)
	// Like the real component: fail unless told this is a retry.
	f.executor.behaviors["flaky_add"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		for _, variable := range request.Container.GetEnv() {
			if variable.GetName() == retryIndexEnv && variable.GetValue() != "0" {
				return defaultOutputs(request), nil
			}
		}
		return fails("the component exited with code 1")(request)
	}

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions())

	var attempts []runtime.TaskExecutionRequest
	for _, request := range f.executor.submitted {
		if componentOf(request) == "flaky_add" {
			attempts = append(attempts, request)
		}
	}
	require.Len(t, attempts, 2, "one failure, one successful retry")
	assert.Equal(t, attempts[0].Identity.TaskID, attempts[1].Identity.TaskID, "a retry is the same task")
	assert.NotEqual(t, attempts[0].Identity.AttemptID, attempts[1].Identity.AttemptID, "but a new attempt")
	assert.Equal(t, "SUCCEEDED", f.taskStates(t)["flaky-add"])

	// Both attempts were released, and each kept its own log.
	assert.Subset(t, f.executor.cleaned, []string{attempts[0].Identity.AttemptID, attempts[1].Identity.AttemptID})
	assert.Empty(t, f.runs.attempts)
	var logs []string
	require.NoError(t, filepath.Walk(f.artifactRoot, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.Contains(path, "flaky-add") {
			logs = append(logs, filepath.Base(path))
		}
		return err
	}))
	assert.ElementsMatch(t, []string{"executor-logs", "executor-logs-1"}, logs)
}

func TestExecute_GivesUpWhenRetriesAreExhausted(t *testing.T) {
	f := newFixtureForJob(t, retryOnFailure(t, compiledJob(t, "driver_plugin/pipeline_with_flaky_retry.yaml"), "flaky-add"), nil)
	f.executor.behaviors["flaky_add"] = fails("the component exited with code 1")

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	attempts := 0
	for _, component := range f.executor.ran() {
		if component == "flaky_add" {
			attempts++
		}
	}
	// The pipeline allows two retries.
	assert.Equal(t, 3, attempts)
	assert.Contains(t, f.transitions()[1], "FAILED")
	assert.Equal(t, "FAILED", f.taskStates(t)["flaky-add"])
}

// The longest time a policy allows for retries is counted from the task's
// first attempt, as Argo Workflows counts it: a retry whose wait would end
// after it is not made, whatever is left of the count.
func TestExecute_DoesNotRetryPastTheLongestTimeForRetries(t *testing.T) {
	retrying := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 5, backoffDuration: 10s, backoffFactor: 2, backoffMaxDuration: 15s, policy: POLICY_ON_FAILURE}", 1)
	f := newFixtureForJob(t, jobFromYAML(t, retrying), nil)
	f.executor.behaviors["produce"] = fails("the component exited with code 1")

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	// The first retry waits 10s. The second would wait 20s more.
	assert.Equal(t, 2, f.executor.launches()["produce"])
	assert.Equal(t, "FAILED", f.taskStates(t)["produce"])
}

// launchBudget is the time launchPipeline's retry policy allows for retries.
// Elapsed time is real in the tests that use it.
const launchBudget = 2 * time.Second

// launchPipeline is the two-step pipeline with a first task that is retried
// once, within launchBudget, when its component fails.
var launchPipeline = strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
	"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1, policy: POLICY_ON_FAILURE, backoffMaxDuration: 2s}", 1)

// newLaunchFixture returns a fixture for launchPipeline on an executor with
// capacity for one workload. The first task fails once and then succeeds.
func newLaunchFixture(t *testing.T) *fixture {
	t.Helper()
	one := 1
	f := newFixtureForJob(t, jobFromYAML(t, launchPipeline), func(executor *fakeExecutor, _ *Options) {
		executor.capacity = &one
	})
	f.failOnce()
	return f
}

// failOnce makes the first task of the two-step pipeline fail once and then
// succeed.
func (f *fixture) failOnce() {
	var calls atomic.Int32
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		if calls.Add(1) == 1 {
			return fails("the component exited with code 1")(request)
		}
		return succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})(request)
	}
	f.executor.behaviors["consume"] = succeedWith(nil)
}

// holdCapacityAtTheRetry takes the executor's only slot as the retry is
// decided, as another workload would, and reports when that was.
func (f *fixture) holdCapacityAtTheRetry(t *testing.T) <-chan time.Time {
	decided := make(chan time.Time, 1)
	f.runs.onDecideRetry = func() {
		select {
		case f.coordinator.slots <- struct{}{}:
		default:
			t.Error("the executor's capacity was taken when the retry was decided")
		}
		decided <- time.Now()
	}
	return decided
}

// within returns what the channel delivers, or fails the test.
func within[T any](t *testing.T, delivered <-chan T) T {
	t.Helper()
	select {
	case value := <-delivered:
		return value
	case <-time.After(10 * time.Second):
		t.Fatal("waited in vain")
	}
	var none T
	return none
}

// Whether an attempt is launched is decided by one rule, whatever happened
// while the attempt waited to be launched: nothing is launched for a run that
// is being stopped, and no retry once the time its policy allows for retries
// is over. That time starts when the task's first attempt is submitted, as
// Argo Workflows counts it from when the first attempt's node starts, after
// any wait for parallelism. Each scenario is run under each condition, and
// the rule decides which workloads are submitted and what is left recorded.
func TestExecute_OneRuleDecidesWhetherAnAttemptIsLaunched(t *testing.T) {
	const (
		// Another workload holds the only slot while the attempt waits.
		uninterrupted = "uninterrupted"
		// The worker stops while the attempt waits for capacity, and the
		// worker that takes over waits for capacity as well.
		restarted = "worker restarted"
		// The run is stopped while the attempt waits for capacity.
		stopped = "run stopped"
		// The cleanup of the failed attempt fails for a while, and its
		// retry waits for it. Retried after pauses that double from a
		// millisecond, eleven failures take 2047ms.
		cleanupDelayed = "cleanup delayed"
	)
	for _, scenario := range []struct {
		name string
		// retry is set when the attempt that waits is the retry of a first
		// attempt that failed; otherwise it is the first attempt.
		retry bool
		// late is set when the wait ends only after the time for retries:
		// counted from the first submission for a retry, and from the
		// task's creation for a first attempt.
		late bool
	}{
		{name: "a retry that can start in time", retry: true},
		{name: "a retry that can start only after its deadline", retry: true, late: true},
		{name: "a first attempt that waited longer than the time for retries", late: true},
	} {
		for _, condition := range []string{uninterrupted, restarted, stopped, cleanupDelayed} {
			if condition == cleanupDelayed && !scenario.retry {
				// Only a retry follows an attempt that is cleaned up.
				continue
			}
			t.Run(condition+"/"+scenario.name, func(t *testing.T) {
				f := newLaunchFixture(t)
				slots := f.coordinator.slots
				waits := f.retryWaits
				var decided <-chan time.Time
				switch {
				case condition == cleanupDelayed:
					f.executor.cleanupFailures = 2
					if scenario.late {
						f.executor.cleanupFailures = 11
					}
				case scenario.retry:
					decided = f.holdCapacityAtTheRetry(t)
				default:
					slots <- struct{}{}
					waits = func() bool { return len(f.attemptsInFlight()) == 1 }
				}

				switch condition {
				case uninterrupted:
					done := make(chan error, 1)
					go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
					switch {
					case scenario.retry && scenario.late:
						// The time for retries started before the decision.
						time.Sleep(time.Until(within(t, decided).Add(launchBudget)) + 50*time.Millisecond)
					case scenario.retry:
						within(t, decided)
					default:
						require.Eventually(t, waits, 10*time.Second, time.Millisecond)
						time.Sleep(launchBudget + 100*time.Millisecond)
					}
					<-slots
					require.NoError(t, within(t, done))
				case restarted:
					f.executeUntil(t, waits)
					restartedWorker := f.restart(t)
					slots = restartedWorker.slots
					switch {
					case scenario.retry && scenario.late:
						// Most of the time for retries passed while no
						// worker ran, and the rest passes while the worker
						// that takes over waits for capacity.
						deadline := time.Now().Add(300 * time.Millisecond)
						f.setFirstSubmission(t, f.tasks(t)["produce"].GetTaskId(), deadline.Add(-launchBudget))
						slots <- struct{}{}
						go func() {
							time.Sleep(time.Until(deadline) + 50*time.Millisecond)
							<-slots
						}()
					case !scenario.retry:
						f.moveCreation(t, "produce", time.Now().Add(-2*time.Minute))
					}
					require.NoError(t, restartedWorker.Execute(context.Background(), "run-1"))
				case stopped:
					done := make(chan error, 1)
					go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
					require.Eventually(t, waits, 10*time.Second, time.Millisecond)
					f.runs.cancelRequested.Store(true)
					require.NoError(t, within(t, done))
					<-slots
				case cleanupDelayed:
					require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
				}

				launched := map[string]int{"produce": 2, "consume": 1}
				state, message, end := apiv2.PipelineTask_SUCCEEDED, "", "SUCCEEDED"
				switch {
				case condition == stopped:
					launched = map[string]int{}
					if scenario.retry {
						launched["produce"] = 1
					}
					state, message, end = apiv2.PipelineTask_FAILED, terminatedMessage, "CANCELED"
				case scenario.retry && scenario.late:
					launched = map[string]int{"produce": 1}
					state, message, end = apiv2.PipelineTask_FAILED, "its retry was not started: the time its retry policy allows for retries", "FAILED"
				}
				assert.Equal(t, launched, f.executor.launches(), "the workloads that were submitted")
				produce := f.tasks(t)["produce"]
				assert.Equal(t, state, produce.GetState())
				assert.Contains(t, produce.GetStatusMetadata().GetMessage(), message)
				transitions := f.transitions()
				assert.True(t, strings.HasPrefix(transitions[len(transitions)-1], end), "the run ended as %v", transitions)
				assert.Empty(t, f.attemptsInFlight(), "attempts are left recorded")
				assert.Empty(t, slots, "capacity was not given back")
			})
		}
	}
}

func TestRetryAfter(t *testing.T) {
	failure := func(condition runtime.FailureCondition) attemptOutcome {
		return attemptOutcome{failure: "failed", condition: condition, resolved: true}
	}
	policy := func(kind pipelinespec.PipelineTaskSpec_RetryPolicy_Policy) *pipelinespec.PipelineTaskSpec_RetryPolicy {
		return &pipelinespec.PipelineTaskSpec_RetryPolicy{MaxRetryCount: 2, Policy: kind}
	}
	unspecified := pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_UNSPECIFIED

	for name, test := range map[string]struct {
		policy  *pipelinespec.PipelineTaskSpec_RetryPolicy
		used    int
		outcome attemptOutcome
		want    bool
	}{
		"no policy": {nil, 0, failure(runtime.UserWorkloadFailure), false},
		// A policy that names no kind is the one of KFP's bundled Argo
		// Workflows configuration, OnError: set_retry() without a policy
		// retries what the runtime could not do, not what the component did.
		"user failure, unspecified":       {policy(unspecified), 0, failure(runtime.UserWorkloadFailure), false},
		"missing output, unspecified":     {policy(unspecified), 0, failure(runtime.InvalidDeclaredOutput), false},
		"infrastructure, unspecified":     {policy(unspecified), 1, failure(runtime.RetryableInfrastructureFailure), true},
		"budget spent":                    {policy(unspecified), 2, failure(runtime.RetryableInfrastructureFailure), false},
		"success":                         {policy(unspecified), 0, attemptOutcome{resolved: true}, false},
		"user failure, always":            {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ALWAYS), 0, failure(runtime.UserWorkloadFailure), true},
		"missing output, on failure":      {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE), 0, failure(runtime.InvalidDeclaredOutput), true},
		"infrastructure, always":          {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ALWAYS), 0, failure(runtime.RetryableInfrastructureFailure), true},
		"fatal, even with always":         {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ALWAYS), 0, failure(runtime.FatalInfrastructureFailure), false},
		"unknown outcome":                 {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ALWAYS), 0, attemptOutcome{failure: "unknown", condition: runtime.ObservationError}, false},
		"user failure, on failure":        {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE), 0, failure(runtime.UserWorkloadFailure), true},
		"infrastructure, on failure":      {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE), 0, failure(runtime.RetryableInfrastructureFailure), false},
		"user failure, on error":          {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_ERROR), 0, failure(runtime.UserWorkloadFailure), false},
		"infrastructure, on error":        {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_ERROR), 0, failure(runtime.RetryableInfrastructureFailure), true},
		"infrastructure, transient error": {policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_TRANSIENT_ERROR), 0, failure(runtime.RetryableInfrastructureFailure), true},
	} {
		_, again := retryAfter(test.policy, test.used, test.outcome, 0, 0)
		assert.Equal(t, test.want, again, name)
	}

	// The wait grows by the factor. A retry is made while its wait ends
	// within the policy's maximum duration, counted from the first attempt.
	backoff := &pipelinespec.PipelineTaskSpec_RetryPolicy{MaxRetryCount: 10, BackoffDuration: durationSeconds(10), BackoffFactor: 3, BackoffMaxDuration: durationSeconds(60), Policy: pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE}
	for _, test := range []struct {
		used    int
		elapsed time.Duration
		wait    time.Duration
		again   bool
	}{
		{used: 0, elapsed: 0, wait: 10 * time.Second, again: true},
		{used: 1, elapsed: 10 * time.Second, wait: 30 * time.Second, again: true},
		// Attempts that took no time leave room for a wait up to the end.
		{used: 1, elapsed: 30 * time.Second, wait: 30 * time.Second, again: true},
		{used: 1, elapsed: 31 * time.Second, again: false},
		// 90s more, where the wait alone is longer than the maximum.
		{used: 2, elapsed: 40 * time.Second, again: false},
		// A wait that no duration holds.
		{used: 9, elapsed: 0, again: false},
		{used: 0, elapsed: 61 * time.Second, again: false},
	} {
		wait, again := retryAfter(backoff, test.used, failure(runtime.UserWorkloadFailure), test.elapsed, 0)
		assert.Equal(t, test.again, again, "retry %d after %s", test.used, test.elapsed)
		assert.Equal(t, test.wait, wait, "retry %d after %s", test.used, test.elapsed)
	}
	huge := &pipelinespec.PipelineTaskSpec_RetryPolicy{MaxRetryCount: 5000, BackoffDuration: durationSeconds(10), BackoffFactor: 3, Policy: pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE}
	_, again := retryAfter(huge, 4000, failure(runtime.UserWorkloadFailure), 0, 0)
	assert.False(t, again, "a wait beyond what a duration holds")

	// Without a backoff of its own a retry waits nothing, and is made until
	// the default maximum of an hour has passed.
	immediate := policy(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE)
	wait, again := retryAfter(immediate, 0, failure(runtime.UserWorkloadFailure), 59*time.Minute, 0)
	assert.True(t, again)
	assert.Zero(t, wait)
	_, again = retryAfter(immediate, 0, failure(runtime.UserWorkloadFailure), 61*time.Minute, 0)
	assert.False(t, again)

	// After an infrastructure failure the wait is at least the runtime's
	// own, and that one counts toward the maximum as well.
	infrastructure := &pipelinespec.PipelineTaskSpec_RetryPolicy{MaxRetryCount: 10, BackoffMaxDuration: durationSeconds(60)}
	wait, again = retryAfter(infrastructure, 2, failure(runtime.RetryableInfrastructureFailure), 0, 0)
	assert.True(t, again)
	assert.Equal(t, infrastructureBackoff(2, 0), wait)
	_, again = retryAfter(infrastructure, 2, failure(runtime.RetryableInfrastructureFailure), 59*time.Second, 0)
	assert.False(t, again)
}

func TestInfrastructureBackoff(t *testing.T) {
	// Without jitter: half of a second, doubling, up to half a minute.
	for used, want := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second} {
		assert.Equal(t, want, infrastructureBackoff(used, 0), "retry %d", used)
	}
	assert.Equal(t, 30*time.Second, infrastructureBackoff(20, 0))
	assert.Equal(t, 30*time.Second, infrastructureBackoff(1000, 0), "no overflow")
	// Jitter spreads the wait over the upper half, never beyond the cap.
	assert.Equal(t, 750*time.Millisecond, infrastructureBackoff(0, 0.5))
	assert.Less(t, infrastructureBackoff(20, 0.999), time.Minute)
	assert.Greater(t, infrastructureBackoff(20, 0.999), 59*time.Second)
}

// A retry that follows an infrastructure failure waits although the pipeline
// asked for no delay, and from when it may run is recorded with its attempt,
// for a worker that takes over meanwhile.
func TestExecute_AnInfrastructureRetryWaitsAndRecordsUntilWhen(t *testing.T) {
	retrying := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1}", 1)
	f := newFixtureForJob(t, jobFromYAML(t, retrying), nil)
	var calls atomic.Int32
	var waiting Attempt
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		if calls.Add(1) == 1 {
			return runtime.TaskExecutionResult{Failure: &runtime.TaskFailure{Condition: runtime.RetryableInfrastructureFailure, Message: "image pull failed"}}, nil
		}
		// The retry runs: what was recorded for it while it waited?
		attempts, _ := f.runs.Attempts("run-1")
		waiting = attempts[0]
		return succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})(request)
	}
	f.executor.behaviors["consume"] = succeedWith(nil)
	started := time.Now()

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions())
	assert.Equal(t, 1, waiting.Retry)
	// The pipeline set no backoff, yet the retry was not launched at once.
	assert.True(t, waiting.NotBefore.After(started), "the retry has no recorded wait")
}

func TestExecute_StoppingARunCancelsItsWorkloads(t *testing.T) {
	f := newFixtureForJob(t, compiledJob(t, "failing/pipeline_with_exit_handler.yaml"), func(executor *fakeExecutor, _ *Options) {
		// Every workload runs until it is canceled.
		executor.hold = make(chan struct{})
	})
	done := make(chan error, 1)
	go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
	require.Eventually(t, func() bool { return len(f.executor.ran()) > 0 }, 5*time.Second, time.Millisecond)

	f.runs.cancelRequested.Store(true)
	require.NoError(t, <-done)

	transitions := f.transitions()
	assert.Equal(t, "CANCELED: terminated", transitions[len(transitions)-1])
	f.executor.mutex.Lock()
	canceled, cleaned, submitted := len(f.executor.canceled), len(f.executor.cleaned), len(f.executor.submitted)
	f.executor.mutex.Unlock()
	assert.Equal(t, submitted, canceled, "every running workload is stopped")
	assert.Equal(t, submitted, cleaned)
	assert.Empty(t, f.runs.attempts)
	// Nothing new starts once the run is stopped, not even the exit handler,
	// which is the root task "print-op".
	taskStates := f.taskStates(t)
	assert.NotContains(t, taskStates, "print-op")
	for name, state := range taskStates {
		assert.NotContains(t, state, "RUNNING", name)
	}
}

func durationSeconds(seconds int64) *durationpb.Duration {
	return &durationpb.Duration{Seconds: seconds}
}

// A pipeline can ask for its job's resource name, and may expect it to begin
// with the pipeline's name, as an Argo Workflow's name does.
func TestExecute_ResourceNameStartsWithThePipelineName(t *testing.T) {
	f := newFixtureForJob(t, compiledJob(t, "critical/pipeline_with_placeholders.yaml"), nil)
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions())

	require.Len(t, f.executor.submitted, 1)
	parameters := f.executor.submitted[0].ExecutorInput.GetInputs().GetParameterValues()
	assert.Equal(t, "pipeline-with-placeholders-run-1", parameters["job_resource_name"].GetStringValue())
	assert.Equal(t, "run-1", parameters["job_id"].GetStringValue())
	assert.Equal(t, "print-all-placeholders", parameters["task_name"].GetStringValue())
	assert.NotEmpty(t, parameters["job_name"].GetStringValue())
	assert.NotEmpty(t, parameters["task_id"].GetStringValue())
}
