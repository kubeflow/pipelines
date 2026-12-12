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

//go:build unix

package subprocess

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/workspace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// requirePythonEnv turns a missing Python into a failure instead of a skip,
// for the CI lane that must not pass without running these tests.
const requirePythonEnv = "KFP_REQUIRE_PYTHON"

// lightweightMarker makes a test script look like the command the KFP SDK
// generates for a lightweight Python component, which is all this executor
// accepts. The tests use shell scripts so that they need no network to
// install the SDK.
const lightweightMarker = "\n" + `# stands in for: printf "%s" "$0" > "$program_path/ephemeral_component.py"; python3 -m kfp.dsl.executor_main --component_module_path "$program_path/ephemeral_component.py"`

type executorFixture struct {
	executor     *Executor
	stagingRoot  string
	artifactRoot string
	identity     runtime.TaskAttemptIdentity
}

func newExecutorFixture(t *testing.T) *executorFixture {
	t.Helper()
	artifactRoot, err := objectstore.SetLocalRoot(filepath.Join(t.TempDir(), "artifacts"))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
	})
	fixture := &executorFixture{
		stagingRoot:  filepath.Join(t.TempDir(), "staging"),
		artifactRoot: artifactRoot,
		identity:     runtime.TaskAttemptIdentity{RunID: "run", TaskID: "task", AttemptID: "attempt-1"},
	}
	probe, err := NewExecutor(Options{StagingRoot: fixture.stagingRoot})
	require.NoError(t, err)
	if err := probe.CheckRequirements(context.Background()); err != nil {
		if os.Getenv(requirePythonEnv) != "" {
			t.Fatalf("%s is set but Python cannot create virtual environments: %v", requirePythonEnv, err)
		}
		t.Skipf("Python cannot create virtual environments: %v", err)
	}
	fixture.executor = fixture.newExecutor(t)
	return fixture
}

// newExecutor returns another Executor over the same staging root, as a
// restarted worker would create.
func (f *executorFixture) newExecutor(t *testing.T) *Executor {
	t.Helper()
	executor, err := NewExecutor(Options{StagingRoot: f.stagingRoot, StopGracePeriod: time.Second})
	require.NoError(t, err)
	require.NoError(t, executor.Start(context.Background()))
	return executor
}

// request builds a task with one output parameter and one output artifact
// that runs script. The script's arguments are the parameter's file and the
// artifact's path.
func (f *executorFixture) request(script string) runtime.TaskExecutionRequest {
	return runtime.TaskExecutionRequest{
		Identity: f.identity,
		Container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
			Image: "python:3.11",
			// The last element is where the SDK's command carries the
			// component's source; the scripts here see it as $0.
			Command: []string{"sh", "-c", script + lightweightMarker, "task"},
			Args: []string{
				"{{$.outputs.parameters['rows'].output_file}}",
				"{{$.outputs.artifacts['model'].path}}",
				"{{$.inputs.parameters['rate']}}",
			},
			Env: []*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{{Name: "STAGE", Value: "training"}},
		},
		ExecutorInput: &pipelinespec.ExecutorInput{
			Inputs: &pipelinespec.ExecutorInput_Inputs{
				ParameterValues: map[string]*structpb.Value{"rate": structpb.NewNumberValue(0.5)},
			},
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				OutputFile: "/tmp/kfp_outputs/output_metadata.json",
				Parameters: map[string]*pipelinespec.ExecutorInput_OutputParameter{"rows": {OutputFile: "/tmp/kfp/outputs/rows"}},
				Artifacts: map[string]*pipelinespec.ArtifactList{"model": {Artifacts: []*pipelinespec.RuntimeArtifact{{
					Name: "model",
					Uri:  "file://" + filepath.ToSlash(f.artifactRoot) + "/run/train/model",
					Type: &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Model"}},
				}}}},
			},
		},
		OutputParameterTypes: map[string]pipelinespec.ParameterType_ParameterTypeEnum{"rows": pipelinespec.ParameterType_NUMBER_INTEGER},
	}
}

func (f *executorFixture) modelPath() string {
	return filepath.Join(f.artifactRoot, "run", "train", "model")
}

func (f *executorFixture) log(t *testing.T, executor *Executor, reference runtime.ExecutionReference) string {
	t.Helper()
	source, err := executor.Logs(context.Background(), reference)
	require.NoError(t, err)
	var log bytes.Buffer
	require.NoError(t, source.Stream(context.Background(), false, &log))
	return log.String()
}

