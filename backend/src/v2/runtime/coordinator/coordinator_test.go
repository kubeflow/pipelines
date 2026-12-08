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
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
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

// namespacedAPI adds the run's namespace, which the mock API drops.
type namespacedAPI struct {
	*kfpapi.MockAPI
}

func (a namespacedAPI) GetRun(ctx context.Context, request *apiv2.GetRunRequest) (*apiv2.Run, error) {
	run, err := a.MockAPI.GetRun(ctx, request)
	if run != nil {
		run.Namespace = "local"
	}
	return run, err
}

// fakeRuns is an in-memory RunStore.
type fakeRuns struct {
	job         *pipelinespec.PipelineJob
	claimedBy   string
	transitions []string
	attempts    map[string]string
	references  map[string]string
}

func (r *fakeRuns) PipelineJob(context.Context, string) (*pipelinespec.PipelineJob, error) {
	return r.job, nil
}

func (r *fakeRuns) SetRunState(_ context.Context, _ string, state apiv2.RuntimeState, message string) error {
	transition := state.String()
	if message != "" {
		transition += ": " + message
	}
	r.transitions = append(r.transitions, transition)
	return nil
}

func (r *fakeRuns) ClaimRun(_, executorType string) (string, error) {
	if r.claimedBy == "" {
		r.claimedBy = executorType
	}
	return r.claimedBy, nil
}

func (r *fakeRuns) StartAttempt(_, taskID, attemptID string) error {
	r.attempts[taskID] = attemptID
	return nil
}

func (r *fakeRuns) SetAttemptReference(taskID, attemptID, reference string) error {
	if r.attempts[taskID] != attemptID {
		return errors.New("stale attempt")
	}
	r.references[attemptID] = reference
	return nil
}

func (r *fakeRuns) FinishAttempt(taskID, attemptID string) error {
	if r.attempts[taskID] == attemptID {
		delete(r.attempts, taskID)
	}
	return nil
}

// fakeExecutor completes each attempt with the behavior registered for its
// container image.
type fakeExecutor struct {
	behaviors map[string]func(request runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error)
	submitted []runtime.TaskExecutionRequest
	requests  map[string]runtime.TaskExecutionRequest
	cleaned   []string
}

func (e *fakeExecutor) Type() string { return "fake" }
func (e *fakeExecutor) Capabilities() runtime.ExecutorCapabilities {
	return runtime.ExecutorCapabilities{SupportsContainers: true}
}
func (e *fakeExecutor) Capacity() runtime.ExecutorCapacity      { return runtime.ExecutorCapacity{} }
func (e *fakeExecutor) CheckRequirements(context.Context) error { return nil }
func (e *fakeExecutor) Start(context.Context) error             { return nil }
func (e *fakeExecutor) Shutdown(context.Context) error          { return nil }

func (e *fakeExecutor) Submit(_ context.Context, request runtime.TaskExecutionRequest) (runtime.ExecutionReference, error) {
	if err := request.Validate(); err != nil {
		return runtime.ExecutionReference{}, err
	}
	e.submitted = append(e.submitted, request)
	e.requests[request.Identity.AttemptID] = request
	return runtime.ExecutionReference{Executor: "fake", Version: 1, Identity: request.Identity}, nil
}

func (e *fakeExecutor) Wait(_ context.Context, reference runtime.ExecutionReference) (runtime.TaskExecutionResult, error) {
	request := e.requests[reference.Identity.AttemptID]
	return e.behaviors[request.Container.GetImage()](request)
}

func (e *fakeExecutor) Cancel(context.Context, runtime.ExecutionReference) (runtime.CancellationResult, error) {
	return runtime.CancellationResult{State: runtime.TerminationConfirmed}, nil
}

type fakeLog struct{ identity runtime.TaskAttemptIdentity }

func (l fakeLog) Identity() runtime.TaskAttemptIdentity { return l.identity }
func (l fakeLog) Stream(_ context.Context, _ bool, destination io.Writer) error {
	_, err := fmt.Fprintf(destination, "log of attempt %s\n", l.identity.AttemptID)
	return err
}

func (e *fakeExecutor) Logs(_ context.Context, reference runtime.ExecutionReference) (runtime.ExecutionLogSource, error) {
	return fakeLog{identity: reference.Identity}, nil
}

func (e *fakeExecutor) Cleanup(_ context.Context, reference runtime.ExecutionReference) error {
	e.cleaned = append(e.cleaned, reference.Identity.AttemptID)
	return nil
}

func succeedWith(parameters map[string]*structpb.Value) func(runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
	return func(runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		return runtime.TaskExecutionResult{OutputParameters: parameters}, nil
	}
}

// fixture wires a Coordinator to in-memory collaborators and a local
// artifact root.
type fixture struct {
	coordinator  *Coordinator
	api          *kfpapi.MockAPI
	runs         *fakeRuns
	executor     *fakeExecutor
	artifactRoot string
}

