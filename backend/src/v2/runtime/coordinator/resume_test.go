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
	"fmt"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// restart returns a coordinator like the fixture's, as a worker that starts
// after the first one stopped would create: nothing in memory, the same
// database, API and executor backend.
func (f *fixture) restart(t *testing.T) *Coordinator {
	t.Helper()
	restarted, err := New(f.coordinator.options)
	require.NoError(t, err)
	return restarted
}

// executeWithAStop executes the run and stops the worker as it begins to wait
// for its nth workload. It reports whether the run was still unfinished when
// the worker stopped.
func (f *fixture) executeWithAStop(t *testing.T, n int32) bool {
	t.Helper()
	ctx, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()
	var waits atomic.Int32
	f.executor.mutex.Lock()
	f.executor.beforeWait = func(runtime.TaskExecutionRequest) {
		if waits.Add(1) == n {
			stopWorker()
		}
	}
	f.executor.mutex.Unlock()
	err := f.coordinator.Execute(ctx, "run-1")
	f.executor.mutex.Lock()
	f.executor.beforeWait = nil
	f.executor.mutex.Unlock()
	if ctx.Err() == nil {
		require.NoError(t, err)
		return false
	}
	require.ErrorIs(t, err, context.Canceled)
	return true
}

// launches returns how often each component's workload was launched.
func (e *fakeExecutor) launches() map[string]int {
	counts := map[string]int{}
	for _, name := range e.ran() {
		counts[name]++
	}
	return counts
}

func (f *fixture) attemptsInFlight() []string {
	attempts, _ := f.runs.Attempts("run-1")
	ids := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		ids = append(ids, attempt.AttemptID)
	}
	sort.Strings(ids)
	return ids
}

// Whenever the worker stops, the next one must bring the run to the same end
// as if nothing had happened: the same tasks in the same states, and every
// workload launched exactly once.
func TestResume_AStoppedWorkerChangesNothingAboutTheRun(t *testing.T) {
	loopItems, err := structpb.NewList([]any{
		map[string]any{"A_a": "1", "B_b": "2"},
		map[string]any{"A_a": "10", "B_b": "20"},
	})
	require.NoError(t, err)
	for name, scenario := range map[string]struct {
		job       func(t *testing.T) *pipelinespec.PipelineJob
		configure func(executor *fakeExecutor)
	}{
		"two tasks in sequence": {
			job: func(t *testing.T) *pipelinespec.PipelineJob { return jobFromYAML(t, twoStepPipeline) },
			configure: func(executor *fakeExecutor) {
				executor.behaviors["produce"] = succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})
				executor.behaviors["consume"] = succeedWith(nil)
			},
		},
		"a condition": {
			job: func(t *testing.T) *pipelinespec.PipelineJob {
				return compiledJob(t, "essential/pipeline_with_condition.yaml")
			},
			configure: func(executor *fakeExecutor) {
				executor.behaviors["flip_coin_op"] = returns(structpb.NewStringValue("heads"))
			},
		},
		"nested and parallel loops": {
			job: func(t *testing.T) *pipelinespec.PipelineJob {
				return compiledJob(t, "parallel_and_nested/pipeline_with_loops.yaml")
			},
			configure: func(executor *fakeExecutor) {
				executor.behaviors["args_generator_op"] = returns(structpb.NewListValue(loopItems))
			},
		},
		"a pipeline in a pipeline": {
			job: func(t *testing.T) *pipelinespec.PipelineJob {
				return compiledJob(t, "parallel_and_nested/pipeline_in_pipeline.yaml")
			},
			configure: func(*fakeExecutor) {},
		},
		"a failure with an exit handler": {
			job: func(t *testing.T) *pipelinespec.PipelineJob {
				return compiledJob(t, "failing/pipeline_with_exit_handler.yaml")
			},
			configure: func(executor *fakeExecutor) {
				executor.behaviors["fail_op"] = fails("the component exited with code 1")
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			undisturbed := newFixtureForJob(t, scenario.job(t), nil)
			scenario.configure(undisturbed.executor)
			require.NoError(t, undisturbed.coordinator.Execute(context.Background(), "run-1"))
			wantTasks, wantLaunches := undisturbed.taskStates(t), undisturbed.executor.launches()
			wantEnd := undisturbed.transitions()[len(undisturbed.transitions())-1]
			require.NotEmpty(t, wantLaunches)

			// Stop the worker at each point where it waits for a workload.
			for n := int32(1); n <= int32(len(undisturbed.executor.submitted)); n++ {
				f := newFixtureForJob(t, scenario.job(t), nil)
				scenario.configure(f.executor)
				if !f.executeWithAStop(t, n) {
					continue
				}
				at := fmt.Sprintf("worker stopped at wait %d", n)
				assert.NotContains(t, f.transitions(), wantEnd, "%s: the run must be left unfinished", at)

				require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"), at)
				assert.Equal(t, wantEnd, f.transitions()[len(f.transitions())-1], at)
				assert.Equal(t, wantTasks, f.taskStates(t), at)
				assert.Equal(t, wantLaunches, f.executor.launches(), "%s: a workload was launched again or not at all", at)
				assert.Empty(t, f.attemptsInFlight(), "%s: every attempt must be released in the end", at)
			}
		})
	}
}

