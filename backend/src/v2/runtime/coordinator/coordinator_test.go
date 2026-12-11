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
	"io"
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
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"sigs.k8s.io/yaml"
)

// twoStepPipeline passes a parameter from one container task to another.
const twoStepPipeline = `
components:
  comp-produce:
    executorLabel: exec-produce
    outputDefinitions:
      parameters:
        rows: {parameterType: NUMBER_INTEGER}
  comp-consume:
    executorLabel: exec-consume
    inputDefinitions:
      parameters:
        rows: {parameterType: NUMBER_INTEGER}
deploymentSpec:
  executors:
    exec-produce:
      container: {image: produce, command: [produce]}
    exec-consume:
      container: {image: consume, command: [consume, "{{$.inputs.parameters['rows']}}"]}
pipelineInfo: {name: two-step}
root:
  dag:
    tasks:
      consume:
        componentRef: {name: comp-consume}
        dependentTasks: [produce]
        inputs:
          parameters:
            rows:
              taskOutputParameter: {outputParameterKey: rows, producerTask: produce}
        taskInfo: {name: consume}
      produce:
        componentRef: {name: comp-produce}
        taskInfo: {name: produce}
schemaVersion: 2.1.0
sdkVersion: kfp-2.14.6
`

func jobFromYAML(t *testing.T, pipeline string) *pipelinespec.PipelineJob {
	t.Helper()
	encoded, err := yaml.YAMLToJSON([]byte(pipeline))
	require.NoError(t, err)
	spec := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(encoded, spec))
	return &pipelinespec.PipelineJob{DisplayName: "run", PipelineSpec: spec, RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{}}
}

// serialAPI makes the mock API usable by tasks that run concurrently, and
// adds the run's namespace, which the mock drops. The mock stores and returns
// the caller's objects; a real API client exchanges copies, so this does too.
type serialAPI struct {
	mutex sync.Mutex
	mock  *kfpapi.MockAPI
	// unreachable, when set, fails every change of a task, as an API server
	// or a database that cannot be reached does.
	unreachable atomic.Bool
	// failingUpdates is how many more changes of a task fail, for an outage
	// that passes by itself.
	failingUpdates atomic.Int32
}

var errUnreachable = errors.New("the API server cannot be reached")

func (a *serialAPI) GetRun(ctx context.Context, request *apiv2.GetRunRequest) (*apiv2.Run, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	run, err := isolated(a.mock.GetRun(ctx, request))
	if run != nil {
		run.Namespace = "local"
	}
	return run, err
}

func (a *serialAPI) ListRuns(ctx context.Context, request *apiv2.ListRunsRequest) (*apiv2.ListRunsResponse, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.ListRuns(ctx, isolate(request)))
}

func (a *serialAPI) CreateTask(ctx context.Context, request *apiv2.CreateTaskRequest) (*apiv2.PipelineTask, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.CreateTask(ctx, isolate(request)))
}

func (a *serialAPI) UpdateTask(ctx context.Context, request *apiv2.UpdateTaskRequest) (*apiv2.PipelineTask, error) {
	if a.unreachable.Load() || a.failingUpdates.Add(-1) >= 0 {
		return nil, errUnreachable
	}
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.UpdateTask(ctx, isolate(request)))
}

func (a *serialAPI) UpdateTasksBulk(ctx context.Context, request *apiv2.UpdateTasksBulkRequest) (*apiv2.UpdateTasksBulkResponse, error) {
	if a.unreachable.Load() || a.failingUpdates.Add(-1) >= 0 {
		return nil, errUnreachable
	}
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.UpdateTasksBulk(ctx, isolate(request)))
}

func (a *serialAPI) GetTask(ctx context.Context, request *apiv2.GetTaskRequest) (*apiv2.PipelineTask, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.GetTask(ctx, isolate(request)))
}

func (a *serialAPI) ListTasks(ctx context.Context, request *apiv2.ListTasksRequest) (*apiv2.ListTasksResponse, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.ListTasks(ctx, isolate(request)))
}

func (a *serialAPI) FindCachedTask(ctx context.Context, request *apiv2.FindCachedTaskRequest) (*apiv2.FindCachedTaskResponse, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.FindCachedTask(ctx, isolate(request)))
}

func (a *serialAPI) CreateArtifact(ctx context.Context, request *apiv2.CreateArtifactRequest) (*apiv2.Artifact, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.CreateArtifact(ctx, isolate(request)))
}

func (a *serialAPI) CreateArtifactsBulk(ctx context.Context, request *apiv2.CreateArtifactsBulkRequest) (*apiv2.CreateArtifactsBulkResponse, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.CreateArtifactsBulk(ctx, isolate(request)))
}

func (a *serialAPI) ListArtifactsByURI(ctx context.Context, uri, namespace string) ([]*apiv2.Artifact, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	artifacts, err := a.mock.ListArtifactsByURI(ctx, uri, namespace)
	copies := make([]*apiv2.Artifact, len(artifacts))
	for index, artifact := range artifacts {
		copies[index] = isolate(artifact)
	}
	return copies, err
}

func (a *serialAPI) ListArtifactTasks(ctx context.Context, request *apiv2.ListArtifactTasksRequest) (*apiv2.ListArtifactTasksResponse, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.ListArtifactTasks(ctx, isolate(request)))
}

func (a *serialAPI) CreateArtifactTask(ctx context.Context, request *apiv2.CreateArtifactTaskRequest) (*apiv2.ArtifactTask, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.CreateArtifactTask(ctx, isolate(request)))
}

func (a *serialAPI) CreateArtifactTasks(ctx context.Context, request *apiv2.CreateArtifactTasksBulkRequest) (*apiv2.CreateArtifactTasksBulkResponse, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.CreateArtifactTasks(ctx, isolate(request)))
}

func (a *serialAPI) GetPipelineVersion(ctx context.Context, request *apiv2.GetPipelineVersionRequest) (*apiv2.PipelineVersion, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.GetPipelineVersion(ctx, isolate(request)))
}

func (a *serialAPI) FetchPipelineSpecFromRun(ctx context.Context, run *apiv2.Run) (*structpb.Struct, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return isolated(a.mock.FetchPipelineSpecFromRun(ctx, isolate(run)))
}

func (a *serialAPI) UpdateStatuses(ctx context.Context, run *apiv2.Run, pipelineSpec *structpb.Struct, currentTask *apiv2.PipelineTask) error {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return a.mock.UpdateStatuses(ctx, isolate(run), pipelineSpec, isolate(currentTask))
}

// isolate returns a copy of a message, so that the caller and the mock never
// share one.
func isolate[M proto.Message](message M) M {
	if any(message) == nil || !message.ProtoReflect().IsValid() {
		return message
	}
	return proto.Clone(message).(M)
}

// isolated copies a call's response.
func isolated[M proto.Message](message M, err error) (M, error) {
	return isolate(message), err
}

// fakeRuns is an in-memory RunStore.
type fakeRuns struct {
	cancelRequested atomic.Bool
	// onState, when set, is called as each state of the run is recorded,
	// with mutex held.
	onState     func(state apiv2.RuntimeState)
	mutex       sync.Mutex
	job         *pipelinespec.PipelineJob
	claimedBy   string
	transitions []string
	attempts    map[string]string
	references  map[string]string
	// started holds the attempts in flight by task ID, as a database would.
	started map[string]Attempt
	// workspaceProvisioner is what the run's pipeline requested a workspace
	// from, and workspaceReference what that provisioner returned.
	workspaceProvisioner string
	workspaceReference   string
	// workspaceFailures is how many more recordings of the workspace's
	// reference fail.
	workspaceFailures int
	// referenceFailures is how many more recordings of an attempt's
	// reference fail; negative means all of them.
	referenceFailures int
	// retryStartFailures is how many more recordings of a retry's attempt
	// fail.
	retryStartFailures int
	// firstSubmissions lists the tasks whose first submission was written.
	firstSubmissions []string
	// onDecideRetry, when set, is called once a retry is recorded, without
	// mutex held.
	onDecideRetry func()
}

func (r *fakeRuns) Workspace(string) (string, string, error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.workspaceProvisioner, r.workspaceReference, nil
}

func (r *fakeRuns) SetWorkspaceReference(_, reference string) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.workspaceFailures > 0 {
		r.workspaceFailures--
		return errors.New("the database is busy")
	}
	r.workspaceReference = reference
	return nil
}

func (r *fakeRuns) PipelineJob(context.Context, string) (*pipelinespec.PipelineJob, error) {
	return r.job, nil
}

func (r *fakeRuns) SetRunState(_ context.Context, _ string, state apiv2.RuntimeState, message string) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	transition := state.String()
	if message != "" {
		transition += ": " + message
	}
	r.transitions = append(r.transitions, transition)
	if r.onState != nil {
		r.onState(state)
	}
	return nil
}

func (r *fakeRuns) CancelRequested(context.Context, string) (bool, error) {
	return r.cancelRequested.Load(), nil
}

func (r *fakeRuns) ClaimRun(_, executorType string) (string, error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.claimedBy == "" {
		r.claimedBy = executorType
	}
	return r.claimedBy, nil
}

func (r *fakeRuns) StartAttempt(_, taskID, attemptID string, retry int, request string, notBefore time.Time) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if retry > 0 && r.retryStartFailures > 0 {
		r.retryStartFailures--
		return errors.New("the database is busy")
	}
	r.attempts[taskID] = attemptID
	if r.started == nil {
		r.started = map[string]Attempt{}
	}
	// The task's row is kept, and with it when it was first submitted.
	r.started[taskID] = Attempt{
		TaskID: taskID, AttemptID: attemptID, Retry: retry, Request: request, NotBefore: notBefore,
		FirstSubmitted: r.started[taskID].FirstSubmitted,
	}
	return nil
}

func (r *fakeRuns) SetFirstSubmission(taskID, attemptID string, submittedAt time.Time) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.firstSubmissions = append(r.firstSubmissions, taskID)
	attempt, found := r.started[taskID]
	if found && attempt.AttemptID == attemptID && attempt.FirstSubmitted.IsZero() {
		attempt.FirstSubmitted = submittedAt
		r.started[taskID] = attempt
	}
	return nil
}

// setFirstSubmission changes when the run's task was first submitted, as if
// that had been at another time.
func (f *fixture) setFirstSubmission(t *testing.T, taskID string, submittedAt time.Time) {
	t.Helper()
	f.runs.mutex.Lock()
	defer f.runs.mutex.Unlock()
	attempt, found := f.runs.started[taskID]
	require.True(t, found, "the task has no attempt")
	attempt.FirstSubmitted = submittedAt
	f.runs.started[taskID] = attempt
}

func (r *fakeRuns) DecideRetry(taskID, attemptID string, retry int, notBefore time.Time) error {
	r.mutex.Lock()
	if r.attempts[taskID] != attemptID {
		r.mutex.Unlock()
		return errors.New("stale attempt")
	}
	attempt := r.started[taskID]
	attempt.Retry, attempt.NotBefore, attempt.RetryDecided = retry, notBefore, true
	r.started[taskID] = attempt
	decided := r.onDecideRetry
	r.mutex.Unlock()
	if decided != nil {
		decided()
	}
	return nil
}