func newFixture(t *testing.T, pipeline string) *fixture {
	t.Helper()
	artifactRoot, err := objectstore.SetLocalRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
	})
	job := jobFromYAML(t, pipeline)
	api := kfpapi.NewMockAPI()
	api.AddRun(&apiv2.Run{RunId: "run-1", DisplayName: "run", PipelineSource: &apiv2.Run_PipelineSpec{PipelineSpec: job.GetPipelineSpec()}})

	f := &fixture{
		api:          api,
		runs:         &fakeRuns{job: job, attempts: map[string]string{}, references: map[string]string{}},
		artifactRoot: artifactRoot,
		executor: &fakeExecutor{
			requests: map[string]runtime.TaskExecutionRequest{},
			behaviors: map[string]func(runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error){
				"produce": succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)}),
				"consume": succeedWith(nil),
			},
		},
	}
	f.coordinator, err = New(Options{
		API:                 namespacedAPI{MockAPI: api},
		Runs:                f.runs,
		Executor:            f.executor,
		DefaultPipelineRoot: "file://" + filepath.ToSlash(artifactRoot),
		CacheDisabled:       true,
	})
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
		// The attempt ID keeps a retry's log apart from the first attempt's.
		attemptID := filepath.Base(filepath.Dir(path))
		assert.Equal(t, "log of attempt "+attemptID+"\n", string(content))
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

func TestExecute_UnknownOutcomeKeepsTheAttemptForRecovery(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.executor.behaviors["produce"] = func(runtime.TaskExecutionRequest) (runtime.TaskExecutionResult, error) {
		return runtime.TaskExecutionResult{}, &runtime.ExecutionError{Condition: runtime.ObservationError, Err: errors.New("daemon unreachable")}
	}

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	require.Len(t, f.runs.transitions, 2)
	assert.Contains(t, f.runs.transitions[1], "FAILED")
	assert.Contains(t, f.runs.transitions[1], "outcome is unknown")
	// The workload may still be running: its attempt row and resources stay.
	assert.Len(t, f.runs.attempts, 1)
	assert.Empty(t, f.executor.cleaned)
	require.Len(t, f.executor.submitted, 1, "an unknown outcome never authorizes a resubmission")
}

func TestExecute_RejectsUnsupportedPipelinesBeforeStartingAnyTask(t *testing.T) {
	unsupportedPipeline := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        retryPolicy: {maxRetryCount: 2}\n        parameterIterator: {itemInput: item, items: {raw: '[1, 2]'}}", 1)
	f := newFixture(t, unsupportedPipeline)

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	require.Len(t, f.runs.transitions, 1, "the run never starts")
	assert.Contains(t, f.runs.transitions[0], "FAILED: the KFP runtime does not support this pipeline yet")
	assert.Contains(t, f.runs.transitions[0], `task "produce" uses a loop`)
	assert.Contains(t, f.runs.transitions[0], `task "produce" uses a retry policy`)
	assert.Empty(t, f.executor.submitted)
	assert.Empty(t, f.tasks(t))
}

func TestExecute_RefusesARunStartedWithAnotherExecutor(t *testing.T) {
	f := newFixture(t, twoStepPipeline)
	f.runs.claimedBy = "docker"

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	require.Len(t, f.runs.transitions, 1)
	assert.Contains(t, f.runs.transitions[0], "FAILED: executor-mismatch")
	assert.Empty(t, f.executor.submitted)
}

func TestNewPlan_ReportsDependencyProblems(t *testing.T) {
	cyclic := strings.Replace(twoStepPipeline, "        taskInfo: {name: produce}",
		"        taskInfo: {name: produce}\n        dependentTasks: [consume]", 1)
	_, err := newPlan(jobFromYAML(t, cyclic), nil)
	require.ErrorContains(t, err, "tasks consume, produce depend on each other in a cycle")

	missing := strings.Replace(twoStepPipeline, "dependentTasks: [produce]", "dependentTasks: [produce, absent]", 1)
	_, err = newPlan(jobFromYAML(t, missing), nil)
	require.ErrorContains(t, err, `task "consume" depends on task "absent"`)
}

func TestValidate_RejectsSettingsAnExecutorWouldIgnore(t *testing.T) {
	require.NoError(t, Validate(jobFromYAML(t, twoStepPipeline), nil))

	limited := strings.Replace(twoStepPipeline, "container: {image: produce, command: [produce]}",
		"container: {image: produce, command: [produce], resources: {cpuLimit: 2}}", 1)
	require.ErrorContains(t, Validate(jobFromYAML(t, limited), nil), `task "produce" uses resource requests or limits`)

	pvc := strings.Replace(twoStepPipeline, "container: {image: produce, command: [produce]}",
		"container: {image: argostub/createpvc}", 1)
	require.ErrorContains(t, Validate(jobFromYAML(t, pvc), nil), `task "produce" uses a Kubernetes operation`)

	platform := &pipelinespec.PlatformSpec{Platforms: map[string]*pipelinespec.SinglePlatformSpec{"kubernetes": {
		DeploymentSpec: &pipelinespec.PlatformDeploymentConfig{Executors: map[string]*structpb.Struct{"exec-consume": {}}},
		PipelineConfig: &pipelinespec.PipelineConfig{},
	}}}
	err := Validate(jobFromYAML(t, twoStepPipeline), platform)
	require.ErrorContains(t, err, `task "consume" uses Kubernetes-specific settings`)
	require.ErrorContains(t, err, "pipeline-level Kubernetes settings")
	assert.NotContains(t, err.Error(), `task "produce"`, "a task without Kubernetes settings is not blamed")
}