// The attempt that was in flight keeps its identity: the executor is asked to
// find that workload, not given a new one.
func TestResume_ContinuesTheSameAttempt(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1, "the attempt the worker was waiting for")
	produced := f.tasks(t)["produce"]
	require.Equal(t, apiv2.PipelineTask_RUNNING, produced.GetState())

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))
	assert.Equal(t, inFlight, f.executor.recovered, "the workload is located by its attempt")
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran(), "nothing ran twice")
	// The task that was running is the one that finished.
	finished := f.tasks(t)["produce"]
	assert.Equal(t, produced.GetTaskId(), finished.GetTaskId())
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, finished.GetState())
	assert.Contains(t, f.executor.cleaned, inFlight[0], "the continued attempt is released like any other")
}

// stopDuringRecordAPI fails a call whose context is over, as the API client
// does and the mock does not, and stops the worker as the outputs of the task
// named stopAt are written.
type stopDuringRecordAPI struct {
	kfpapi.API
	stopAt     string
	stopWorker func()
	stopped    atomic.Bool
}

func (a *stopDuringRecordAPI) UpdateTasksBulk(ctx context.Context, request *apiv2.UpdateTasksBulkRequest) (*apiv2.UpdateTasksBulkResponse, error) {
	for _, task := range request.GetTasks() {
		if task.GetName() == a.stopAt && len(task.GetOutputs().GetParameters()) > 0 && a.stopped.CompareAndSwap(false, true) {
			a.stopWorker()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.API.UpdateTasksBulk(ctx, request)
}

func (a *stopDuringRecordAPI) UpdateTask(ctx context.Context, request *apiv2.UpdateTaskRequest) (*apiv2.PipelineTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.API.UpdateTask(ctx, request)
}

func (a *stopDuringRecordAPI) GetRun(ctx context.Context, request *apiv2.GetRunRequest) (*apiv2.Run, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.API.GetRun(ctx, request)
}

func (a *stopDuringRecordAPI) GetTask(ctx context.Context, request *apiv2.GetTaskRequest) (*apiv2.PipelineTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.API.GetTask(ctx, request)
}

func (a *stopDuringRecordAPI) UpdateStatuses(ctx context.Context, run *apiv2.Run, spec *structpb.Struct, task *apiv2.PipelineTask) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.API.UpdateStatuses(ctx, run, spec, task)
}

// A worker that stops while it records a task's result lets the record
// finish: a component that succeeded is not stored as failed because the
// server was stopped at that moment.
func TestResume_AStopWhileAResultIsRecordedLetsTheRecordFinish(t *testing.T) {
	ctx, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()
	var api *stopDuringRecordAPI
	f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(_ *fakeExecutor, options *Options) {
		api = &stopDuringRecordAPI{API: options.API, stopAt: "produce", stopWorker: stopWorker}
		options.API = api
	})
	f.executor.behaviors["produce"] = succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})
	f.executor.behaviors["consume"] = succeedWith(nil)

	require.ErrorIs(t, f.coordinator.Execute(ctx, "run-1"), context.Canceled)
	require.True(t, api.stopped.Load(), "the worker was not stopped while the result was recorded")
	assert.Equal(t, []string{"RUNNING"}, f.transitions(), "the run has no outcome")
	produce := f.tasks(t)["produce"]
	require.Equal(t, apiv2.PipelineTask_SUCCEEDED.String(), produce.GetState().String(), produce.GetStatusMetadata().GetMessage())
	require.Len(t, produce.GetOutputs().GetParameters(), 1)
	assert.Equal(t, float64(3), produce.GetOutputs().GetParameters()[0].GetValue().GetNumberValue())

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "RUNNING", "SUCCEEDED"}, f.transitions())
	assert.Equal(t, map[string]int{"produce": 1, "consume": 1}, f.executor.launches())
	assert.Empty(t, f.attemptsInFlight())
}

// A workload that was launched can be gone when the worker is back: its
// container removed, its host rebooted. The component may have done its work
// or part of it. Running it again is a retry, and a task whose pipeline
// allows none is not run a second time.
func TestResume_AWorkloadLostWhileTheWorkerWasDownIsNotRunAgain(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	require.NotEmpty(t, f.runs.references[inFlight[0]], "the launch was recorded")
	// The container disappears while no worker runs.
	f.executor.mutex.Lock()
	delete(f.executor.requests, inFlight[0])
	f.executor.mutex.Unlock()

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))

	transitions := f.transitions()
	require.Len(t, transitions, 3)
	assert.Contains(t, transitions[2], "FAILED")
	assert.Contains(t, transitions[2], "is gone and left no result")
	assert.Equal(t, []string{"produce"}, f.executor.ran(), "the component ran a second time although its task has no retries")
	assert.Equal(t, apiv2.PipelineTask_FAILED, f.tasks(t)["produce"].GetState())
	assert.Empty(t, f.attemptsInFlight())
}