// trainScript writes both outputs and reports which Python it runs with.
const trainScript = `
set -e
rows_file="$1"; model="$2"; rate="$3"
echo "stage=$STAGE rate=$rate"
echo "python=$(command -v python3)"
echo "pip=$(python3 -m pip --version)"
echo "environment=$VIRTUAL_ENV"
echo "temporary=$(python3 -c 'import tempfile; print(tempfile.mkdtemp())')"
echo 3 > "$rows_file"
echo "weights for rate $rate" > "$model"
`

func TestExecutor_RunsATaskInItsOwnEnvironment(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)

	reference, err := fixture.executor.Submit(ctx, fixture.request(trainScript))
	require.NoError(t, err)
	assert.Equal(t, ExecutorType, reference.Executor)
	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v\n%s", result.Failure, fixture.log(t, fixture.executor, reference))

	assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())
	assert.Equal(t, fixture.request("").ExecutorInput.GetOutputs().GetArtifacts()["model"].GetArtifacts()[0].GetUri(),
		result.OutputArtifacts["model"].GetArtifacts()[0].GetUri())
	published, err := os.ReadFile(fixture.modelPath())
	require.NoError(t, err)
	assert.Equal(t, "weights for rate 0.5\n", string(published))

	// Python and pip are the attempt's own: a component's packages are
	// installed there and never into the worker's environment.
	attemptDirectory := fixture.executor.staging.AttemptDirectory(fixture.identity)
	environment := filepath.Join(attemptDirectory, environmentDirectory)
	log := fixture.log(t, fixture.executor, reference)
	// So are the temporary files of whatever honors TMPDIR, which is the
	// component's Python on every system and mktemp on Linux: they go with
	// the attempt.
	_, temporary, found := strings.Cut(log, "temporary=")
	require.True(t, found)
	temporary = strings.SplitN(temporary, "\n", 2)[0]
	assert.True(t, strings.HasPrefix(temporary, filepath.Join(fixture.executor.staging.AttemptDirectory(fixture.identity), temporaryDirectory)+string(filepath.Separator)), temporary)
	assert.DirExists(t, temporary)
	defer func() { assert.NoDirExists(t, temporary, "the task's temporary files outlived the attempt") }()

	assert.Contains(t, log, "stage=training rate=0.5")
	assert.Contains(t, log, "python="+filepath.Join(environment, "bin", "python3"))
	assert.Contains(t, log, "environment="+environment)
	_, pipLine, found := strings.Cut(log, "pip=")
	require.True(t, found)
	assert.Contains(t, strings.SplitN(pipLine, "\n", 2)[0], " from "+environment)
	// The image is not used, and the log says so.
	assert.Contains(t, log, `ignores this component's image "python:3.11"`)

	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
	assert.NoDirExists(t, attemptDirectory)
	assert.FileExists(t, fixture.modelPath(), "cleanup leaves published artifacts alone")
	// Cleanup is idempotent.
	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
}

// nestedEnvironmentScript does what a component compiled with
// pip_install_in_venv does: it installs a package for the task, then runs
// its code in an environment of its own that is to see "the system's"
// packages. In a container those are what was just installed. The module
// stands in for a package, so that the test needs no network.
const nestedEnvironmentScript = `
set -e
rows_file="$1"; model="$2"
site=$(python3 -c 'import sysconfig; print(sysconfig.get_paths()["purelib"])')
echo "value = 7" > "$site/installed_for_the_task.py"
own=$(mktemp -d)
python3 -m venv "$own/venv" --system-site-packages --without-pip
. "$own/venv/bin/activate"
python3 -c 'import installed_for_the_task, sys; print("nested environment sees", installed_for_the_task.value, "from", sys.prefix)'
rm -rf "$own"
echo 3 > "$rows_file"
echo weights > "$model"
`

// Regression: such a component failed with ModuleNotFoundError wherever the
// interpreter the executor is configured with did not itself have the
// package, which is every machine but a developer's.
func TestExecutor_AComponentsOwnEnvironmentSeesTheTasksPackages(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)

	reference, err := fixture.executor.Submit(ctx, fixture.request(nestedEnvironmentScript))
	require.NoError(t, err)
	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	log := fixture.log(t, fixture.executor, reference)
	require.Nil(t, result.Failure, "%+v\n%s", result.Failure, log)
	assert.Contains(t, log, "nested environment sees 7 from ")
	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
}