// Attempts returns the attempts that were started and not finished.
func (r *fakeRuns) Attempts(string) ([]Attempt, error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	attempts := make([]Attempt, 0, len(r.started))
	for _, attempt := range r.started {
		attempt.Reference = r.references[attempt.AttemptID]
		attempts = append(attempts, attempt)
	}
	return attempts, nil
}

func (r *fakeRuns) SetAttemptReference(taskID, attemptID, reference string) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.attempts[taskID] != attemptID {
		return errors.New("stale attempt")
	}
	if r.referenceFailures != 0 {
		if r.referenceFailures > 0 {
			r.referenceFailures--
		}
		return errors.New("the database is busy")
	}
	r.references[attemptID] = reference
	return nil
}

func (r *fakeRuns) FinishAttempt(taskID, attemptID string) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.attempts[taskID] == attemptID {
		delete(r.started, taskID)
		delete(r.attempts, taskID)
	}
	return nil
}

// behavior decides how an attempt ends.
type behavior func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error)

// fakeExecutor completes each attempt with the behavior registered for its
// component: the Python function a lightweight component runs, or else its
// container image. Without one, the attempt succeeds with a value of the
// declared type for every output parameter.
type fakeExecutor struct {
	mutex     sync.Mutex
	behaviors map[string]behavior
	submitted []runtime.TaskExecutionRequest
	requests  map[string]runtime.TaskExecutionRequest
	cleaned   []string
	canceled  []string
	capacity  *int
	active    int
	maxActive int
	// hold, when set, keeps every attempt running until it is closed or the
	// wait is canceled.
	hold chan struct{}
	// capabilities, when set, replaces fullCapabilities.
	capabilities *runtime.ExecutorCapabilities
	// recovered lists the attempts the coordinator asked to locate, and
	// completed those whose workload ran to its end, once per completion.
	recovered []string
	completed []string
	// beforeWait, when set, is called as each wait begins.
	beforeWait func(request runtime.TaskExecutionRequest)
	// cleanupErr, when set, fails every cleanup.
	cleanupErr error
	// cleanupRemovesWorkload makes a cleanup that fails remove the workload
	// first, as Docker's removes the container before what was staged for
	// it.
	cleanupRemovesWorkload bool
	// finishedUnwatched holds, by attempt, the result of a workload that
	// ended while no worker was watching, as an executor that keeps results
	// reports it.
	finishedUnwatched map[string]runtime.TaskExecutionResult
	// waited lists the attempts whose result was waited for.
	waited []string
	// logFailures is how many more requests for a log fail; negative means
	// all of them.
	logFailures int
	// answersLost names the components whose workload is launched without
	// the submission saying so, as when the backend's answer is lost.
	answersLost map[string]bool
	// cannotLocate makes every search for a workload end without an answer.
	cannotLocate bool
	// located lists the attempts that were looked for without being
	// resumed; recovered lists those whose launch could be completed.
	located []string
	// cleanupFailures and locateFailures are how many more cleanups and
	// searches for a workload fail before they work again.
	cleanupFailures int
	locateFailures  int
	// createdOnly names the attempts whose workload was created and not
	// started. Canceling one removes it, as Docker's executor does, and
	// nothing of it is left to read a log from.
	createdOnly map[string]bool
	removed     map[string]bool
	// cancelUnconfirmed makes every cancellation end without confirmation
	// that the workload stopped.
	cancelUnconfirmed bool
	// kind is the executor's type, "fake" when empty.
	kind string
	// environment is what the executor's tasks run in beyond its type, such
	// as the version of the host's Python; see ExecutionEnvironment.
	environment string
	// pulling names the components whose submission takes until it is
	// given up, and pullsBegun counts those that began.
	pulling    map[string]bool
	pullsBegun int
}

// fullCapabilities are those of an executor that runs containers, enforces
// their limits and can use a workspace, as Docker does.
var fullCapabilities = runtime.ExecutorCapabilities{
	SupportsContainers:             true,
	SupportsResourceLimits:         true,
	SupportedWorkspaceProvisioners: []string{"fake-directory"},
}

func (e *fakeExecutor) Type() string {
	if e.kind != "" {
		return e.kind
	}
	return "fake"
}
func (e *fakeExecutor) ExecutionEnvironment() string { return e.environment }
func (e *fakeExecutor) Capabilities() runtime.ExecutorCapabilities {
	if e.capabilities != nil {
		return *e.capabilities
	}
	return fullCapabilities
}
func (e *fakeExecutor) Capacity() runtime.ExecutorCapacity {
	return runtime.ExecutorCapacity{MaxActiveTasks: e.capacity}
}
func (e *fakeExecutor) CheckRequirements(context.Context) error { return nil }
func (e *fakeExecutor) Start(context.Context) error             { return nil }
func (e *fakeExecutor) Shutdown(context.Context) error          { return nil }

// componentOf names what a request runs.
func componentOf(request runtime.TaskExecutionRequest) string {
	arguments := append(append([]string{}, request.Container.GetCommand()...), request.Container.GetArgs()...)
	for index, argument := range arguments {
		if argument == "--function_to_execute" && index+1 < len(arguments) {
			return arguments[index+1]
		}
	}
	return request.Container.GetImage()
}

func (e *fakeExecutor) Submit(ctx context.Context, request runtime.TaskExecutionRequest) (runtime.ExecutionReference, error) {
	if err := request.Validate(); err != nil {
		return runtime.ExecutionReference{}, err
	}
	if e.pulling[componentOf(request)] {
		// As Docker's executor while an image is pulled: nothing exists
		// yet, and nothing will if the submission is given up.
		e.mutex.Lock()
		e.pullsBegun++
		e.mutex.Unlock()
		<-ctx.Done()
		return runtime.ExecutionReference{}, &runtime.ExecutionError{Condition: runtime.RetryableInfrastructureFailure, Err: errors.New("the image pull was interrupted")}
	}
	e.mutex.Lock()
	defer e.mutex.Unlock()
	reference := runtime.ExecutionReference{Executor: "fake", Version: 1, Identity: request.Identity}
	if _, launched := e.requests[request.Identity.AttemptID]; launched {
		// Idempotent per attempt, as the contract requires.
		return reference, nil
	}
	e.submitted = append(e.submitted, request)
	e.requests[request.Identity.AttemptID] = request
	e.active++
	if e.active > e.maxActive {
		e.maxActive = e.active
	}
	if e.answersLost[componentOf(request)] {
		// The workload was launched, and the caller is not told.
		return runtime.ExecutionReference{}, &runtime.ExecutionError{Condition: runtime.UncertainSubmission, Err: errors.New("the daemon's answer was lost")}
	}
	return reference, nil
}

// Locate finds an attempt's workload without completing its launch.
func (e *fakeExecutor) Locate(ctx context.Context, identity runtime.TaskAttemptIdentity, reference *runtime.ExecutionReference) (runtime.RecoveryResult, error) {
	e.mutex.Lock()
	e.located = append(e.located, identity.AttemptID)
	e.mutex.Unlock()
	result, err := e.Recover(ctx, identity, reference)
	e.mutex.Lock()
	// The search above is counted as a Locate, not as a Recover.
	e.recovered = e.recovered[:len(e.recovered)-1]
	e.mutex.Unlock()
	return result, err
}

// Recover finds an attempt's workload the way Docker does: by identity,
// whether or not a reference was recorded.
func (e *fakeExecutor) Recover(_ context.Context, identity runtime.TaskAttemptIdentity, _ *runtime.ExecutionReference) (runtime.RecoveryResult, error) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	e.recovered = append(e.recovered, identity.AttemptID)
	if e.cannotLocate {
		return runtime.RecoveryResult{State: runtime.RecoveryUnknown}, nil
	}
	if e.locateFailures > 0 {
		e.locateFailures--
		return runtime.RecoveryResult{State: runtime.RecoveryUnknown}, &runtime.ExecutionError{Condition: runtime.ObservationError, Err: errors.New("the daemon is not up yet")}
	}
	if result, finished := e.finishedUnwatched[identity.AttemptID]; finished {
		return runtime.RecoveryResult{
			State: runtime.RecoveryCompleted, Result: &result,
			Reference: &runtime.ExecutionReference{Executor: "fake", Version: 1, Identity: identity},
		}, nil
	}
	if _, launched := e.requests[identity.AttemptID]; !launched {
		return runtime.RecoveryResult{State: runtime.RecoveryStopped}, nil
	}
	return runtime.RecoveryResult{State: runtime.RecoveryRunning, Reference: &runtime.ExecutionReference{Executor: "fake", Version: 1, Identity: identity}}, nil
}

// defaultOutputs returns a value of the declared type for each output
// parameter, and the declared output artifacts as they are.
func defaultOutputs(request runtime.TaskExecutionRequest) runtime.TaskExecutionResult {
	result := runtime.TaskExecutionResult{OutputParameters: map[string]*structpb.Value{}, OutputArtifacts: map[string]*pipelinespec.ArtifactList{}}
	for name, parameterType := range request.OutputParameterTypes {
		switch parameterType {
		case pipelinespec.ParameterType_NUMBER_INTEGER, pipelinespec.ParameterType_NUMBER_DOUBLE:
			result.OutputParameters[name] = structpb.NewNumberValue(1)
		case pipelinespec.ParameterType_BOOLEAN:
			result.OutputParameters[name] = structpb.NewBoolValue(true)
		case pipelinespec.ParameterType_LIST:
			result.OutputParameters[name] = structpb.NewListValue(&structpb.ListValue{})
		case pipelinespec.ParameterType_STRUCT:
			result.OutputParameters[name] = structpb.NewStructValue(&structpb.Struct{})
		default:
			result.OutputParameters[name] = structpb.NewStringValue("value")
		}
	}
	for name, artifacts := range request.ExecutorInput.GetOutputs().GetArtifacts() {
		result.OutputArtifacts[name] = artifacts
	}
	return result
}

func (e *fakeExecutor) Wait(ctx context.Context, reference runtime.ExecutionReference) (runtime.TaskExecutionResult, error) {
	e.mutex.Lock()
	request := e.requests[reference.Identity.AttemptID]
	decide := e.behaviors[componentOf(request)]
	hold := e.hold
	e.waited = append(e.waited, reference.Identity.AttemptID)
	e.mutex.Unlock()
	defer func() {
		e.mutex.Lock()
		e.active--
		e.mutex.Unlock()
	}()
	if e.beforeWait != nil {
		e.beforeWait(request)
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return runtime.TaskExecutionResult{}, &runtime.ExecutionError{Condition: runtime.ObservationError, Err: ctx.Err()}
		}
	}
	if ctx.Err() != nil {
		// Observation stopped; the workload goes on.
		return runtime.TaskExecutionResult{}, &runtime.ExecutionError{Condition: runtime.ObservationError, Err: ctx.Err()}
	}
	e.mutex.Lock()
	e.completed = append(e.completed, reference.Identity.AttemptID)
	e.mutex.Unlock()
	if decide == nil {
		return defaultOutputs(request), nil
	}
	return decide(request)
}