// With a retry policy the lost workload is an infrastructure failure like
// any other: the task is retried, as a new attempt.
func TestResume_AWorkloadLostWhileTheWorkerWasDownIsRetriedIfThePipelineAllowsIt(t *testing.T) {
	retrying := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1}", 1)
	f := newFixtureForJob(t, jobFromYAML(t, retrying), nil)
	f.executor.behaviors["produce"] = succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})
	f.executor.behaviors["consume"] = succeedWith(nil)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	f.executor.mutex.Lock()
	delete(f.executor.requests, inFlight[0])
	f.executor.mutex.Unlock()

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "RUNNING", "SUCCEEDED"}, f.transitions())
	require.Len(t, f.executor.submitted, 3, "produce, its retry, and consume")
	assert.Equal(t, "produce", componentOf(f.executor.submitted[1]))
	assert.NotEqual(t, inFlight[0], f.executor.submitted[1].Identity.AttemptID, "a retry is a new attempt")
	assert.Contains(t, f.executor.cleaned, inFlight[0], "what the lost attempt staged is released")
}

// moveCreation changes when the run's task was created, as if that had been
// at another time.
func (f *fixture) moveCreation(t *testing.T, name string, createdAt time.Time) {
	t.Helper()
	task := f.tasks(t)[name]
	task.CreateTime = timestamppb.New(createdAt)
	_, err := f.api.UpdateTask(context.Background(), &apiv2.UpdateTaskRequest{TaskId: task.GetTaskId(), RunId: "run-1", Task: task})
	require.NoError(t, err)
}

// The time a policy allows for retries does not start again with the worker:
// it is counted from when the task's first attempt was submitted, which is
// recorded with the task's attempt. A task for which that was not recorded
// counts from when it was created, which is stored with it.
func TestResume_DoesNotRetryATaskWhoseTimeForRetriesPassedWhileTheWorkerWasDown(t *testing.T) {
	retrying := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1, backoffMaxDuration: 60s}", 1)
	for name, recorded := range map[string]bool{"from its first submission": true, "from its creation, without a recorded submission": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixtureForJob(t, jobFromYAML(t, retrying), nil)
			require.True(t, f.executeWithAStop(t, 1))
			inFlight := f.attemptsInFlight()
			require.Len(t, inFlight, 1)
			produce := f.tasks(t)["produce"]
			attempts, err := f.runs.Attempts("run-1")
			require.NoError(t, err)
			// The container disappears while no worker runs, which is for two
			// minutes.
			f.executor.mutex.Lock()
			delete(f.executor.requests, inFlight[0])
			f.executor.mutex.Unlock()
			if recorded {
				assert.False(t, attempts[0].FirstSubmitted.IsZero(), "when the first attempt was submitted is not recorded")
				f.setFirstSubmission(t, produce.GetTaskId(), time.Now().Add(-2*time.Minute))
			} else {
				f.setFirstSubmission(t, produce.GetTaskId(), time.Time{})
				f.moveCreation(t, "produce", time.Now().Add(-2*time.Minute))
			}

			require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))

			assert.Equal(t, 1, f.executor.launches()["produce"], "the task was retried after the time its policy allows")
			assert.Equal(t, apiv2.PipelineTask_FAILED, f.tasks(t)["produce"].GetState())
			assert.Empty(t, f.attemptsInFlight())
		})
	}
}

// A retry that was waiting when the worker stopped is not launched by a
// worker that starts after the time the policy allows for retries.
func TestResume_DoesNotLaunchARetryWhoseTimePassedWhileItWaited(t *testing.T) {
	retrying := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1, backoffMaxDuration: 60s}", 1)
	f := newFixtureForJob(t, jobFromYAML(t, retrying), nil)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	// As if the attempt were the retry, recorded and still waiting, of a
	// task that was first submitted two minutes ago.
	produce := f.tasks(t)["produce"]
	f.executor.mutex.Lock()
	delete(f.executor.requests, inFlight[0])
	f.executor.mutex.Unlock()
	f.runs.mutex.Lock()
	delete(f.runs.references, inFlight[0])
	waiting := f.runs.started[produce.GetTaskId()]
	waiting.Retry, waiting.NotBefore = 1, time.Now().Add(-time.Minute)
	f.runs.started[produce.GetTaskId()] = waiting
	f.runs.mutex.Unlock()
	f.setFirstSubmission(t, produce.GetTaskId(), time.Now().Add(-2*time.Minute))

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))

	assert.Equal(t, 1, f.executor.launches()["produce"], "the retry was launched after the time its policy allows")
	transitions := f.transitions()
	assert.Contains(t, transitions[len(transitions)-1], "FAILED")
	assert.Contains(t, transitions[len(transitions)-1], "the time its retry policy allows")
	assert.Equal(t, apiv2.PipelineTask_FAILED, f.tasks(t)["produce"].GetState())
	assert.Empty(t, f.attemptsInFlight())
}

// executeUntil executes the run and stops the worker once condition holds.
func (f *fixture) executeUntil(t *testing.T, condition func() bool) {
	t.Helper()
	ctx, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()
	done := make(chan error, 1)
	go func() { done <- f.coordinator.Execute(ctx, "run-1") }()
	require.Eventually(t, condition, 10*time.Second, time.Millisecond)
	stopWorker()
	require.ErrorIs(t, within(t, done), context.Canceled)
}

// retryWaits reports whether a retry's attempt is recorded and has not been
// launched yet.
func (f *fixture) retryWaits() bool {
	attempts, _ := f.runs.Attempts("run-1")
	for _, attempt := range attempts {
		if attempt.Retry > 0 && !attempt.RetryDecided && attempt.Reference == "" {
			return true
		}
	}
	return false
}