func TestExecutor_SubmittingAnAttemptAgainDoesNotRunItTwice(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)
	counter := filepath.Join(t.TempDir(), "runs")
	request := fixture.request(`echo ran >> "` + counter + `"; echo 1 > "$1"; echo model > "$2"`)

	first, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err)
	second, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, first, second)

	result, err := fixture.executor.Wait(ctx, first)
	require.NoError(t, err)
	require.Nil(t, result.Failure)
	runs, err := os.ReadFile(counter)
	require.NoError(t, err)
	assert.Equal(t, "ran\n", string(runs))
}

func TestExecutor_AFailingComponentPublishesNothing(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)

	reference, err := fixture.executor.Submit(ctx, fixture.request(`echo model > "$2"; echo "bad input" >&2; exit 7`))
	require.NoError(t, err)
	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.NotNil(t, result.Failure)
	assert.Equal(t, runtime.UserWorkloadFailure, result.Failure.Condition)
	assert.Equal(t, "the component exited with code 7", result.Failure.Message)
	assert.NoFileExists(t, fixture.modelPath())
	// The log outlives the failure, until cleanup.
	assert.Contains(t, fixture.log(t, fixture.executor, reference), "bad input")
}

func TestExecutor_RejectsAComponentThatNeedsItsImage(t *testing.T) {
	fixture := newExecutorFixture(t)
	request := fixture.request("")
	request.Container.Command = []string{"sh", "-c", "echo hello"}

	_, err := fixture.executor.Submit(context.Background(), request)
	require.ErrorContains(t, err, "lightweight Python components only")
	require.ErrorContains(t, err, "use the Docker executor")
	assert.Equal(t, runtime.FatalInfrastructureFailure, runtime.ConditionOf(err))
	assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(fixture.identity))
}

// A component may write an artifact to a path of its own choosing and report
// it. A host process wrote it on this host, where it is read.
func TestExecutor_CollectsAnArtifactFromACustomPath(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)
	custom := filepath.Join(t.TempDir(), "weights")
	request := fixture.request(`set -e
echo 1 > "$1"
echo "custom weights" > "` + custom + `"
printf '{"artifacts":{"model":{"artifacts":[{"custom_path":"` + custom + `"}]}}}' > "$OUTPUT_FILE"`)
	request.Container.Env = append(request.Container.Env, &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{
		Name: "OUTPUT_FILE", Value: fixture.executor.staging.HostPath(fixture.identity, "/tmp/kfp_outputs/output_metadata.json"),
	})

	reference, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err)
	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v\n%s", result.Failure, fixture.log(t, fixture.executor, reference))

	published, err := os.ReadFile(fixture.modelPath())
	require.NoError(t, err)
	assert.Equal(t, "custom weights\n", string(published))
}

func TestExecutor_UsesTheRunsWorkspaceWhereItIs(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)
	provisioner, err := workspace.NewHostDirectory(filepath.Join(t.TempDir(), "workspaces"))
	require.NoError(t, err)
	workspaceReference, err := provisioner.Provision(ctx, runtime.WorkspaceRequest{RunID: "run"})
	require.NoError(t, err)
	attachment, err := provisioner.ResolveAttachment(ctx, workspaceReference, runtime.ExecutionTarget{Executor: ExecutorType})
	require.NoError(t, err)
	directory, err := workspace.HostPath(&attachment)
	require.NoError(t, err)

	// The task is told where the workspace is the way every executor's tasks
	// are: by the path a container has it mounted at. A host process has no
	// mounts, so it must be given the directory itself, and what it reports
	// must be recorded by the mounted path again, for the next task.
	request := fixture.request(`set -e
location="$3"
mkdir -p "$location"
echo shared > "$location/file"
printf '{"parameterValues":{"written":"%s/file"}}' "$location" > "$OUTPUT_FILE"
echo 1 > "$1"; echo model > "$2"`)
	request.Container.Args[2] = "{{$.inputs.parameters['location']}}"
	request.ExecutorInput.Inputs.ParameterValues["location"] = structpb.NewStringValue("/kfp-workspace/data")
	request.ExecutorInput.Outputs.Parameters["written"] = &pipelinespec.ExecutorInput_OutputParameter{OutputFile: "/tmp/kfp/outputs/written"}
	request.OutputParameterTypes["written"] = pipelinespec.ParameterType_STRING
	request.Container.Env = append(request.Container.Env, &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{
		Name: "OUTPUT_FILE", Value: fixture.executor.staging.HostPath(fixture.identity, "/tmp/kfp_outputs/output_metadata.json"),
	})
	request.Workspace = &attachment

	reference, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err)
	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v\n%s", result.Failure, fixture.log(t, fixture.executor, reference))

	shared, err := os.ReadFile(filepath.Join(directory, "data", "file"))
	require.NoError(t, err)
	assert.Equal(t, "shared\n", string(shared))
	assert.Equal(t, "/kfp-workspace/data/file", result.OutputParameters["written"].GetStringValue())

	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
	assert.FileExists(t, filepath.Join(directory, "data", "file"), "the workspace belongs to the run, not the attempt")
}