func (e *fakeExecutor) Cancel(_ context.Context, reference runtime.ExecutionReference) (runtime.CancellationResult, error) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	e.canceled = append(e.canceled, reference.Identity.AttemptID)
	if e.cancelUnconfirmed {
		return runtime.CancellationResult{State: runtime.TerminationUnknown}, nil
	}
	if e.createdOnly[reference.Identity.AttemptID] {
		delete(e.requests, reference.Identity.AttemptID)
		if e.removed == nil {
			e.removed = map[string]bool{}
		}
		e.removed[reference.Identity.AttemptID] = true
		return runtime.CancellationResult{State: runtime.TerminationConfirmed, NeverRan: true}, nil
	}
	return runtime.CancellationResult{State: runtime.TerminationConfirmed}, nil
}

type fakeLog struct{ identity runtime.TaskAttemptIdentity }

func (l fakeLog) Identity() runtime.TaskAttemptIdentity { return l.identity }
func (l fakeLog) Stream(_ context.Context, _ bool, destination io.Writer) error {
	_, err := fmt.Fprintf(destination, "log of attempt %s\n", l.identity.AttemptID)
	return err
}

func (e *fakeExecutor) Logs(_ context.Context, reference runtime.ExecutionReference) (runtime.ExecutionLogSource, error) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if e.logFailures != 0 {
		if e.logFailures > 0 {
			e.logFailures--
		}
		return nil, errors.New("the log cannot be read right now")
	}
	if e.removed[reference.Identity.AttemptID] {
		return nil, errors.New("no such container")
	}
	return fakeLog{identity: reference.Identity}, nil
}

func (e *fakeExecutor) Cleanup(_ context.Context, reference runtime.ExecutionReference) error {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if e.cleanupErr != nil {
		if e.cleanupRemovesWorkload {
			delete(e.requests, reference.Identity.AttemptID)
			if e.removed == nil {
				e.removed = map[string]bool{}
			}
			e.removed[reference.Identity.AttemptID] = true
		}
		return e.cleanupErr
	}
	if e.cleanupFailures > 0 {
		e.cleanupFailures--
		return errors.New("the daemon is busy")
	}
	e.cleaned = append(e.cleaned, reference.Identity.AttemptID)
	return nil
}

// ran returns the components submitted so far, in submission order.
func (e *fakeExecutor) ran() []string {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	names := make([]string, 0, len(e.submitted))
	for _, request := range e.submitted {
		names = append(names, componentOf(request))
	}
	return names
}

func succeedWith(parameters map[string]*structpb.Value) behavior {
	return func(runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		return runtime.TaskExecutionResult{OutputParameters: parameters}, nil
	}
}

// fixture wires a Coordinator to in-memory collaborators and a local
// artifact root.
type fixture struct {
	coordinator  *Coordinator
	api          *serialAPI
	runs         *fakeRuns
	executor     *fakeExecutor
	artifactRoot string
}

func newFixture(t *testing.T, pipeline string) *fixture {
	t.Helper()
	f := newFixtureForJob(t, jobFromYAML(t, pipeline), nil)
	f.executor.behaviors["produce"] = succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})
	f.executor.behaviors["consume"] = succeedWith(nil)
	return f
}

// newFixtureForJob wires a Coordinator for the job. configure may adjust the
// executor before the coordinator reads its capacity, and the options.
func newFixtureForJob(t *testing.T, job *pipelinespec.PipelineJob, configure func(*fakeExecutor, *Options)) *fixture {
	t.Helper()
	artifactRoot, err := objectstore.SetLocalRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
	})
	api := kfpapi.NewMockAPI()
	api.AddRun(&apiv2.Run{RunId: "run-1", DisplayName: "run", PipelineSource: &apiv2.Run_PipelineSpec{PipelineSpec: job.GetPipelineSpec()}})

	f := &fixture{
		api:          &serialAPI{mock: api},
		runs:         &fakeRuns{job: job, attempts: map[string]string{}, references: map[string]string{}},
		artifactRoot: artifactRoot,
		executor:     &fakeExecutor{requests: map[string]runtime.TaskExecutionRequest{}, behaviors: map[string]behavior{}},
	}
	options := Options{
		API:                 f.api,
		Runs:                f.runs,
		Executor:            f.executor,
		DefaultPipelineRoot: "file://" + filepath.ToSlash(artifactRoot),
		CacheDisabled:       true,
		CancelPollInterval:  5 * time.Millisecond,
		// Retries wait a thousandth of what the pipeline asks for.
		RetryBackoffScale: 0.001,
		ReconcileInterval: time.Millisecond,
	}
	if configure != nil {
		configure(f.executor, &options)
	}
	f.coordinator, err = New(options)
	require.NoError(t, err)
	return f
}

// tasks returns the run's recorded tasks by name.
func (f *fixture) tasks(t *testing.T) map[string]*apiv2.PipelineTask {
	t.Helper()
	response, err := f.api.ListTasks(context.Background(), &apiv2.ListTasksRequest{RunId: "run-1"})
	require.NoError(t, err)
	byName := map[string]*apiv2.PipelineTask{}
	for _, task := range response.GetTasks() {
		byName[task.GetName()] = task
	}
	return byName
}

func TestExecute_RunsTasksInDependencyOrderAndRecordsThem(t *testing.T) {
	f := newFixture(t, twoStepPipeline)

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions)
	assert.Equal(t, "fake", f.runs.claimedBy)

	// "consume" sorts first by name but depends on "produce".
	require.Len(t, f.executor.submitted, 2)
	produce, consume := f.executor.submitted[0], f.executor.submitted[1]
	assert.Equal(t, "produce", produce.Container.GetImage())
	assert.Equal(t, "consume", consume.Container.GetImage())
	// The consumer's input was resolved from what the producer's result
	// recorded, through the task API.
	assert.Equal(t, float64(3), consume.ExecutorInput.GetInputs().GetParameterValues()["rows"].GetNumberValue())
	assert.Equal(t, pipelinespec.ParameterType_NUMBER_INTEGER, produce.OutputParameterTypes["rows"])

	tasks := f.tasks(t)
	for _, name := range []string{"ROOT", "produce", "consume"} {
		require.Contains(t, tasks, name)
		assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, tasks[name].GetState(), name)
	}
	require.Len(t, tasks["produce"].GetOutputs().GetParameters(), 1)
	assert.Equal(t, float64(3), tasks["produce"].GetOutputs().GetParameters()[0].GetValue().GetNumberValue())

	// Nothing is left to recover, and each attempt's resources were released.
	assert.Empty(t, f.runs.attempts)
	assert.Len(t, f.runs.references, 2)
	assert.ElementsMatch(t, []string{produce.Identity.AttemptID, consume.Identity.AttemptID}, f.executor.cleaned)
}

func TestExecute_RetainsEachTaskLogWithoutShowingItToTheComponent(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	for _, request := range f.executor.submitted {
		assert.NotContains(t, request.ExecutorInput.GetOutputs().GetArtifacts(), executorLogsKey,
			"the log is not an output the component produces")
	}

	var retained []string
	require.NoError(t, filepath.Walk(f.artifactRoot, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			retained = append(retained, path)
		}
		return err
	}))
	require.Len(t, retained, 2)
	for _, path := range retained {
		assert.Equal(t, executorLogsKey, filepath.Base(path))
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		// Each log is the one its own attempt produced.
		attemptIDs := []string{}
		for _, request := range f.executor.submitted {
			attemptIDs = append(attemptIDs, "log of attempt "+request.Identity.AttemptID+"\n")
		}
		assert.Contains(t, attemptIDs, string(content))
		artifacts, err := f.api.ListArtifactsByURI(context.Background(), "file://"+filepath.ToSlash(path), "local")
		require.NoError(t, err)
		assert.Len(t, artifacts, 1, "the retained log is linked to its task")
	}
}

func TestExecute_FailedTaskFailsTheRunAndStopsLaterTasks(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.behaviors["produce"] = func(runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		return runtime.TaskExecutionResult{Failure: &runtime.TaskFailure{Condition: runtime.UserWorkloadFailure, Message: "the component exited with code 7"}}, nil
	}

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	require.Len(t, f.runs.transitions, 2)
	assert.Equal(t, "RUNNING", f.runs.transitions[0])
	assert.Equal(t, `FAILED: task "produce" failed: the component exited with code 7`, f.runs.transitions[1])
	require.Len(t, f.executor.submitted, 1, "the consumer must not start")

	tasks := f.tasks(t)
	assert.Equal(t, apiv2.PipelineTask_FAILED, tasks["produce"].GetState())
	assert.Contains(t, tasks["produce"].GetStatusMetadata().GetMessage(), "exited with code 7")
	assert.NotContains(t, tasks, "consume")
	assert.Empty(t, f.runs.attempts)
	assert.Len(t, f.executor.cleaned, 1)
}

// When the executor's backend cannot be asked, nothing is known about the
// workload. The task is neither failed nor submitted again: the backend is
// asked until it answers.
func TestExecute_AnUnknownOutcomeIsCheckedAgainNotFailed(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	var asked atomic.Int32
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		if asked.Add(1) <= 2 {
			return runtime.TaskExecutionResult{}, &runtime.ExecutionError{Condition: runtime.ObservationError, Err: errors.New("daemon unreachable")}
		}
		return succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})(request)
	}

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions)
	assert.Equal(t, int32(3), asked.Load())
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran(), "an unknown outcome never authorizes a resubmission")
	assert.Len(t, f.executor.recovered, 2, "the workload is located again each time before waiting for it")
	assert.Empty(t, f.runs.attempts)
}

// The backend answers again and the workload is gone: it left no result, and
// that is a failure of the infrastructure, not of the component.
func TestExecute_AWorkloadThatDisappearedFailsItsTask(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		// Removed behind the runtime's back, as "docker rm -f" would.
		f.executor.mutex.Lock()
		delete(f.executor.requests, request.Identity.AttemptID)
		f.executor.mutex.Unlock()
		return runtime.TaskExecutionResult{}, &runtime.ExecutionError{Condition: runtime.ObservationError, Err: errors.New("no such container")}
	}

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	require.Len(t, f.runs.transitions, 2)
	assert.Contains(t, f.runs.transitions[1], "FAILED")
	assert.Contains(t, f.runs.transitions[1], "is gone and left no result")
	assert.Equal(t, []string{"produce"}, f.executor.ran())
	assert.Empty(t, f.runs.attempts, "nothing is left to find")
}

// retainedLogs returns the content of every log under the artifact root.
func (f *fixture) retainedLogs(t *testing.T) []string {
	t.Helper()
	var logs []string
	require.NoError(t, filepath.Walk(f.artifactRoot, func(path string, info os.FileInfo, err error) error {
		// A retry's log has the key with the retry's number after it.
		if err == nil && !info.IsDir() && strings.HasPrefix(filepath.Base(path), executorLogsKey) {
			content, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			logs = append(logs, string(content))
		}
		return err
	}))
	return logs
}