// recordedLog returns where the log artifact recorded for the task points.
func (f *fixture) recordedLog(t *testing.T, name string) string {
	t.Helper()
	for _, output := range f.tasks(t)[name].GetOutputs().GetArtifacts() {
		if output.GetArtifactKey() == executorLogsKey {
			require.Len(t, output.GetArtifacts(), 1)
			return output.GetArtifacts()[0].GetUri()
		}
	}
	t.Fatalf("task %q has no log recorded", name)
	return ""
}

// A retry can be given up before it is launched: the run is stopped while it
// waits, or its deadline passes. The task's log is then that of the attempt
// that ran, wherever the retry was when it was given up. A retry that was
// never launched has no log, and one recorded for it shows nothing.
func TestResume_ATaskWhoseRetryWasNotLaunchedKeepsTheLogOfTheAttemptThatRan(t *testing.T) {
	withBackoff := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1, policy: POLICY_ON_FAILURE, backoffDuration: 3600s, backoffMaxDuration: 7200s}", 1)
	decided := func(f *fixture) func() bool {
		return func() bool {
			attempts, _ := f.runs.Attempts("run-1")
			return len(attempts) == 1 && attempts[0].RetryDecided
		}
	}
	for name, giveUp := range map[string]func(t *testing.T, f *fixture){
		"the run is stopped during the retry's backoff": func(t *testing.T, f *fixture) {
			done := make(chan error, 1)
			go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
			require.Eventually(t, f.retryWaits, 10*time.Second, time.Millisecond)
			f.runs.cancelRequested.Store(true)
			require.NoError(t, within(t, done))
		},
		"the run is stopped while the retry waits for capacity": func(t *testing.T, f *fixture) {
			f.holdCapacityAtTheRetry(t)
			done := make(chan error, 1)
			go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
			require.Eventually(t, f.retryWaits, 10*time.Second, time.Millisecond)
			f.runs.cancelRequested.Store(true)
			require.NoError(t, within(t, done))
		},
		"the retry's deadline passed while the worker was down": func(t *testing.T, f *fixture) {
			f.holdCapacityAtTheRetry(t)
			f.executeUntil(t, f.retryWaits)
			f.setFirstSubmission(t, f.tasks(t)["produce"].GetTaskId(), time.Now().Add(-2*time.Minute))
			require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))
		},
		"the run is stopped while the failed attempt is cleaned up after a restart": func(t *testing.T, f *fixture) {
			f.executor.mutex.Lock()
			f.executor.cleanupErr = errors.New("the daemon is busy")
			f.executor.mutex.Unlock()
			f.executeUntil(t, decided(f))
			f.runs.cancelRequested.Store(true)
			require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))
			// The failed attempt, with the retry decided, is settled later.
			f.executor.mutex.Lock()
			f.executor.cleanupErr = nil
			f.executor.mutex.Unlock()
			released, err := f.coordinator.Settle(context.Background(), "run-1")
			require.NoError(t, err)
			require.Equal(t, 1, released)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var f *fixture
			if strings.Contains(name, "backoff") {
				f = newFixtureForJob(t, jobFromYAML(t, withBackoff), nil)
				f.failOnce()
			} else {
				f = newLaunchFixture(t)
			}

			giveUp(t, f)

			require.Equal(t, 1, f.executor.launches()["produce"], "the retry was launched")
			first := f.executor.submitted[0].Identity.AttemptID
			produce := f.tasks(t)["produce"]
			assert.Equal(t, apiv2.PipelineTask_FAILED, produce.GetState())
			logged := f.recordedLog(t, "produce")
			assert.True(t, strings.HasSuffix(logged, "/"+executorLogsKey), "the task's log is not the one of the attempt that ran: %s", logged)
			content, err := os.ReadFile(strings.TrimPrefix(logged, "file://"))
			require.NoError(t, err, "the task's log was never written")
			assert.Equal(t, "log of attempt "+first+"\n", string(content))
			assert.Equal(t, []string{string(content)}, f.retainedLogs(t), "the log of the attempt that ran was kept under another name too")
		})
	}
}

// A failed attempt is cleaned up before its retry replaces it, and what is
// left of a workload is the only record of how it ended. A worker that stops
// between the two must not leave the next one to take the cleaned-up
// workload for one that was lost, which a policy for failures does not retry.
func TestResume_ARetryThatWasDecidedIsMadeAlthoughItsAttemptWasNotRecorded(t *testing.T) {
	retrying := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1, policy: POLICY_ON_FAILURE}", 1)
	f := newFixtureForJob(t, jobFromYAML(t, retrying), nil)
	var calls atomic.Int32
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		if calls.Add(1) == 1 {
			return fails("the component exited with code 1")(request)
		}
		return succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})(request)
	}
	f.executor.behaviors["consume"] = succeedWith(nil)
	// The retry's attempt cannot be recorded, and the run is left as it is.
	f.runs.retryStartFailures = 1
	require.Error(t, f.coordinator.Execute(context.Background(), "run-1"))
	require.Equal(t, []string{"RUNNING"}, f.transitions())
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	require.Contains(t, f.executor.cleaned, inFlight[0])
	// Cleaning up removed the workload, as it removes a container.
	f.executor.mutex.Lock()
	delete(f.executor.requests, inFlight[0])
	f.executor.mutex.Unlock()

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))

	transitions := f.transitions()
	assert.Equal(t, "SUCCEEDED", transitions[len(transitions)-1])
	require.Equal(t, 2, f.executor.launches()["produce"], "the retry the policy allows was not made")
	assert.NotEqual(t, inFlight[0], f.executor.submitted[1].Identity.AttemptID, "a retry is a new attempt")
	assert.Empty(t, f.attemptsInFlight())
}