func processExists(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// waitForFile returns the content of a file the task writes once it runs.
func waitForFile(t *testing.T, path string) string {
	t.Helper()
	var content []byte
	require.Eventually(t, func() bool {
		var err error
		content, err = os.ReadFile(path)
		return err == nil && strings.HasSuffix(string(content), "\n")
	}, 60*time.Second, 20*time.Millisecond)
	return strings.TrimSpace(string(content))
}

func TestExecutor_CancelEndsTheProcessAndWhatItStarted(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)
	childFile := filepath.Join(t.TempDir(), "child")
	// The child ignores the polite signal, as a stuck program would.
	script := `(trap "" TERM; sleep 300) & echo $! > "` + childFile + `"; echo started; wait`

	reference, err := fixture.executor.Submit(ctx, fixture.request(script))
	require.NoError(t, err)
	child, err := strconv.Atoi(waitForFile(t, childFile))
	require.NoError(t, err)
	require.True(t, processExists(child))

	// Its log can be followed while it runs.
	source, err := fixture.executor.Logs(ctx, reference)
	require.NoError(t, err)
	following := make(chan string, 1)
	go func() {
		var log bytes.Buffer
		_ = source.Stream(ctx, true, &log)
		following <- log.String()
	}()

	cancellation, err := fixture.executor.Cancel(ctx, reference)
	require.NoError(t, err)
	assert.Equal(t, runtime.TerminationConfirmed, cancellation.State)
	assert.False(t, processExists(child), "what the task started must not outlive it")

	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.NotNil(t, result.Failure)
	assert.Equal(t, runtime.UserWorkloadFailure, result.Failure.Condition)
	assert.Contains(t, result.Failure.Message, "ended by signal")

	select {
	case log := <-following:
		assert.Contains(t, log, "started")
	case <-time.After(10 * time.Second):
		t.Fatal("following the log did not end with the process")
	}

	// Canceling again, and cleaning up after a cancellation, both work.
	cancellation, err = fixture.executor.Cancel(ctx, reference)
	require.NoError(t, err)
	assert.Equal(t, runtime.TerminationConfirmed, cancellation.State)
	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
}

// Regression: a component can start a process and return without waiting for
// it, as one that starts a server does. In a container that process ends
// when the component does. Here it outlived the task, its cancellation and
// its cleanup.
func TestExecutor_WhatAComponentLeavesRunningEndsWithIt(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)
	childFile := filepath.Join(t.TempDir(), "child")
	script := `(sleep 300) & echo $! > "` + childFile + `"; echo 3 > "$1"; echo weights > "$2"; exit 0`

	reference, err := fixture.executor.Submit(ctx, fixture.request(script))
	require.NoError(t, err)
	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v\n%s", result.Failure, fixture.log(t, fixture.executor, reference))
	assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())
	published, err := os.ReadFile(fixture.modelPath())
	require.NoError(t, err)
	assert.Equal(t, "weights\n", string(published))

	child, err := strconv.Atoi(waitForFile(t, childFile))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	assert.False(t, processExists(child), "what the task left running outlived it")
	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
}

// heldInput is an input artifact that staging cannot finish copying until the
// test releases it: a named pipe, which is read until its writer closes it.
type heldInput struct {
	path   string
	writer *os.File
}

// holdInput gives the request an input artifact whose staging is held.
func (f *executorFixture) holdInput(t *testing.T, request *runtime.TaskExecutionRequest) *heldInput {
	t.Helper()
	held := &heldInput{path: filepath.Join(f.artifactRoot, "run", "upstream", request.Identity.AttemptID)}
	require.NoError(t, os.MkdirAll(filepath.Dir(held.path), 0o755))
	require.NoError(t, syscall.Mkfifo(held.path, 0o644))
	request.ExecutorInput.Inputs.Artifacts = map[string]*pipelinespec.ArtifactList{"data": {Artifacts: []*pipelinespec.RuntimeArtifact{{
		Name: "data",
		Uri:  "file://" + filepath.ToSlash(held.path),
		Type: &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Dataset"}},
	}}}}
	t.Cleanup(held.release)
	return held
}