// Copying a log can fail for a moment, as any write to storage can. The copy
// is tried again; the component is not.
func TestExecute_ALogCopyThatFailsIsTriedAgain(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.logFailures = 2

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions)
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran())
	assert.Len(t, f.retainedLogs(t), 2)
	assert.Empty(t, f.runs.attempts)
	assert.Len(t, f.executor.cleaned, 2)
}

// A retry replaces the task's attempt, so it cannot go ahead while the
// attempt before it still holds its log. It waits for the log instead of
// being given up: an outage of the log store does not turn a task that
// would have succeeded on its retry into a failed one.
func TestExecute_ARetryWaitsForTheLogOfTheAttemptBeforeIt(t *testing.T) {
	retrying := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1, policy: POLICY_ON_FAILURE}", 1)
	f := newFixtureForJob(t, jobFromYAML(t, retrying), nil)
	var calls atomic.Int32
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		if calls.Add(1) == 1 {
			return fails("exit 1")(request)
		}
		return succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})(request)
	}
	f.executor.behaviors["consume"] = succeedWith(nil)
	// The log store is down for the first attempt's three copies and for
	// two more after them.
	f.executor.logFailures = 5

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions(), "the retry was given up for a log")
	assert.Equal(t, []string{"produce", "produce", "consume"}, f.executor.ran())
	assert.Len(t, f.retainedLogs(t), 3, "the log of the failed attempt, of its retry, and of consume")
	assert.Empty(t, f.runs.attempts)
	assert.Len(t, f.executor.cleaned, 3)
}

// While a log cannot be copied, the workload's resources are the only place
// it is. They are not removed, so that the log is not lost for good: the
// attempt stays recorded until a later pass has copied the log.
func TestExecute_AWorkloadIsKeptUntilItsLogIsRetained(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.logFailures = -1

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	// The tasks' results do not wait for their logs.
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions)
	assert.Empty(t, f.retainedLogs(t))
	assert.Empty(t, f.executor.cleaned, "the only source of a log was removed")
	assert.Len(t, f.runs.attempts, 2)

	// Still failing: a pass that settles the run keeps them, and says why.
	released, err := f.coordinator.Settle(context.Background(), "run-1")
	require.ErrorContains(t, err, "its log could not be retained")
	assert.Zero(t, released)
	assert.Empty(t, f.executor.cleaned)

	f.executor.mutex.Lock()
	f.executor.logFailures = 0
	f.executor.mutex.Unlock()
	released, err = f.coordinator.Settle(context.Background(), "run-1")
	require.NoError(t, err)
	assert.Equal(t, 2, released)
	logs := f.retainedLogs(t)
	require.Len(t, logs, 2)
	for _, request := range f.executor.submitted {
		assert.Contains(t, logs, "log of attempt "+request.Identity.AttemptID+"\n")
	}
	assert.Len(t, f.executor.cleaned, 2)
	assert.Empty(t, f.runs.attempts)
}

// A log whose declared place can never be written to, such as a file root
// that this server does not serve, is not waited for. Trying again changes
// nothing: a workload kept for such a log would be kept for good, its run
// could not be deleted, and a retry that waits for it would never start.
func TestSettle_DoesNotKeepAWorkloadForALogThatHasNowhereToGo(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.logFailures = -1
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	require.Len(t, f.runs.attempts, 2, "each attempt is kept for its log")

	// The logs can be read again, and the artifact root is another one by
	// now: where they were declared is outside it.
	f.executor.mutex.Lock()
	f.executor.logFailures = 0
	f.executor.mutex.Unlock()
	_, err := objectstore.SetLocalRoot(t.TempDir())
	require.NoError(t, err)

	released, err := f.coordinator.Settle(context.Background(), "run-1")
	require.NoError(t, err, "the workloads are kept for logs that can never be written")
	assert.Equal(t, 2, released)
	assert.Len(t, f.executor.cleaned, 2)
	assert.Empty(t, f.runs.attempts)
}

func TestRetainLogs_DoesNotWaitForALogThatHasNowhereToGo(t *testing.T) {
	f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(_ *fakeExecutor, options *Options) {
		// A second copy would be an hour away.
		options.ReconcileInterval = time.Hour
	})
	execution := &run{coordinator: f.coordinator, ctx: context.Background(), active: context.Background(), id: "run-1"}
	reference := runtime.ExecutionReference{Executor: "fake", Version: 1, Identity: runtime.TaskAttemptIdentity{RunID: "run-1", TaskID: "task", AttemptID: "attempt"}}
	declared := func(uri string) *pipelinespec.ExecutorInput {
		return &pipelinespec.ExecutorInput{Outputs: &pipelinespec.ExecutorInput_Outputs{Artifacts: map[string]*pipelinespec.ArtifactList{
			executorLogsKey: {Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: uri}}},
		}}}
	}

	for name, uri := range map[string]string{
		"outside the artifact root": "file://" + filepath.ToSlash(filepath.Join(t.TempDir(), "run", "task", executorLogsKey)),
		"not a root":                "nowhere/" + executorLogsKey,
	} {
		done := make(chan bool, 1)
		go func() { done <- execution.retainLogs(reference, declared(uri)) }()
		select {
		case settled := <-done:
			assert.True(t, settled, name)
		case <-time.After(10 * time.Second):
			t.Fatalf("a log declared %s is copied again and again", name)
		}
	}
	assert.Empty(t, f.retainedLogs(t))
}

// A run whose pipeline root can never be written to fails when it starts,
// with the reason, and nothing of it is executed: every task would run and
// then fail to publish what it produced. The server rejects such a run when
// it is submitted; this is for a run that was stored before, or whose root
// was usable when it was.
func TestExecute_ARunWhoseRootCannotBeWrittenToFailsBeforeAnyTaskRuns(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	stored, err := f.api.mock.GetRun(context.Background(), &apiv2.GetRunRequest{RunId: "run-1"})
	require.NoError(t, err)
	stored.RuntimeConfig = &apiv2.RuntimeConfig{PipelineRoot: "file://" + filepath.ToSlash(filepath.Join(t.TempDir(), "elsewhere"))}
	f.api.mock.AddRun(stored)

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	transitions := f.transitions()
	require.Len(t, transitions, 2, "%v", transitions)
	assert.Equal(t, "RUNNING", transitions[0])
	assert.Contains(t, transitions[1], "FAILED: the run's pipeline root cannot be used")
	assert.Contains(t, transitions[1], "is outside the local artifact root")
	assert.Empty(t, f.executor.ran(), "a task ran that had nowhere to put its outputs")
}

// A run that is recorded as over holds nothing: its tasks' workloads are
// released first, whether the tasks succeeded or failed. Otherwise whoever
// sees the run finished finds its containers still there, and deleting it is
// refused for a moment.
func TestExecute_ReleasesEveryWorkloadBeforeTheRunIsRecordedAsOver(t *testing.T) {
	for name, behavior := range map[string]behavior{
		"succeeded": succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)}),
		"failed":    fails("exit 1"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, twoStepPipeline)
			f.executor.behaviors["produce"] = behavior
			held := -1
			f.runs.onState = func(state apiv2.RuntimeState) {
				if state != apiv2.RuntimeState_RUNNING {
					held = len(f.runs.attempts)
				}
			}

			require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

			assert.Zero(t, held, "the run was recorded as over while a task still held its workload")
			assert.Empty(t, f.runs.attempts)
		})
	}
}

// A component fails, and the failure cannot be written because the API is
// away. The stored task is still running, and the attempt is the only thing
// that leads back to what happened. It must not be released: the run is
// continued later, and then records the failure the component had.
func TestExecute_AFailureThatCannotBeRecordedKeepsItsAttempt(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	var outage sync.Once
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		outage.Do(func() { f.api.unreachable.Store(true) })
		return fails("exit 1")(request)
	}

	require.Error(t, f.coordinator.Execute(context.Background(), "run-1"), "the run must not be reported as finished")

	assert.Equal(t, []string{"RUNNING"}, f.runs.transitions)
	assert.Equal(t, apiv2.PipelineTask_RUNNING, f.tasks(t)["produce"].GetState(), "nothing of the failure is stored")
	assert.Len(t, f.runs.attempts, 1, "the attempt of a task that is still stored as running was released")
	assert.Empty(t, f.executor.cleaned)

	f.api.unreachable.Store(false)
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	transitions := f.transitions()
	require.Len(t, transitions, 3)
	assert.Contains(t, transitions[2], `FAILED: task "produce" failed: exit 1`, "the run ends with the failure the component had")
	assert.Equal(t, []string{"produce"}, f.executor.ran(), "the component is not run again")
	assert.Equal(t, apiv2.PipelineTask_FAILED, f.tasks(t)["produce"].GetState())
	assert.Empty(t, f.runs.attempts)
}

// The same when the API is away only for the writes that record one task and
// back for everything after. The task is still stored as running, so nothing
// above it may be concluded: its DAG is not finished and the run gets no
// outcome, although both could be written. The run is continued from the
// attempt, and ends as if nothing had happened.
func TestExecute_NoOutcomeIsRecordedOverATaskThatIsStillStoredAsRunning(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	var outage sync.Once
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		// Publishing the outputs, storing the task, and the launcher's last
		// attempt to store it as failed.
		outage.Do(func() { f.api.failingUpdates.Store(3) })
		return succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})(request)
	}

	require.ErrorContains(t, f.coordinator.Execute(context.Background(), "run-1"), `record the outcome of task "produce"`)

	assert.Equal(t, []string{"RUNNING"}, f.runs.transitions, "the run has no outcome")
	tasks := f.tasks(t)
	assert.Equal(t, apiv2.PipelineTask_RUNNING, tasks["produce"].GetState())
	assert.Equal(t, apiv2.PipelineTask_RUNNING, tasks["ROOT"].GetState(), "the DAG was concluded over a task that is still stored as running")
	assert.Len(t, f.runs.attempts, 1, "the attempt is what the run is continued from")
	assert.Empty(t, f.executor.cleaned)

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "RUNNING", "SUCCEEDED"}, f.transitions())
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran(), "the component is not run again, and the next task runs")
	tasks = f.tasks(t)
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, tasks["produce"].GetState())
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, tasks["ROOT"].GetState())
	assert.Empty(t, f.runs.attempts)
}

// artifactPassingPipeline passes a model from one container task to another;
// the first also reports metrics.
const artifactPassingPipeline = `
components:
  comp-produce:
    executorLabel: exec-produce
    outputDefinitions:
      artifacts:
        model: {artifactType: {schemaTitle: system.Model, schemaVersion: 0.0.1}}
        metrics: {artifactType: {schemaTitle: system.Metrics, schemaVersion: 0.0.1}}
  comp-consume:
    executorLabel: exec-consume
    inputDefinitions:
      artifacts:
        model: {artifactType: {schemaTitle: system.Model, schemaVersion: 0.0.1}}
deploymentSpec:
  executors:
    exec-produce:
      container: {image: produce, command: [produce, "{{$.outputs.artifacts['model'].path}}"]}
    exec-consume:
      container: {image: consume, command: [consume, "{{$.inputs.artifacts['model'].path}}"]}
pipelineInfo: {name: two-step-artifact}
root:
  dag:
    tasks:
      consume:
        componentRef: {name: comp-consume}
        dependentTasks: [produce]
        inputs:
          artifacts:
            model:
              taskOutputArtifact: {outputArtifactKey: model, producerTask: produce}
        taskInfo: {name: consume}
      produce:
        componentRef: {name: comp-produce}
        taskInfo: {name: produce}
schemaVersion: 2.1.0
sdkVersion: kfp-2.14.6
`