// The reference of a workload may never have been recorded, and the workload
// waited for all the same. When its task's retry is decided and the worker
// stops before the attempt is cleaned up, the worker that takes over looks
// for the workload by its attempt, as settling an attempt does, and releases
// what it left. Otherwise its container and staged files would be left with
// no record leading to them once the retry replaces the attempt.
func TestResume_ADecidedRetryReleasesTheAttemptBeforeItWhoseReferenceWasNotRecorded(t *testing.T) {
	f := newLaunchFixture(t)
	f.runs.referenceFailures = -1
	f.executor.cleanupErr = errors.New("the daemon is busy")
	f.executeUntil(t, func() bool {
		attempts, _ := f.runs.Attempts("run-1")
		return len(attempts) == 1 && attempts[0].RetryDecided
	})
	failed := f.executor.submitted[0].Identity.AttemptID
	require.Empty(t, f.runs.references, "the reference was recorded")
	require.Empty(t, f.executor.cleaned)
	f.runs.mutex.Lock()
	f.runs.referenceFailures = 0
	f.runs.mutex.Unlock()
	f.executor.mutex.Lock()
	f.executor.cleanupErr = nil
	f.executor.cannotLocate = true
	f.executor.mutex.Unlock()

	// While the executor cannot tell, the attempt is not replaced: the run
	// is left for a later start.
	restarted := f.restart(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.ErrorContains(t, restarted.Execute(ctx, "run-1"), "cannot be looked for")
	assert.Equal(t, map[string]int{"produce": 1}, f.executor.launches())
	attempts, err := f.runs.Attempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, failed, attempts[0].AttemptID)
	assert.True(t, attempts[0].RetryDecided)

	f.executor.mutex.Lock()
	f.executor.cannotLocate = false
	f.executor.mutex.Unlock()
	require.NoError(t, restarted.Execute(context.Background(), "run-1"))

	assert.Contains(t, f.executor.cleaned, failed, "what the failed attempt left was not released")
	assert.Equal(t, map[string]int{"produce": 2, "consume": 1}, f.executor.launches())
	transitions := f.transitions()
	assert.Equal(t, "SUCCEEDED", transitions[len(transitions)-1])
	assert.Empty(t, f.attemptsInFlight())
}

// The workload of such an attempt, once found, is the only thing that leads
// to what was staged for it. Its cleanup can remove it and then fail on the
// rest, as Docker's removes the container first. If the worker stops then,
// the next one finds no workload by the attempt. The reference that was found
// is therefore recorded before the cleanup, and the next worker releases
// what is left by it before it makes the retry.
func TestResume_ADecidedRetryRecordsTheReferenceItFoundBeforeItCleansUp(t *testing.T) {
	f := newLaunchFixture(t)
	f.runs.referenceFailures = -1
	f.executor.cleanupErr = errors.New("the daemon is busy")
	f.executeUntil(t, func() bool {
		attempts, _ := f.runs.Attempts("run-1")
		return len(attempts) == 1 && attempts[0].RetryDecided
	})
	failed := f.executor.submitted[0].Identity.AttemptID
	require.Empty(t, f.runs.references, "the reference was recorded")
	f.runs.mutex.Lock()
	f.runs.referenceFailures = 0
	f.runs.mutex.Unlock()
	f.executor.mutex.Lock()
	f.executor.cleanupRemovesWorkload = true
	f.executor.mutex.Unlock()

	// The next worker finds the workload, and stops after its cleanup
	// removed it and failed on the rest.
	f.coordinator = f.restart(t)
	f.executeUntil(t, func() bool {
		f.executor.mutex.Lock()
		defer f.executor.mutex.Unlock()
		return f.executor.removed[failed]
	})
	attempts, err := f.runs.Attempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, failed, attempts[0].AttemptID)
	assert.True(t, attempts[0].RetryDecided)
	assert.NotEmpty(t, attempts[0].Reference, "the reference of the workload that was found was not recorded")
	f.executor.mutex.Lock()
	f.executor.cleanupErr = nil
	f.executor.cleanupRemovesWorkload = false
	f.executor.mutex.Unlock()

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))
	assert.Contains(t, f.executor.cleaned, failed, "what was staged for the failed attempt was not released")
	assert.Equal(t, map[string]int{"produce": 2, "consume": 1}, f.executor.launches())
	transitions := f.transitions()
	assert.Equal(t, "SUCCEEDED", transitions[len(transitions)-1])
	assert.Empty(t, f.attemptsInFlight())
}

// An executor may keep the result of a workload that ended while no worker
// was watching. It is recorded as it is.
func TestResume_AResultKeptByTheExecutorIsRecordedWithoutRunningAnything(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	f.executor.mutex.Lock()
	f.executor.finishedUnwatched = map[string]runtime.TaskExecutionResult{
		inFlight[0]: {OutputParameters: map[string]*structpb.Value{"rows": structpb.NewNumberValue(9)}},
	}
	f.executor.waited = nil
	f.executor.mutex.Unlock()

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "RUNNING", "SUCCEEDED"}, f.transitions())
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran())
	assert.NotContains(t, f.executor.waited, inFlight[0], "the result was at hand; nothing was waited for")
	require.Len(t, f.executor.submitted, 2)
	assert.Equal(t, float64(9), f.executor.submitted[1].ExecutorInput.GetInputs().GetParameterValues()["rows"].GetNumberValue(), "the kept result is what the next task got")
	assert.Contains(t, f.executor.cleaned, inFlight[0])
}