// waitUntilRead returns once staging reads the input, which it then goes on
// doing until release.
func (h *heldInput) waitUntilRead(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		// Opening a named pipe to write without waiting fails while nobody
		// reads it.
		writer, err := os.OpenFile(h.path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			h.writer = writer
			return
		}
		require.True(t, time.Now().Before(deadline), "staging never read the input: %v", err)
		time.Sleep(20 * time.Millisecond)
	}
}

// release lets staging finish, with an empty input.
func (h *heldInput) release() {
	if h.writer != nil {
		h.writer.Close()
		h.writer = nil
	}
}

type submission struct {
	reference runtime.ExecutionReference
	err       error
}

func (f *executorFixture) submitInBackground(ctx context.Context, request runtime.TaskExecutionRequest) <-chan submission {
	submitted := make(chan submission, 1)
	go func() {
		reference, err := f.executor.Submit(ctx, request)
		submitted <- submission{reference, err}
	}()
	return submitted
}

func received[T any](t *testing.T, from <-chan T) T {
	t.Helper()
	select {
	case value := <-from:
		return value
	case <-time.After(60 * time.Second):
		t.Fatal("the call did not return")
		var zero T
		return zero
	}
}

// Regression: the executor kept its lock while it staged an attempt's
// inputs, which can take as long as downloading them does. Every other call
// waited for it: other runs' submissions, reading a finished task's log,
// cleaning up, and stopping a run, which hung for as long as an object store
// that did not answer.
func TestExecutor_StagingAnAttemptHoldsUpNoOtherAttempt(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)
	executor := fixture.executor

	started := filepath.Join(t.TempDir(), "started")
	running, err := executor.Submit(ctx, fixture.request(`echo yes > "`+started+`"; sleep 300`))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = executor.Cancel(ctx, running) })
	waitForFile(t, started)

	counter := filepath.Join(t.TempDir(), "runs")
	staged := fixture.request(`echo ran >> "` + counter + `"; echo 1 > "$1"; echo model > "$2"`)
	staged.Identity.AttemptID = "attempt-2"
	input := fixture.holdInput(t, &staged)
	first := fixture.submitInBackground(ctx, staged)
	input.waitUntilRead(t)
	// Submitting the attempt again while it is staged starts nothing more.
	second := fixture.submitInBackground(ctx, staged)

	other := fixture.request(`echo 1 > "$1"; echo model > "$2"`)
	other.Identity.AttemptID = "attempt-3"
	var otherReference runtime.ExecutionReference
	calls := map[string]func(){
		"ExecutionEnvironment": func() { assert.NotEmpty(t, executor.ExecutionEnvironment()) },
		"Cancel, Logs and Cleanup of the running attempt": func() {
			cancellation, err := executor.Cancel(ctx, running)
			assert.NoError(t, err)
			assert.Equal(t, runtime.TerminationConfirmed, cancellation.State)
			_, err = executor.Logs(ctx, running)
			assert.NoError(t, err)
			assert.NoError(t, executor.Cleanup(ctx, running))
		},
		"Submit of another attempt": func() {
			var err error
			otherReference, err = executor.Submit(ctx, other)
			assert.NoError(t, err)
		},
	}
	returned := make(chan string, len(calls))
	pending := map[string]bool{}
	for name, call := range calls {
		pending[name] = true
		go func() {
			call()
			returned <- name
		}()
	}
	deadline := time.After(15 * time.Second)
waiting:
	for len(pending) > 0 {
		select {
		case name := <-returned:
			delete(pending, name)
		case <-deadline:
			for name := range pending {
				t.Errorf("%s waited for another attempt's inputs to be staged", name)
			}
			break waiting
		}
	}

	input.release()
	for range pending {
		received(t, returned)
	}
	submitted := received(t, first)
	require.NoError(t, submitted.err)
	again := received(t, second)
	require.NoError(t, again.err)
	assert.Equal(t, submitted.reference, again.reference)
	result, err := executor.Wait(ctx, submitted.reference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v\n%s", result.Failure, fixture.log(t, executor, submitted.reference))
	runs, err := os.ReadFile(counter)
	require.NoError(t, err)
	assert.Equal(t, "ran\n", string(runs), "the attempt ran once")
	_, err = executor.Wait(ctx, otherReference)
	require.NoError(t, err)
}