// outputArtifactIDs returns the IDs of a task's output artifacts by output.
func outputArtifactIDs(task *apiv2.PipelineTask) map[string][]string {
	ids := map[string][]string{}
	for _, output := range task.GetOutputs().GetArtifacts() {
		for _, artifact := range output.GetArtifacts() {
			ids[output.GetArtifactKey()] = append(ids[output.GetArtifactKey()], artifact.GetArtifactId())
		}
		sort.Strings(ids[output.GetArtifactKey()])
	}
	return ids
}

// A task whose result is recorded again, because the first record could not
// store its final state, keeps the artifacts of the first record: each of its
// outputs is published once, and the next task is given each artifact once.
func TestExecute_ARecordMadeAgainPublishesEachArtifactOnce(t *testing.T) {
	f := newFixture(t, artifactPassingPipeline)
	var outage sync.Once
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		// The task's final state and the launcher's last attempt to store it
		// as failed are not written; its artifacts are.
		outage.Do(func() { f.api.failingUpdates.Store(2) })
		result := defaultOutputs(request)
		result.OutputArtifacts["metrics"] = &pipelinespec.ArtifactList{Artifacts: []*pipelinespec.RuntimeArtifact{{
			Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{
				"accuracy": structpb.NewNumberValue(0.9), "loss": structpb.NewNumberValue(0.1),
			}},
		}}}
		return result, nil
	}

	require.ErrorContains(t, f.coordinator.Execute(context.Background(), "run-1"), `record the outcome of task "produce"`)
	first := outputArtifactIDs(f.tasks(t)["produce"])
	require.Len(t, first["model"], 1)
	require.Len(t, first["metrics"], 2, "one artifact for each metric")

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "RUNNING", "SUCCEEDED"}, f.transitions())
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran())
	assert.Equal(t, first, outputArtifactIDs(f.tasks(t)["produce"]), "the record made again published the task's outputs again")
	f.executor.mutex.Lock()
	defer f.executor.mutex.Unlock()
	consume := f.executor.submitted[1]
	assert.Len(t, consume.ExecutorInput.GetInputs().GetArtifacts()["model"].GetArtifacts(), 1)
}

// parameterizedPipeline is the two-step pipeline with a first task whose
// image is a pipeline parameter, as set_container_image() with a parameter
// compiles it, and whose arguments are structured.
var parameterizedPipeline = strings.NewReplacer(
	"container: {image: produce, command: [produce]}",
	`container:
        image: "{{$.inputs.parameters['pipelinechannel--image']}}"
        command: [produce]
        args:
        - '{"Concat": ["--rate=", "{{$.inputs.parameters[''rate'']}}"]}'
        - '{"IfPresent": {"InputName": "rate", "Then": ["--has-rate"], "Else": ["--no-rate"]}}'
        - '{"IfPresent": {"InputName": "absent", "Then": ["--has-absent"]}}'
        - "{{$.outputs.parameters['rows'].output_file}}"`,
	"    executorLabel: exec-produce\n    outputDefinitions:",
	`    executorLabel: exec-produce
    inputDefinitions:
      parameters:
        pipelinechannel--image: {parameterType: STRING}
        rate: {parameterType: NUMBER_DOUBLE, defaultValue: 0.5, isOptional: true}
        absent: {parameterType: STRING, isOptional: true}
    outputDefinitions:`,
	"        componentRef: {name: comp-produce}\n        taskInfo: {name: produce}",
	`        componentRef: {name: comp-produce}
        inputs:
          parameters:
            pipelinechannel--image: {runtimeValue: {constant: "registry.example/train:1.2"}}
        taskInfo: {name: produce}`,
).Replace(twoStepPipeline)

// A container's image and arguments are resolved before the executor gets
// them, as the driver resolves them for a pod. Unresolved, the placeholder
// of the image is no image name, and a structured argument reaches the
// component as the JSON it was written in.
func TestExecute_ResolvesTheImageAndStructuredArgumentsOfAContainer(t *testing.T) {
	require.Contains(t, parameterizedPipeline, "pipelinechannel--image: {runtimeValue", "the test pipeline was not derived")
	f := newFixture(t, parameterizedPipeline)

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions)
	require.Len(t, f.executor.submitted, 2)
	produce := f.executor.submitted[0].Container
	assert.Equal(t, "registry.example/train:1.2", produce.GetImage())
	assert.Equal(t, []string{"produce"}, produce.GetCommand())
	assert.Equal(t, []string{
		"--rate=0.5", // concatenated, with the component's default
		"--has-rate",
		// The absent optional input contributes nothing.
		"{{$.outputs.parameters['rows'].output_file}}", // left for the executor, which knows the path
	}, produce.GetArgs())
}

// The executor's backend can launch a workload and lose the answer. The
// executor then cannot say whether it was launched. The task is not failed
// for that while its workload runs: the workload is looked for by the
// attempt, which is recorded, and waited for. No second one is submitted.
func TestExecute_AnUncertainSubmissionIsLookedForNotFailed(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.answersLost = map[string]bool{"produce": true}

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions, "the task was failed although its workload ran")
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran())
	require.Len(t, f.executor.recovered, 1)
	assert.Equal(t, f.executor.submitted[0].Identity.AttemptID, f.executor.recovered[0])
	assert.Empty(t, f.runs.attempts)
}

// The backend that lost the answer may not answer the question that follows
// either. Nothing is known about the workload then, and it may run: the task
// is not failed, the backend is asked again, and no second workload is
// submitted.
func TestExecute_AnUncertainSubmissionIsLookedForUntilTheBackendAnswers(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.answersLost = map[string]bool{"produce": true}
	f.executor.locateFailures = 2

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions, "the task was failed although its workload ran")
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran(), "nothing is submitted a second time")
	assert.Len(t, f.executor.recovered, 3, "two searches without an answer and one with")
	assert.Empty(t, f.runs.attempts)
}

// A run is not recorded as over while one of its tasks is stored as running.
// When a stopped run's workload cannot be confirmed stopped and the task's
// outcome cannot be stored either, the run is left unfinished like any other
// whose task could not be recorded, with the attempt kept.
func TestExecute_AStoppedRunWhoseTaskCouldNotBeRecordedIsLeftUnfinished(t *testing.T) {
	f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(executor *fakeExecutor, _ *Options) {
		executor.hold = make(chan struct{})
		executor.cancelUnconfirmed = true
	})
	done := make(chan error, 1)
	go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
	require.Eventually(t, func() bool {
		f.executor.mutex.Lock()
		defer f.executor.mutex.Unlock()
		return f.executor.active == 1
	}, 10*time.Second, time.Millisecond)

	// The API is away for the two writes that record the task's outcome,
	// and back for everything after, such as the state of the DAG above it.
	f.api.failingUpdates.Store(2)
	f.runs.cancelRequested.Store(true)
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the stopped run did not end")
	}

	require.ErrorContains(t, err, `record the outcome of task "produce"`)
	assert.Equal(t, []string{"RUNNING"}, f.transitions(), "the run was recorded as over while its task is stored as running")
	assert.Equal(t, apiv2.PipelineTask_RUNNING, f.tasks(t)["produce"].GetState())
	assert.Len(t, f.runs.attempts, 1, "the attempt is what the run is continued from")
}

// A stop can arrive between an uncertain submission and the search for its
// workload. The search then only looks: an executor that completes an
// interrupted launch when asked to recover would start the workload of a run
// that is being stopped, and stopping it afterwards does not undo that.
func TestSubmitAndObserve_AStoppedRunsUncertainSubmissionIsOnlyLookedFor(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.answersLost = map[string]bool{"produce": true}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	execution := &run{coordinator: f.coordinator, ctx: context.Background(), active: stopped, id: "run-1"}
	request := runtime.TaskExecutionRequest{
		Identity:  runtime.TaskAttemptIdentity{RunID: "run-1", TaskID: "task", AttemptID: "attempt"},
		Container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "produce", Command: []string{"produce"}},
	}

	outcome := execution.submitAndObserve(request, &pipelinespec.ExecutorInput{})

	assert.Equal(t, []string{"attempt"}, f.executor.located, "the workload is looked for")
	assert.Empty(t, f.executor.recovered, "the launch of a stopped run's workload was completed")
	assert.Equal(t, []string{"attempt"}, f.executor.canceled, "what was found is stopped")
	assert.Equal(t, terminatedMessage, outcome.failure)
}

// Submitting a task can take long: Docker pulls the task's image first. A run
// that is stopped meanwhile does not wait for that. The submission is given
// up, nothing was started, and the task ends as terminated, not as one that
// could not be started.
func TestExecute_AStopDoesNotWaitForASubmissionThatIsStillUnderWay(t *testing.T) {
	f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(executor *fakeExecutor, _ *Options) {
		executor.pulling = map[string]bool{"produce": true}
	})
	done := make(chan error, 1)
	go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
	require.Eventually(t, func() bool {
		f.executor.mutex.Lock()
		defer f.executor.mutex.Unlock()
		return f.executor.pullsBegun == 1
	}, 10*time.Second, time.Millisecond)

	f.runs.cancelRequested.Store(true)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the stopped run waits for a submission that is still under way")
	}

	assert.Equal(t, []string{"RUNNING", "CANCELED: " + terminatedMessage}, f.transitions())
	produce := f.tasks(t)["produce"]
	assert.Equal(t, apiv2.PipelineTask_FAILED, produce.GetState())
	assert.Equal(t, terminatedMessage, produce.GetStatusMetadata().GetMessage(), "a task of a stopped run is recorded as one that could not be started")
	assert.Empty(t, f.executor.ran(), "nothing was started")
	assert.Empty(t, f.runs.attempts)
}