// Finding the workload of an attempt can complete its launch: a container
// that was created and not started is started. That is not done for a run
// that was stopped meanwhile, or for one that is over and only being
// settled: the component would run after the stop was seen.
func TestResume_AStoppedRunsWorkloadIsLookedForNotResumed(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	// The run is stopped while no worker runs.
	f.runs.cancelRequested.Store(true)

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))

	assert.Equal(t, inFlight, f.executor.located, "the workload is looked for")
	assert.Empty(t, f.executor.recovered, "the launch of a stopped run's workload could be completed")
	assert.Equal(t, inFlight, f.executor.canceled)
	transitions := f.transitions()
	assert.True(t, strings.HasPrefix(transitions[len(transitions)-1], "CANCELED"), transitions)
}

// When the worker starts, the executor's backend may not answer yet: a
// daemon that is still coming up after a reboot. That says nothing about
// the workload. The task is not failed for it; the workload is looked for
// again until the backend answers.
func TestResume_ABackendThatIsNotUpYetIsAskedAgain(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	require.Len(t, f.attemptsInFlight(), 1)
	f.executor.mutex.Lock()
	f.executor.locateFailures = 2
	f.executor.mutex.Unlock()

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "RUNNING", "SUCCEEDED"}, f.transitions(), "the task was failed because the backend did not answer at once")
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran(), "nothing was submitted while the workload could not be looked for")
	assert.Len(t, f.executor.recovered, 3)
}

// A worker can stop between recording an attempt and launching it. The
// executor confirms that nothing runs, and the same attempt is launched.
func TestResume_LaunchesAnAttemptThatWasOnlyRecorded(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	// As if the worker had stopped just before the executor was called.
	f.executor.mutex.Lock()
	delete(f.executor.requests, inFlight[0])
	f.executor.submitted = nil
	f.executor.mutex.Unlock()
	f.runs.mutex.Lock()
	delete(f.runs.references, inFlight[0])
	f.runs.mutex.Unlock()

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "RUNNING", "SUCCEEDED"}, f.transitions())
	require.Len(t, f.executor.submitted, 2)
	assert.Equal(t, inFlight[0], f.executor.submitted[0].Identity.AttemptID, "the recorded attempt, not a new one")
	assert.Equal(t, float64(3), f.executor.submitted[1].ExecutorInput.GetInputs().GetParameterValues()["rows"].GetNumberValue())
}

// A stop request that arrives while no worker runs is honored by the next
// one: the workloads that were left running are stopped, not waited for.
func TestResume_AStoppedRunStopsWhatWasLeftRunning(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	f.runs.cancelRequested.Store(true)
	f.executor.hold = make(chan struct{})

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))
	transitions := f.transitions()
	assert.Contains(t, transitions[len(transitions)-1], "CANCELED")
	assert.Equal(t, inFlight, f.executor.canceled)
	assert.Equal(t, []string{"produce"}, f.executor.ran(), "nothing new starts in a stopped run")
	assert.Empty(t, f.attemptsInFlight())
}

// processExecutor is an executor without recovery, as subprocess is: it
// cannot wait for a workload another worker started.
type processExecutor struct {
	backend *fakeExecutor
	// known holds the attempts this instance launched itself.
	known map[string]bool
}

func (e *processExecutor) Type() string                               { return "process" }
func (e *processExecutor) Capabilities() runtime.ExecutorCapabilities { return fullCapabilities }
func (e *processExecutor) Capacity() runtime.ExecutorCapacity         { return e.backend.Capacity() }
func (e *processExecutor) CheckRequirements(context.Context) error    { return nil }
func (e *processExecutor) Start(context.Context) error                { return nil }
func (e *processExecutor) Shutdown(context.Context) error             { return nil }

func (e *processExecutor) Submit(ctx context.Context, request runtime.TaskExecutionRequest) (runtime.ExecutionReference, error) {
	e.known[request.Identity.AttemptID] = true
	return e.backend.Submit(ctx, request)
}

func (e *processExecutor) Wait(ctx context.Context, reference runtime.ExecutionReference) (runtime.TaskExecutionResult, error) {
	if !e.known[reference.Identity.AttemptID] {
		return runtime.TaskExecutionResult{}, &runtime.ExecutionError{Condition: runtime.ObservationError, Err: fmt.Errorf("the outcome of attempt %q is unknown", reference.Identity.AttemptID)}
	}
	return e.backend.Wait(ctx, reference)
}

func (e *processExecutor) Cancel(ctx context.Context, reference runtime.ExecutionReference) (runtime.CancellationResult, error) {
	return e.backend.Cancel(ctx, reference)
}

func (e *processExecutor) Logs(ctx context.Context, reference runtime.ExecutionReference) (runtime.ExecutionLogSource, error) {
	return e.backend.Logs(ctx, reference)
}

func (e *processExecutor) Cleanup(ctx context.Context, reference runtime.ExecutionReference) error {
	return e.backend.Cleanup(ctx, reference)
}