// An attempt can be canceled before its process starts, while its inputs are
// staged: by giving up its submission, which is how the runtime stops a run
// that is starting a task, or by Cancel. Once staging ends, nothing is
// started, and nothing of the attempt is left.
func TestExecutor_AnAttemptCanceledWhileItIsStagedIsNotStarted(t *testing.T) {
	setUp := func(t *testing.T) (*executorFixture, runtime.TaskExecutionRequest, *heldInput) {
		fixture := newExecutorFixture(t)
		request := fixture.request(`echo 1 > "$1"; echo model > "$2"`)
		return fixture, request, fixture.holdInput(t, &request)
	}

	t.Run("by giving up its submission", func(t *testing.T) {
		fixture, request, input := setUp(t)
		ctx, giveUp := context.WithCancel(context.Background())
		submitted := fixture.submitInBackground(ctx, request)
		input.waitUntilRead(t)
		giveUp()
		input.release()

		result := received(t, submitted)
		require.Error(t, result.err, "the attempt was started after its submission was given up")
		assert.True(t, runtime.ConditionOf(result.err).Terminal(), "nothing was started, which is known: %v", result.err)
		assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(request.Identity))
	})

	t.Run("by Cancel", func(t *testing.T) {
		fixture, request, input := setUp(t)
		ctx := context.Background()
		submitted := fixture.submitInBackground(ctx, request)
		input.waitUntilRead(t)

		// The reference names a process that no longer exists: none of the
		// attempt's own was started yet.
		ended := exec.Command("true")
		require.NoError(t, ended.Run())
		reference, err := fixture.executor.reference(request.Identity, processIdentity{PID: ended.ProcessState.Pid()})
		require.NoError(t, err)
		canceled := make(chan runtime.CancellationResult, 1)
		go func() {
			cancellation, err := fixture.executor.Cancel(ctx, reference)
			assert.NoError(t, err)
			canceled <- cancellation
		}()
		select {
		case cancellation := <-canceled:
			assert.Equal(t, runtime.CancellationResult{State: runtime.TerminationConfirmed, NeverRan: true}, cancellation)
		case <-time.After(15 * time.Second):
			t.Error("Cancel waited for the attempt's inputs to be staged")
			input.release()
			received(t, canceled)
		}
		input.release()

		result := received(t, submitted)
		require.Error(t, result.err, "the attempt was started after it was canceled")
		assert.True(t, runtime.ConditionOf(result.err).Terminal(), "nothing was started, which is known: %v", result.err)
		assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(request.Identity))
		// Nor is it started by a later submission.
		_, err = fixture.executor.Submit(ctx, request)
		require.ErrorContains(t, err, "canceled")
		assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(request.Identity))
		require.NoError(t, fixture.executor.Cleanup(ctx, reference))
	})
}

func TestExecutor_CleanupRefusesARunningAttempt(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)
	reference, err := fixture.executor.Submit(ctx, fixture.request(`sleep 300`))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = fixture.executor.Cancel(ctx, reference) })

	err = fixture.executor.Cleanup(ctx, reference)
	require.ErrorContains(t, err, "still running")
	assert.Equal(t, runtime.ExecutionCleanupError, runtime.ConditionOf(err))
	assert.DirExists(t, fixture.executor.staging.AttemptDirectory(fixture.identity))
}

func TestExecutor_WaitStopsObservingNotTheProcess(t *testing.T) {
	fixture := newExecutorFixture(t)
	started := filepath.Join(t.TempDir(), "started")
	reference, err := fixture.executor.Submit(context.Background(), fixture.request(`echo yes > "`+started+`"; sleep 300`))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = fixture.executor.Cancel(context.Background(), reference) })
	waitForFile(t, started)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = fixture.executor.Wait(ctx, reference)
	require.Error(t, err)
	assert.Equal(t, runtime.ObservationError, runtime.ConditionOf(err))

	var process processIdentity
	process, err = fixture.executor.processOf(reference)
	require.NoError(t, err)
	assert.True(t, processExists(process.PID))
}