// A stop can also arrive while the backend is being asked, again and again,
// what became of an uncertain submission. The workload is then looked for
// once more, to be stopped: a run that was stopped must not keep a workload,
// and the executor capacity held for it, that one more question would have
// found.
func TestSubmitAndObserve_AStopDuringTheSearchForAnUncertainSubmissionStopsWhatIsFound(t *testing.T) {
	f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(executor *fakeExecutor, options *Options) {
		executor.answersLost = map[string]bool{"produce": true}
		executor.locateFailures = 1
		// The pause between two searches ends with the stop only.
		options.ReconcileInterval = time.Hour
	})
	active, stop := context.WithCancel(context.Background())
	defer stop()
	execution := &run{coordinator: f.coordinator, ctx: context.Background(), active: active, id: "run-1"}
	request := runtime.TaskExecutionRequest{
		Identity:  runtime.TaskAttemptIdentity{RunID: "run-1", TaskID: "task", AttemptID: "attempt"},
		Container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "produce", Command: []string{"produce"}},
	}
	go func() {
		// Once the first search has failed, the run is stopped.
		for {
			f.executor.mutex.Lock()
			searched := len(f.executor.recovered) == 1
			f.executor.mutex.Unlock()
			if searched {
				stop()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	outcome := execution.submitAndObserve(request, &pipelinespec.ExecutorInput{})

	assert.Equal(t, []string{"attempt"}, f.executor.located, "the workload of the stopped run was not looked for")
	assert.Equal(t, []string{"attempt"}, f.executor.canceled, "what was found is stopped")
	assert.Equal(t, terminatedMessage, outcome.failure)
	assert.True(t, outcome.resolved, "the capacity of a workload that was stopped is kept")
}

// A workload that was launched runs whether or not its reference could be
// written down. The write is tried again, and if it keeps failing the
// workload is waited for all the same, by an executor that could find it
// again by its attempt and by one that could not. The task is not failed
// over a workload that succeeds.
func TestExecute_AWorkloadWhoseReferenceCouldNotBeRecordedIsStillWaitedFor(t *testing.T) {
	for name, failures := range map[string]int{"once": 1, "every time": -1, "every time, on an executor that cannot look for workloads": -1} {
		t.Run(name, func(t *testing.T) {
			f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(executor *fakeExecutor, options *Options) {
				if strings.Contains(name, "cannot look") {
					options.Executor = &processExecutor{backend: executor, known: map[string]bool{}}
				}
			})
			f.runs.referenceFailures = failures

			require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

			assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions, "the task was failed although its workload ran")
			assert.Equal(t, []string{"produce", "consume"}, f.executor.ran(), "nothing is submitted a second time")
			assert.Empty(t, f.runs.attempts)
		})
	}
}

// Capacity kept for a workload that could not be confirmed stopped is free
// again once settling the attempt has stopped it, not only when the worker
// restarts: with a capacity of one, nothing else could run until then.
func TestSettle_ReturnsTheCapacityAnUnconfirmedWorkloadKept(t *testing.T) {
	one := 1
	f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(executor *fakeExecutor, _ *Options) {
		executor.capacity = &one
		executor.hold = make(chan struct{})
		executor.cancelUnconfirmed = true
	})
	done := make(chan error, 1)
	go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
	require.Eventually(t, func() bool {
		f.executor.mutex.Lock()
		defer f.executor.mutex.Unlock()
		return f.executor.active == 1
	}, 10*time.Second, time.Millisecond)
	f.runs.cancelRequested.Store(true)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the stopped run did not end")
	}
	require.Len(t, f.runs.attempts, 1, "the attempt of a workload that may run is kept")
	require.Len(t, f.coordinator.slots, 1, "and so is its capacity")

	f.executor.mutex.Lock()
	f.executor.cancelUnconfirmed = false
	f.executor.mutex.Unlock()
	released, err := f.coordinator.Settle(context.Background(), "run-1")
	require.NoError(t, err)
	assert.Equal(t, 1, released)
	assert.Empty(t, f.coordinator.slots, "the capacity of a workload that is stopped and gone was not returned")

	// Settling again returns nothing a second time.
	_, err = f.coordinator.Settle(context.Background(), "run-1")
	require.NoError(t, err)
	assert.Empty(t, f.coordinator.slots)
}

// An executor that cannot look for a workload by its attempt has nothing to
// settle an attempt without a reference with: it cannot tell a workload that
// was never launched from one that was launched and never written down. The
// attempt's record goes, but capacity is not handed out again for a process
// that nobody stopped.
func TestSettle_KeepsTheCapacityOfAWorkloadItCouldNotLookFor(t *testing.T) {
	one := 1
	f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(executor *fakeExecutor, options *Options) {
		executor.capacity = &one
		executor.hold = make(chan struct{})
		executor.cancelUnconfirmed = true
		options.Executor = &processExecutor{backend: executor, known: map[string]bool{}}
	})
	// The workload runs, its reference could not be written down, and when
	// the run is stopped it cannot be confirmed stopped.
	f.runs.referenceFailures = -1
	done := make(chan error, 1)
	go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
	require.Eventually(t, func() bool {
		f.executor.mutex.Lock()
		defer f.executor.mutex.Unlock()
		return f.executor.active == 1
	}, 10*time.Second, time.Millisecond)
	f.runs.cancelRequested.Store(true)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the stopped run did not end")
	}
	require.Len(t, f.runs.attempts, 1, "the attempt of a workload that may run is kept")
	require.Len(t, f.coordinator.slots, 1, "and so is its capacity")
	f.executor.mutex.Lock()
	f.executor.canceled = nil
	f.executor.mutex.Unlock()

	released, err := f.coordinator.Settle(context.Background(), "run-1")
	require.NoError(t, err)
	assert.Equal(t, 1, released)
	assert.Empty(t, f.executor.canceled, "nothing could be stopped")
	assert.Len(t, f.coordinator.slots, 1, "capacity was returned for a process that nobody stopped")
}

// A run left unfinished with an attempt that kept its capacity is continued
// by the same worker, which takes the attempt up without acquiring capacity.
// When the attempt then ends, the capacity it kept comes back with it: no
// record is left for a later settlement to return it by.
func TestExecute_AContinuedAttemptReturnsTheCapacityItKept(t *testing.T) {
	one := 1
	f := newFixtureForJob(t, jobFromYAML(t, twoStepPipeline), func(executor *fakeExecutor, _ *Options) {
		executor.capacity = &one
		executor.hold = make(chan struct{})
		executor.cancelUnconfirmed = true
	})
	done := make(chan error, 1)
	go func() { done <- f.coordinator.Execute(context.Background(), "run-1") }()
	require.Eventually(t, func() bool {
		f.executor.mutex.Lock()
		defer f.executor.mutex.Unlock()
		return f.executor.active == 1
	}, 10*time.Second, time.Millisecond)
	// Stopped, not confirmed stopped, and its outcome not stored.
	f.api.failingUpdates.Store(2)
	f.runs.cancelRequested.Store(true)
	select {
	case err := <-done:
		require.Error(t, err, "the run is left unfinished")
	case <-time.After(30 * time.Second):
		t.Fatal("the stopped run did not end")
	}
	require.Len(t, f.runs.attempts, 1)
	require.Len(t, f.coordinator.slots, 1, "the attempt keeps its capacity")

	// The same worker continues the run, and this time the workload stops.
	f.executor.mutex.Lock()
	f.executor.cancelUnconfirmed = false
	f.executor.mutex.Unlock()
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	transitions := f.transitions()
	assert.True(t, strings.HasPrefix(transitions[len(transitions)-1], "CANCELED"), transitions[len(transitions)-1])
	assert.Empty(t, f.runs.attempts)
	assert.Empty(t, f.coordinator.slots, "the capacity the attempt kept was not returned when it ended")
}

// A stopped run's workload that was created and never started is removed
// when it is found, and has no log. None is asked for: waiting for one would
// keep the attempt and what was staged for it for a later settlement.
func TestSubmitAndObserve_AWorkloadThatNeverRanHasNoLogToKeepItsAttemptFor(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.answersLost = map[string]bool{"produce": true}
	f.executor.createdOnly = map[string]bool{"attempt": true}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	execution := &run{coordinator: f.coordinator, ctx: context.Background(), active: stopped, id: "run-1"}
	request := runtime.TaskExecutionRequest{
		Identity:  runtime.TaskAttemptIdentity{RunID: "run-1", TaskID: "task", AttemptID: "attempt"},
		Container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "produce", Command: []string{"produce"}},
	}

	// The task has a log to be kept, as every container task has.
	withLog := &pipelinespec.ExecutorInput{Outputs: &pipelinespec.ExecutorInput_Outputs{Artifacts: map[string]*pipelinespec.ArtifactList{
		executorLogsKey: {Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: "file://" + filepath.ToSlash(filepath.Join(t.TempDir(), "executor-logs"))}}},
	}}}

	outcome := execution.submitAndObserve(request, withLog)

	assert.Equal(t, []string{"attempt"}, f.executor.canceled)
	assert.True(t, outcome.resolved)
	assert.False(t, outcome.logUnretained, "the attempt is kept for the log of a workload that never ran")
}

// A driver or an importer that fails stores its task's failure itself, unless
// the API cannot be reached at that moment. The run is failed over the task
// only once the task is stored as failed; otherwise it has no outcome.
func TestFailTask_TheRunIsFailedOnlyOverATaskThatIsStoredAsOver(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	require.True(t, f.executeWithAStop(t, 1))
	root := f.tasks(t)["ROOT"]
	require.Equal(t, apiv2.PipelineTask_RUNNING, f.tasks(t)["produce"].GetState())
	d := dag{taskID: root.GetTaskId(), iteration: -1}
	execution := func() *run {
		return &run{coordinator: f.coordinator, ctx: context.Background(), active: context.Background(), id: "run-1"}
	}

	// No task was created: the run is left unfinished, and whoever
	// continues it starts the task.
	notCreated := execution()
	assert.Equal(t, failed, notCreated.failTask(d, "consume", `task "consume" failed: the API was away`))
	require.ErrorContains(t, notCreated.unrecorded, "no task could be recorded for it")
	assert.Empty(t, notCreated.failure)

	// The task is stored as running and cannot be stored as failed.
	f.api.unreachable.Store(true)
	unreachable := execution()
	assert.Equal(t, failed, unreachable.failTask(d, "produce", `task "produce" failed: boom`))
	require.ErrorContains(t, unreachable.unrecorded, `record the failure of task "produce"`)
	assert.Empty(t, unreachable.failure, "the run was failed over a task that is still stored as running")
	assert.Equal(t, apiv2.PipelineTask_RUNNING, f.tasks(t)["produce"].GetState())

	// It can: the task is failed with the reason, and then the run.
	f.api.unreachable.Store(false)
	stored := execution()
	assert.Equal(t, failed, stored.failTask(d, "produce", `task "produce" failed: boom`))
	require.NoError(t, stored.unrecorded)
	assert.Equal(t, `task "produce" failed: boom`, stored.failure)
	produce := f.tasks(t)["produce"]
	assert.Equal(t, apiv2.PipelineTask_FAILED, produce.GetState())
	assert.Equal(t, `task "produce" failed: boom`, produce.GetStatusMetadata().GetMessage())
}

// importingPipeline is the two-step pipeline with a first task that imports
// an artifact, which the worker does itself, without a workload.
var importingPipeline = strings.NewReplacer(
	"container: {image: produce, command: [produce]}",
	"importer: {artifactUri: {constant: \"file:///data/model\"}, typeSchema: {schemaTitle: system.Model, schemaVersion: 0.0.1}}",
	"    outputDefinitions:\n      parameters:\n        rows: {parameterType: NUMBER_INTEGER}\n  comp-consume:",
	"    outputDefinitions:\n      artifacts:\n        artifact: {artifactType: {schemaTitle: system.Model, schemaVersion: 0.0.1}}\n  comp-consume:",
	"        dependentTasks: [produce]\n        inputs:\n          parameters:\n            rows:\n              taskOutputParameter: {outputParameterKey: rows, producerTask: produce}\n",
	"        dependentTasks: [produce]\n        inputs:\n          parameters:\n            rows: {runtimeValue: {constant: 1}}\n",
).Replace(twoStepPipeline)