// Without recovery the task cannot be continued. What is left of its
// workload is ended and the task fails with the reason, rather than being
// run a second time behind the user's back.
func TestResume_WithoutRecoveryTheInterruptedTaskFailsAndIsNotReplayed(t *testing.T) {
	var first *processExecutor
	f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(executor *fakeExecutor, options *Options) {
		first = &processExecutor{backend: executor, known: map[string]bool{}}
		options.Executor = first
	})
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)

	// The restarted worker's executor did not launch the attempt.
	options := f.coordinator.options
	options.Executor = &processExecutor{backend: f.executor, known: map[string]bool{}}
	restarted, err := New(options)
	require.NoError(t, err)
	require.NoError(t, restarted.Execute(context.Background(), "run-1"))

	transitions := f.transitions()
	last := transitions[len(transitions)-1]
	assert.Contains(t, last, "FAILED")
	assert.Contains(t, last, "cannot continue a task another worker started")
	assert.Empty(t, f.executor.recovered, "an executor without recovery is not asked to recover")
	assert.Equal(t, inFlight, f.executor.canceled, "what is left of the workload is ended")
	assert.Equal(t, []string{"produce"}, f.executor.ran(), "the task is not run again")
	assert.Equal(t, apiv2.PipelineTask_FAILED, f.tasks(t)["produce"].GetState())
	assert.Empty(t, f.attemptsInFlight())
}

// A task whose attempt was never recorded cannot be picked up: its resolved
// inputs are gone with the worker. The run fails with that reason.
func TestResume_ATaskWithoutAnAttemptFailsTheRun(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.NoError(t, f.runs.FinishAttempt(f.tasks(t)["produce"].GetTaskId(), inFlight[0]))

	require.NoError(t, f.restart(t).Execute(context.Background(), "run-1"))
	transitions := f.transitions()
	assert.Contains(t, transitions[len(transitions)-1], "had been prepared but not started when the worker stopped")
	assert.Equal(t, []string{"produce"}, f.executor.ran())
	// The task that could not be continued is over too, with the reason.
	produce := f.tasks(t)["produce"]
	assert.Equal(t, apiv2.PipelineTask_FAILED, produce.GetState(), "the run was failed over a task that is still stored as running")
	assert.Contains(t, produce.GetStatusMetadata().GetMessage(), "had been prepared but not started")
	// The root is recorded as failed and stays that: its one task is still
	// stored as running at that moment, and working the root's state out
	// again from its tasks would make it succeeded.
	assert.Equal(t, apiv2.PipelineTask_FAILED, f.tasks(t)["ROOT"].GetState(), "the root DAG of a failed run was recorded as succeeded")
}

// The worker that takes over a run may not be able to continue it: the run's
// pipeline is no longer one its executor supports, or the run's workspace
// cannot be provided. The run is failed, and what an earlier execution left
// is released first, as at the end of any run. A workload left running would
// go on computing for a run that is over, uncounted against capacity, and
// keep the run from being deleted.
func TestResume_ARunThatCannotBeContinuedReleasesWhatItHoldsBeforeItFails(t *testing.T) {
	for name, test := range map[string]struct {
		change           func(f *fixture, options *Options)
		workspaceStopped bool
	}{
		"its pipeline is rejected": {
			change:           func(f *fixture, _ *Options) { f.executor.capabilities = &runtime.ExecutorCapabilities{} },
			workspaceStopped: true,
		},
		"its workspace cannot be provided": {
			change: func(_ *fixture, options *Options) { options.WorkspaceProvisioners = nil },
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, provisioner := newWorkspaceFixture(t, true)
			require.True(t, f.executeWithAStop(t, 1))
			inFlight := f.attemptsInFlight()
			require.Len(t, inFlight, 1)
			held := -1
			f.runs.onState = func(state apiv2.RuntimeState) {
				if state == apiv2.RuntimeState_FAILED {
					held = len(f.runs.attempts)
				}
			}

			options := f.coordinator.options
			test.change(f, &options)
			restarted, err := New(options)
			require.NoError(t, err)
			require.NoError(t, restarted.Execute(context.Background(), "run-1"))

			transitions := f.transitions()
			assert.True(t, strings.HasPrefix(transitions[len(transitions)-1], "FAILED"), transitions)
			assert.Zero(t, held, "the run was recorded as failed while it still held its workload")
			assert.Equal(t, inFlight, f.executor.canceled, "the workload was left running")
			assert.Equal(t, inFlight, f.executor.cleaned)
			assert.Empty(t, f.attemptsInFlight())
			assert.Equal(t, []string{"produce"}, f.executor.ran(), "something was launched for a run that cannot be continued")
			if test.workspaceStopped {
				assert.Equal(t, []string{`"run-1"`}, provisioner.cleaned)
				assert.Empty(t, f.runs.workspaceReference)
			} else {
				assert.NotEmpty(t, f.runs.workspaceReference, "a workspace that could not be cleaned up is kept for a later settlement")
			}
		})
	}
}