// A worker that restarts has none of its predecessor's processes as children:
// it can neither wait for them nor, in general, tell them from unrelated
// processes. The executor says so instead of guessing.
func TestExecutor_AfterAWorkerRestart(t *testing.T) {
	ctx := context.Background()

	t.Run("an attempt that had finished is collected", func(t *testing.T) {
		fixture := newExecutorFixture(t)
		reference, err := fixture.executor.Submit(ctx, fixture.request(trainScript))
		require.NoError(t, err)
		<-fixture.executor.started(fixture.identity).done

		restarted := fixture.newExecutor(t)
		result, err := restarted.Wait(ctx, reference)
		require.NoError(t, err)
		require.Nil(t, result.Failure)
		assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())
		assert.Contains(t, fixture.log(t, restarted, reference), "stage=training")

		cancellation, err := restarted.Cancel(ctx, reference)
		require.NoError(t, err)
		assert.Equal(t, runtime.TerminationConfirmed, cancellation.State)
		require.NoError(t, restarted.Cleanup(ctx, reference))
	})

	t.Run("a running attempt is neither waited for nor started again, and can be ended", func(t *testing.T) {
		fixture := newExecutorFixture(t)
		started := filepath.Join(t.TempDir(), "started")
		request := fixture.request(`echo yes > "` + started + `"; sleep 300`)
		reference, err := fixture.executor.Submit(ctx, request)
		require.NoError(t, err)
		waitForFile(t, started)
		process, err := fixture.executor.processOf(reference)
		require.NoError(t, err)
		// The predecessor is still this test process, so its child is
		// reaped here once it ends.
		t.Cleanup(func() { <-fixture.executor.started(fixture.identity).done })

		restarted := fixture.newExecutor(t)
		_, err = restarted.Wait(ctx, reference)
		require.ErrorContains(t, err, "is unknown")
		assert.Equal(t, runtime.ObservationError, runtime.ConditionOf(err))

		_, err = restarted.Submit(ctx, request)
		require.ErrorContains(t, err, "cannot resume it")
		assert.Equal(t, runtime.UncertainSubmission, runtime.ConditionOf(err))
		assert.True(t, processExists(process.PID), "nothing was done to the running process")

		// The recorded start time shows the process is the attempt's, so it
		// may be ended.
		cancellation, err := restarted.Cancel(ctx, reference)
		require.NoError(t, err)
		assert.Equal(t, runtime.TerminationConfirmed, cancellation.State)
		require.Eventually(t, func() bool { return !groupAlive(process.PID) }, 10*time.Second, 20*time.Millisecond)
		// A worker that restarted has no predecessor left. Here the
		// predecessor is this test process, and it records the outcome of the
		// process that was just ended: that is waited for, so that it does
		// not write into the directory while the cleanup removes it.
		<-fixture.executor.started(fixture.identity).done
		require.NoError(t, restarted.Cleanup(ctx, reference))
	})

	t.Run("a process that cannot be shown to be the attempt's is left alone", func(t *testing.T) {
		fixture := newExecutorFixture(t)
		started := filepath.Join(t.TempDir(), "started")
		reference, err := fixture.executor.Submit(ctx, fixture.request(`echo yes > "`+started+`"; sleep 300`))
		require.NoError(t, err)
		waitForFile(t, started)
		t.Cleanup(func() { _, _ = fixture.executor.Cancel(ctx, reference) })
		process, err := fixture.executor.processOf(reference)
		require.NoError(t, err)

		// As if the operating system had given the ID to another process.
		process.StartedAt = "Thu Jan  1 00:00:00 1970"
		reused, err := fixture.executor.reference(fixture.identity, process)
		require.NoError(t, err)

		restarted := fixture.newExecutor(t)
		cancellation, err := restarted.Cancel(ctx, reused)
		require.ErrorContains(t, err, "end it manually")
		assert.Equal(t, runtime.TerminationUnknown, cancellation.State)
		assert.True(t, processExists(process.PID))
	})
}

func TestExecutor_AnEnvironmentThatCannotBeCreatedIsNotTheComponentsFailure(t *testing.T) {
	ctx := context.Background()
	fixture := newExecutorFixture(t)
	// Passes the requirements check, then fails to create an environment.
	python := filepath.Join(t.TempDir(), "python3")
	require.NoError(t, os.WriteFile(python, []byte("#!/bin/sh\nif [ \"$1\" = \"-c\" ]; then exit 0; fi\necho 'no space left on device' >&2\nexit 1\n"), 0o755))
	executor, err := NewExecutor(Options{StagingRoot: fixture.stagingRoot, Python: python})
	require.NoError(t, err)
	require.NoError(t, executor.Start(ctx))

	reference, err := executor.Submit(ctx, fixture.request(trainScript))
	require.NoError(t, err)
	result, err := executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.NotNil(t, result.Failure)
	assert.Equal(t, runtime.RetryableInfrastructureFailure, result.Failure.Condition)
	assert.Contains(t, result.Failure.Message, "virtual environment")
	assert.Contains(t, fixture.log(t, executor, reference), "no space left on device")
	assert.NoFileExists(t, fixture.modelPath())
}