// An importer stores its own task as over when it is done. When that last
// write fails, the task is still stored as running, and the run is not
// recorded as failed over it: it is left unfinished. Continuing it does not
// import again; it ends the task that was left, and then the run.
func TestExecute_AnImportWhoseOutcomeCouldNotBeStoredLeavesTheRunUnfinished(t *testing.T) {
	require.Contains(t, importingPipeline, "importer:", "the test pipeline was not derived")
	f := newFixture(t, importingPipeline)
	f.api.unreachable.Store(true)

	require.Error(t, f.coordinator.Execute(context.Background(), "run-1"), "the run was given an outcome while its importer is stored as running")

	assert.Equal(t, []string{"RUNNING"}, f.transitions())
	assert.Equal(t, apiv2.PipelineTask_RUNNING, f.tasks(t)["produce"].GetState())

	f.api.unreachable.Store(false)
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	transitions := f.transitions()
	assert.Contains(t, transitions[len(transitions)-1], "was importing an artifact when the worker stopped")
	assert.Equal(t, apiv2.PipelineTask_FAILED, f.tasks(t)["produce"].GetState(), "the run was failed over a task that is still stored as running")
	assert.Empty(t, f.executor.ran(), "nothing downstream of the import runs")
}

// A task that waits for executor capacity when its run is stopped must not
// start because a slot happened to be free at the same moment.
func TestAttempt_NothingIsSubmittedForARunThatWasStoppedWhileWaiting(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.coordinator.slots = make(chan struct{}, 1)
	stopped, stop := context.WithCancel(context.Background())
	stop()
	execution := &run{coordinator: f.coordinator, ctx: context.Background(), active: stopped, id: "run-1"}
	request := runtime.TaskExecutionRequest{
		Identity:  runtime.TaskAttemptIdentity{RunID: "run-1", TaskID: "task", AttemptID: "attempt"},
		Container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "produce", Command: []string{"produce"}},
	}

	// Both the slot and the stop are ready each time; which one the wait
	// ends with is not determined.
	for range 200 {
		outcome := execution.attempt(request, &pipelinespec.ExecutorInput{}, 0, &retryBudget{})
		require.Equal(t, terminatedMessage, outcome.failure)
		require.Empty(t, f.executor.submitted, "a workload was started for a stopped run")
		require.Empty(t, f.coordinator.slots, "the slot was not returned")
	}
}

// When a task was first submitted is read only to count the time its retry
// policy allows for retries. It is written for a task that may be retried,
// and not for one whose policy allows none.
func TestExecute_WritesTheFirstSubmissionOnlyOfATaskThatMayBeRetried(t *testing.T) {
	retrying := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1}", 1)
	f := newFixtureForJob(t, jobFromYAML(t, retrying), nil)

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran())
	assert.Equal(t, []string{f.tasks(t)["produce"].GetTaskId()}, f.runs.firstSubmissions, "consume has no retry policy")
}

// A retry replaces the task's attempt, whose resources are released first.
// When that release fails for a moment, the retry waits for it. It is not
// given up: the task would be recorded as failed although its pipeline
// allows another attempt.
func TestExecute_ARetryWaitsForTheCleanupOfTheAttemptBeforeIt(t *testing.T) {
	retrying := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 1, policy: POLICY_ON_FAILURE}", 1)
	f := newFixtureForJob(t, jobFromYAML(t, retrying), nil)
	var calls atomic.Int32
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		if calls.Add(1) == 1 {
			return fails("exit 1")(request)
		}
		return succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})(request)
	}
	f.executor.behaviors["consume"] = succeedWith(nil)
	f.executor.cleanupFailures = 2

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions(), "the retry was given up because a cleanup failed once")
	assert.Equal(t, []string{"produce", "produce", "consume"}, f.executor.ran())
	assert.Len(t, f.executor.cleaned, 3)
	assert.Empty(t, f.runs.attempts)
}

// A workload's resources that cannot be removed when its task ends are not
// forgotten: the attempt stays recorded until a later pass removes them.
func TestExecute_AnAttemptThatCannotBeCleanedUpIsKeptForLater(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.cleanupErr = errors.New("the daemon is restarting")

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	// The tasks' outcomes do not depend on it.
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions)
	assert.Len(t, f.runs.attempts, 2, "both attempts still hold resources")
	assert.Empty(t, f.executor.cleaned)

	f.executor.cleanupErr = nil
	released, err := f.coordinator.Settle(context.Background(), "run-1")
	require.NoError(t, err)
	assert.Equal(t, 2, released)
	assert.Len(t, f.executor.cleaned, 2)
	assert.Empty(t, f.runs.attempts)
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, f.tasks(t)["produce"].GetState(), "what the tasks recorded is not touched")
}

// A result that cannot be recorded is not a result of the run. The run is
// left unfinished, with the attempt that holds the result, and continuing it
// records that result without running the component a second time.
func TestExecute_AResultThatCannotBeRecordedLeavesTheRunUnfinished(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	var outage sync.Once
	f.executor.behaviors["produce"] = func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		// The API goes away while the component runs.
		outage.Do(func() { f.api.unreachable.Store(true) })
		return succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})(request)
	}

	err := f.coordinator.Execute(context.Background(), "run-1")

	require.Error(t, err, "the run must not be reported as finished")
	assert.Equal(t, []string{"RUNNING"}, f.runs.transitions, "neither succeeded nor failed")
	assert.Len(t, f.runs.attempts, 1, "the attempt and its result are kept")
	assert.Empty(t, f.executor.cleaned)
	assert.Equal(t, []string{"produce"}, f.executor.ran())

	f.api.unreachable.Store(false)
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "RUNNING", "SUCCEEDED"}, f.runs.transitions)
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran(), "produce is not run again")
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, f.tasks(t)["produce"].GetState())
	assert.Empty(t, f.runs.attempts)
}

func TestExecute_RejectsUnsupportedPipelinesBeforeStartingAnyTask(t *testing.T) {
	unsupportedPipeline := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        artifactIterator: {itemInput: item, items: {inputArtifact: items}}", 1)
	unsupportedPipeline = strings.Replace(unsupportedPipeline, "container: {image: consume,", "container: {resources: {accelerator: {type: nvidia.com/gpu, count: 1}}, image: consume,", 1)
	f := newFixture(t, unsupportedPipeline)

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	require.Len(t, f.runs.transitions, 1, "the run never starts")
	assert.Contains(t, f.runs.transitions[0], "FAILED: the KFP runtime does not support this pipeline yet")
	assert.Contains(t, f.runs.transitions[0], `task "produce" uses a loop over a list of artifacts`)
	assert.Contains(t, f.runs.transitions[0], `task "consume" uses an accelerator`)
	assert.Empty(t, f.executor.submitted)
	assert.Empty(t, f.tasks(t))
}

// A run that another executor started is neither executed nor failed: its
// workloads are that executor's, and a worker with that executor continues
// it. Failing it would be final.
func TestExecute_LeavesARunStartedWithAnotherExecutorAsItIs(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.runs.claimedBy = "docker"

	err := f.coordinator.Execute(context.Background(), "run-1")

	require.ErrorContains(t, err, "executor-mismatch")
	require.ErrorContains(t, err, `started with executor "docker" but this worker is configured with "fake"`)
	assert.Empty(t, f.runs.transitions, "a run that the executor it belongs to could continue was given another state")
	assert.Empty(t, f.executor.submitted)
	assert.Equal(t, "docker", f.runs.claimedBy)
}

// A task's cached result is reused by a later run on the same executor, and
// not on another one. Docker runs a component in its image and subprocess
// with the host's Python in its place, so the same task can compute
// something else on each: a run on Docker must not be handed what a host
// process computed.
func TestExecute_ACachedResultIsReusedOnlyOnTheExecutorThatComputedIt(t *testing.T) {
	cached := strings.ReplaceAll(twoStepPipeline, "        taskInfo: {name: ", "        cachingOptions: {enableCache: true}\n        taskInfo: {name: ")
	require.Equal(t, 2, strings.Count(cached, "enableCache"))
	job := jobFromYAML(t, cached)
	f := newFixtureForJob(t, job, func(_ *fakeExecutor, options *Options) { options.CacheDisabled = false })
	f.executor.behaviors["produce"] = succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})
	f.executor.behaviors["consume"] = succeedWith(nil)
	execute := func(runID, executor string, environment ...string) {
		t.Helper()
		f.executor.environment = strings.Join(environment, "")
		if runID != "run-1" {
			f.api.mock.AddRun(&apiv2.Run{RunId: runID, DisplayName: runID, PipelineSource: &apiv2.Run_PipelineSpec{PipelineSpec: job.GetPipelineSpec()}})
		}
		// Each run is claimed by the executor that starts it.
		f.runs.mutex.Lock()
		f.runs.claimedBy = ""
		f.runs.mutex.Unlock()
		f.executor.kind = executor
		require.NoError(t, f.coordinator.Execute(context.Background(), runID))
	}

	execute("run-1", "subprocess")
	require.Equal(t, []string{"produce", "consume"}, f.executor.ran())

	execute("run-2", "subprocess")
	assert.Equal(t, []string{"produce", "consume"}, f.executor.ran(), "the same executor ran a task again that it has a result for")

	execute("run-3", "docker")
	assert.Equal(t, []string{"produce", "consume", "produce", "consume"}, f.executor.ran(), "a run on another executor was given the result of this one")

	execute("run-4", "docker")
	assert.Len(t, f.executor.ran(), 4)

	// An executor that runs tasks with the host's Python says which one. A
	// result computed with one version is not reused under another, as
	// after a restart with a newer interpreter, and is under the same.
	execute("run-5", "subprocess", "cpython 3.11.9")
	assert.Len(t, f.executor.ran(), 6, "a result of an interpreter that was not named is reused for one that is")
	execute("run-6", "subprocess", "cpython 3.11.9")
	assert.Len(t, f.executor.ran(), 6, "the same interpreter ran a task again that it has a result for")
	execute("run-7", "subprocess", "cpython 3.12.1")
	assert.Len(t, f.executor.ran(), 8, "a run under another Python version was given the result of the one before")
	for _, transition := range f.transitions() {
		assert.NotContains(t, transition, "FAILED")
	}
}