// The database can fail for a moment while the worker that takes over a run
// prepares its workspace. That says nothing about whether the run can be
// executed: the run is left as it is, its workloads running, and is tried
// again, as after any other error of the database.
func TestResume_AStoreErrorWhileTheWorkspaceIsPreparedLeavesTheRunToBeTriedAgain(t *testing.T) {
	f, provisioner := newWorkspaceFixture(t, true)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	f.runs.mutex.Lock()
	f.runs.workspaceFailures = 1
	f.runs.mutex.Unlock()

	restarted := f.restart(t)
	assert.Error(t, restarted.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "RUNNING"}, f.transitions(), "the run was given a final state over an error of the database")
	assert.Empty(t, f.executor.canceled, "a workload of the run was stopped")
	assert.Empty(t, f.executor.cleaned)
	assert.Equal(t, inFlight, f.attemptsInFlight())
	assert.Empty(t, provisioner.cleaned, "the workspace of the run was removed")
	assert.NotEmpty(t, f.runs.workspaceReference)

	require.NoError(t, restarted.Execute(context.Background(), "run-1"))
	transitions := f.transitions()
	assert.Equal(t, "SUCCEEDED", transitions[len(transitions)-1])
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran())
	assert.Empty(t, f.attemptsInFlight())
	assert.Equal(t, []string{`"run-1"`}, provisioner.cleaned)
}

// Settle releases what a run that is over still holds, and can be repeated
// until nothing is left.
// A workload can be gone while what was staged for it is still on disk: its
// container was removed and the removal of its files failed. Settling the
// attempt still hands it to the executor, which owns those files. Otherwise
// the attempt's record went and the files stayed for good.
func TestSettle_CleansUpAfterAWorkloadThatIsAlreadyGone(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	f.executor.mutex.Lock()
	delete(f.executor.requests, inFlight[0])
	f.executor.cleanupErr = errors.New("device busy")
	f.executor.mutex.Unlock()

	released, err := f.coordinator.Settle(ctx, "run-1")
	require.ErrorContains(t, err, "device busy")
	assert.Zero(t, released)
	assert.Equal(t, inFlight, f.attemptsInFlight(), "the attempt is kept for the next pass")
	assert.Empty(t, f.executor.canceled, "there is no workload to stop")

	f.executor.mutex.Lock()
	f.executor.cleanupErr = nil
	f.executor.mutex.Unlock()
	released, err = f.coordinator.Settle(ctx, "run-1")
	require.NoError(t, err)
	assert.Equal(t, 1, released)
	assert.Equal(t, inFlight, f.executor.cleaned)
	assert.Empty(t, f.attemptsInFlight())
}

// A worker can stop between the creation of a workload and its start, before
// any reference to it is recorded. Settling finds the workload by the
// attempt's identity and removes it without its having run. What was staged
// for it is still the executor's to remove, in this pass or, if this pass
// does not get that far, in the next, when the workload itself is gone.
func TestSettle_CleansUpAfterAWorkloadThatWasCreatedAndNeverStarted(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	f.runs.mutex.Lock()
	delete(f.runs.references, inFlight[0])
	f.runs.mutex.Unlock()
	f.executor.mutex.Lock()
	f.executor.createdOnly = map[string]bool{inFlight[0]: true}
	f.executor.cleanupFailures = 1
	f.executor.mutex.Unlock()

	// The workload is removed, and the cleanup fails this once.
	released, err := f.coordinator.Settle(ctx, "run-1")
	require.ErrorContains(t, err, "the daemon is busy", "a workload that never ran has no log to wait for")
	assert.Zero(t, released)
	assert.Equal(t, inFlight, f.executor.canceled)
	assert.Equal(t, inFlight, f.attemptsInFlight(), "the attempt is kept for the next pass")

	released, err = f.coordinator.Settle(ctx, "run-1")
	require.NoError(t, err)
	assert.Equal(t, 1, released)
	assert.Equal(t, inFlight, f.executor.cleaned, "what was staged for the workload was left behind with no attempt to lead to it")
	assert.Empty(t, f.attemptsInFlight())
}

func TestSettle_ReleasesWhatAFinishedRunStillHolds(t *testing.T) {
	ctx := context.Background()
	f, provisioner := newWorkspaceFixture(t, true)
	// A run whose worker stopped, leaving an attempt in flight and a
	// workspace. Say it was failed without either being released.
	require.True(t, f.executeWithAStop(t, 1))
	inFlight := f.attemptsInFlight()
	require.Len(t, inFlight, 1)
	require.NotEmpty(t, f.runs.workspaceReference)

	// The workspace cannot be deleted yet: the attempt is released, the
	// workspace kept, and the problem reported.
	provisioner.cleanupErr = errors.New("device busy")
	released, err := f.coordinator.Settle(ctx, "run-1")
	require.ErrorContains(t, err, "workspace: device busy")
	assert.Equal(t, 1, released)
	assert.Equal(t, inFlight, f.executor.canceled, "the workload is stopped")
	assert.Equal(t, inFlight, f.executor.cleaned)
	assert.Empty(t, f.attemptsInFlight())
	assert.NotEmpty(t, f.runs.workspaceReference)

	provisioner.cleanupErr = nil
	released, err = f.coordinator.Settle(ctx, "run-1")
	require.NoError(t, err)
	assert.Zero(t, released)
	assert.Empty(t, f.runs.workspaceReference)
	assert.Equal(t, []string{`"run-1"`}, provisioner.cleaned)

	// The run's tasks are history and are not touched.
	assert.Equal(t, apiv2.PipelineTask_RUNNING, f.tasks(t)["produce"].GetState())
}