// A component runs with the interpreter the executor was given, whatever its
// image says, so what it computes depends on that interpreter. The executor
// names it, version included, for the runtime to keep cached results of one
// interpreter from being reused under another: an installation restarted
// after a Python upgrade, or with another interpreter selected.
func TestExecutor_NamesTheInterpreterItsTasksRunWith(t *testing.T) {
	interpreter := func(implementation, version string) string {
		// Stands in for a Python of that version: it answers the one
		// question the executor asks of an interpreter before it uses it.
		path := filepath.Join(t.TempDir(), "python3")
		script := "#!/bin/sh\necho 'a warning that some interpreters print first'\necho '" + implementation + " " + version + "'\n"
		require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
		return path
	}
	environment := func(python string) string {
		executor, err := NewExecutor(Options{StagingRoot: t.TempDir(), Python: python})
		require.NoError(t, err)
		assert.Empty(t, executor.ExecutionEnvironment(), "an interpreter is named before it was asked")
		require.NoError(t, executor.Start(context.Background()))
		return executor.ExecutionEnvironment()
	}

	before := environment(interpreter("cpython", "3.11.9"))
	assert.Equal(t, "cpython 3.11.9", before)
	assert.Equal(t, before, environment(interpreter("cpython", "3.11.9")), "the same interpreter is another environment after a restart")
	assert.NotEqual(t, before, environment(interpreter("cpython", "3.12.1")), "a restart with another Python version keeps the environment's name")
	assert.NotEqual(t, before, environment(interpreter("pypy", "3.11.9")))

	// The real one says what it is.
	real, err := NewExecutor(Options{StagingRoot: t.TempDir()})
	require.NoError(t, err)
	require.NoError(t, real.Start(context.Background()))
	assert.Regexp(t, `^[a-z]+ 3\.\d+\.\d+$`, real.ExecutionEnvironment())
}

func TestExecutor_RequiresAPythonThatCanCreateEnvironments(t *testing.T) {
	executor, err := NewExecutor(Options{StagingRoot: t.TempDir(), Python: filepath.Join(t.TempDir(), "absent-python")})
	require.NoError(t, err)
	err = executor.Start(context.Background())
	require.ErrorContains(t, err, "cannot create virtual environments")
	require.ErrorContains(t, err, "python3-venv")
}

func TestExecutor_ValidatesItsOptionsAndReferences(t *testing.T) {
	_, err := NewExecutor(Options{StagingRoot: "relative"})
	require.ErrorContains(t, err, "not an absolute path")
	zero := 0
	_, err = NewExecutor(Options{StagingRoot: t.TempDir(), MaxActiveTasks: &zero})
	require.Error(t, err)

	executor, err := NewExecutor(Options{StagingRoot: t.TempDir()})
	require.NoError(t, err)
	foreign := runtime.ExecutionReference{Executor: "docker", Version: 1, Data: []byte(`{"containerId":"abc"}`)}
	_, err = executor.Wait(context.Background(), foreign)
	require.ErrorContains(t, err, "was not issued by subprocess/v1")
	// No containers, no limits, no recovery; a host directory is the one
	// kind of workspace a host process can use.
	assert.Equal(t, runtime.ExecutorCapabilities{SupportedWorkspaceProvisioners: []string{"host-directory"}}, executor.Capabilities())
}

func TestProcessEnvironment(t *testing.T) {
	request := runtime.TaskExecutionRequest{Container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Env: []*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{{Name: "STAGE", Value: "training"}, {Name: "HOME", Value: "/component/home"}},
	}}
	environment := processEnvironment([]string{"PATH=/usr/bin:/bin", "HOME=/home/me", "PYTHONHOME=/opt/python", "EMPTY="}, "/staging/attempt/venv", request)
	assert.Equal(t, []string{
		"PATH=/staging/attempt/venv/bin:/usr/bin:/bin",
		// The component's own variables win.
		"HOME=/component/home",
		"EMPTY=",
		"VIRTUAL_ENV=/staging/attempt/venv",
		"PIP_DISABLE_PIP_VERSION_CHECK=1",
		"TMPDIR=/staging/attempt/tmp",
		"STAGE=training",
	}, environment)

	// A component may set PATH. Its directories are searched after the
	// attempt's environment, whose python3 and pip must stay the ones used.
	request.Container.Env = []*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{{Name: "PATH", Value: "/opt/tools:/usr/bin"}}
	environment = processEnvironment([]string{"PATH=/usr/bin:/bin"}, "/staging/attempt/venv", request)
	assert.Equal(t, "PATH=/staging/attempt/venv/bin:/opt/tools:/usr/bin", environment[0], "the component's PATH hid the attempt's Python")
}