// A task that takes a list of other tasks' outputs waits for each of them,
// whether or not the pipeline names them as dependencies as well: the SDK
// does, and a pipeline spec need not. The Argo compiler derives the same
// dependencies from the list.
func TestExecute_AFanInWaitsForTheProducersInItsLists(t *testing.T) {
	fanIn := `
components:
  comp-train:
    executorLabel: exec-train
    outputDefinitions:
      artifacts:
        model: {artifactType: {schemaTitle: system.Model}}
      parameters:
        score: {parameterType: NUMBER_DOUBLE}
  comp-also-train:
    executorLabel: exec-also-train
    outputDefinitions:
      artifacts:
        model: {artifactType: {schemaTitle: system.Model}}
      parameters:
        score: {parameterType: NUMBER_DOUBLE}
  comp-assess:
    executorLabel: exec-assess
    inputDefinitions:
      artifacts:
        models: {artifactType: {schemaTitle: system.Model}, isArtifactList: true}
      parameters:
        scores: {parameterType: LIST}
deploymentSpec:
  executors:
    exec-train:
      container: {image: train, command: [train]}
    exec-also-train:
      container: {image: also-train, command: [also-train]}
    exec-assess:
      container: {image: assess, command: [assess, "{{$.inputs.parameters['scores']}}"]}
pipelineInfo: {name: fan-in}
root:
  dag:
    tasks:
      assess:
        componentRef: {name: comp-assess}
        inputs:
          artifacts:
            models:
              artifactList:
                items:
                - taskOutputArtifact: {outputArtifactKey: model, producerTask: train}
          parameters:
            scores:
              parameterList:
                items:
                - taskOutputParameter: {outputParameterKey: score, producerTask: also-train}
                - constant: 0.8
        taskInfo: {name: assess}
      train:
        componentRef: {name: comp-train}
        taskInfo: {name: train}
      also-train:
        componentRef: {name: comp-also-train}
        taskInfo: {name: also-train}
schemaVersion: 2.1.0
sdkVersion: kfp-2.14.6
`
	job := jobFromYAML(t, fanIn)
	spec := &pipelinespec.PipelineSpec{}
	encoded, err := protojson.Marshal(job.GetPipelineSpec())
	require.NoError(t, err)
	require.NoError(t, protojson.Unmarshal(encoded, spec))
	assert.Equal(t, []string{"also-train", "train"}, dependencies(spec.GetRoot().GetDag().GetTasks()["assess"]),
		"the producers in a task's list inputs are not among what it waits for")

	f := newFixtureForJob(t, job, nil)
	scored := succeedWith(map[string]*structpb.Value{"score": structpb.NewNumberValue(0.9)})
	f.executor.behaviors["train"] = scored
	f.executor.behaviors["also-train"] = scored
	f.executor.behaviors["assess"] = succeedWith(nil)

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions(), "%v", f.transitions())
	ran := f.executor.ran()
	require.Len(t, ran, 3, "%v", ran)
	assert.Equal(t, "assess", ran[2], "the task that takes the lists started before the tasks that fill them: %v", ran)
}

func TestNewPlan_ReportsDependencyProblems(t *testing.T) {
	cyclic := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        dependentTasks: [consume]", 1)
	_, err := newPlan(jobFromYAML(t, cyclic), nil, fullCapabilities)
	require.ErrorContains(t, err, "tasks consume, produce depend on each other in a cycle")

	// A component that contains itself is not one that is used twice: it
	// would be executed without end. Sharing a component is fine.
	recursive := `
components:
  comp-outer:
    dag:
      tasks:
        inner:
          componentRef: {name: comp-inner}
          taskInfo: {name: inner}
        work:
          componentRef: {name: comp-work}
          taskInfo: {name: work}
  comp-inner:
    dag:
      tasks:
        again:
          componentRef: {name: comp-outer}
          taskInfo: {name: again}
  comp-work:
    executorLabel: exec-work
deploymentSpec:
  executors:
    exec-work:
      container: {image: work, command: [work]}
pipelineInfo: {name: recursive}
root:
  dag:
    tasks:
      outer:
        componentRef: {name: comp-outer}
        taskInfo: {name: outer}
      shared:
        componentRef: {name: comp-work}
        taskInfo: {name: shared}
schemaVersion: 2.1.0
sdkVersion: kfp-2.14.6
`
	_, err = newPlan(jobFromYAML(t, recursive), nil, fullCapabilities)
	require.ErrorContains(t, err, "circular component reference detected: root -> comp-outer -> comp-inner -> comp-outer")
	reused := strings.Replace(recursive, "componentRef: {name: comp-outer}\n          taskInfo: {name: again}", "componentRef: {name: comp-work}\n          taskInfo: {name: again}", 1)
	_, err = newPlan(jobFromYAML(t, reused), nil, fullCapabilities)
	require.NoError(t, err, "a component used by several tasks is not a cycle")

	missing := strings.Replace(twoStepPipeline, "dependentTasks: [produce]", "dependentTasks: [produce, absent]", 1)
	_, err = newPlan(jobFromYAML(t, missing), nil, fullCapabilities)
	require.ErrorContains(t, err, `task "consume" depends on task "absent"`)
}

func TestValidate_DependsOnWhatTheExecutorCanDo(t *testing.T) {
	// An executor without containers, such as subprocess.
	processes := runtime.ExecutorCapabilities{}

	err := Validate(jobFromYAML(t, twoStepPipeline), nil, processes)
	require.ErrorContains(t, err, "the configured executor cannot run this pipeline")
	require.ErrorContains(t, err, `task "produce" uses a component that needs its container image`)
	require.ErrorContains(t, err, `task "consume" uses a component that needs its container image`)
	require.ErrorContains(t, err, "Use the Docker executor")

	// A lightweight Python component carries its code in its command and
	// needs no image.
	launcher := `'printf "%s" "$0" > "$program_path/ephemeral_component.py"; python3 -m kfp.dsl.executor_main --component_module_path "$program_path/ephemeral_component.py" "$@"', "def component(): ..."`
	lightweight := strings.Replace(twoStepPipeline, "command: [produce]", `command: [sh, -ec, `+launcher+`]`, 1)
	lightweight = strings.Replace(lightweight, "command: [consume,", `command: [sh, -ec, `+launcher+`,`, 1)
	require.NoError(t, Validate(jobFromYAML(t, lightweight), nil, processes))

	// A component that only starts the SDK's executor module, with its code
	// in its image, is not one that can run without the image.
	containerized := strings.Replace(twoStepPipeline, "command: [produce]", `command: [sh, -c, "python3 -m kfp.dsl.executor_main --component_module_path /app/component.py"]`, 1)
	require.ErrorContains(t, Validate(jobFromYAML(t, containerized), nil, processes), `task "produce" uses a component that needs its container image`)

	// A limit nothing would enforce is not accepted as if it were.
	limited := strings.Replace(lightweight, "container: {image: produce,", "container: {resources: {resourceMemoryLimit: 1Gi}, image: produce,", 1)
	require.ErrorContains(t, Validate(jobFromYAML(t, limited), nil, processes), `task "produce" uses a CPU or memory limit`)
	require.NoError(t, Validate(jobFromYAML(t, limited), nil, fullCapabilities))

	// What no executor of this runtime can do is reported as such.
	gpu := strings.Replace(twoStepPipeline, "container: {image: produce,", "container: {resources: {accelerator: {type: nvidia.com/gpu, count: 1}}, image: produce,", 1)
	err = Validate(jobFromYAML(t, gpu), nil, processes)
	require.ErrorContains(t, err, "the KFP runtime does not support this pipeline yet")
	require.ErrorContains(t, err, "Run it on an Argo Workflows deployment")
}

func TestValidate_RejectsSettingsAnExecutorWouldIgnore(t *testing.T) {
	require.NoError(t, Validate(jobFromYAML(t, twoStepPipeline), nil, fullCapabilities))

	limited := strings.Replace(twoStepPipeline, "container: {image: produce, command: [produce]}",
		"container: {image: produce, command: [produce], resources: {accelerator: {type: nvidia.com/gpu, count: 1}}}", 1)
	require.ErrorContains(t, Validate(jobFromYAML(t, limited), nil, fullCapabilities), `task "produce" uses an accelerator`)

	// An importer imports without looking at a condition on its task.
	conditioned := strings.Replace(twoStepPipeline, "container: {image: produce, command: [produce]}",
		"importer: {artifactUri: {constant: \"file:///data/model\"}, typeSchema: {schemaTitle: system.Model}}", 1)
	require.NoError(t, Validate(jobFromYAML(t, conditioned), nil, fullCapabilities), "an importer without a condition is accepted")
	conditioned = strings.Replace(conditioned, "        taskInfo: {name: produce}", "        taskInfo: {name: produce}\n        triggerPolicy: {condition: \"false\"}", 1)
	require.ErrorContains(t, Validate(jobFromYAML(t, conditioned), nil, fullCapabilities), `task "produce" uses a condition on a task that imports an artifact`)

	// The record of a task cannot hold a longer name. A database server
	// refuses it every time, so the run could never record the task.
	longName := strings.Repeat("n", 129)
	named := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}", "        taskInfo: {name: "+longName+"}", 1)
	require.ErrorContains(t, Validate(jobFromYAML(t, named), nil, fullCapabilities), `task "produce" uses a name longer than 128 characters`)
	atTheLimit := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}", "        taskInfo: {name: "+longName[1:]+"}", 1)
	require.NoError(t, Validate(jobFromYAML(t, atTheLimit), nil, fullCapabilities))

	modelcar := strings.Replace(twoStepPipeline, "container: {image: produce, command: [produce]}",
		"importer: {artifactUri: {constant: \"oci://registry.example/model:1\"}, typeSchema: {schemaTitle: system.Model}}", 1)
	require.ErrorContains(t, Validate(jobFromYAML(t, modelcar), nil, fullCapabilities), `task "produce" uses a model in an OCI image`)

	pvc := strings.Replace(twoStepPipeline, "container: {image: produce, command: [produce]}",
		"container: {image: argostub/createpvc}", 1)
	require.ErrorContains(t, Validate(jobFromYAML(t, pvc), nil, fullCapabilities), `task "produce" uses a Kubernetes operation`)

	// A container with arguments only relies on its image's entrypoint,
	// which this runtime does not run. The task could only fail when it is
	// reached, after everything before it has executed.
	argumentsOnly := strings.Replace(twoStepPipeline, "container: {image: produce, command: [produce]}",
		"container: {image: produce, args: [--rows, \"3\"]}", 1)
	err := Validate(jobFromYAML(t, argumentsOnly), nil, fullCapabilities)
	require.ErrorContains(t, err, `task "produce" uses a container without a command`)
	require.ErrorContains(t, err, "name the command in the component")

	platform := &pipelinespec.PlatformSpec{Platforms: map[string]*pipelinespec.SinglePlatformSpec{"kubernetes": {
		DeploymentSpec: &pipelinespec.PlatformDeploymentConfig{Executors: map[string]*structpb.Struct{"exec-consume": {}}},
		PipelineConfig: &pipelinespec.PipelineConfig{ResourceTtlOnCompletion: 60},
	}}}
	err = Validate(jobFromYAML(t, twoStepPipeline), platform, fullCapabilities)
	require.ErrorContains(t, err, `task "consume" uses Kubernetes-specific settings`)
	require.ErrorContains(t, err, "pipeline-level settings of the Argo Workflow")
	assert.NotContains(t, err.Error(), `task "produce"`, "a task without Kubernetes settings is not blamed")
}
