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

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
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

// executorFixture is a started Executor with a local artifact root.
type executorFixture struct {
	executor     *Executor
	stagingRoot  string
	artifactRoot string
	rootURI      string
}

func newExecutorFixture(t *testing.T) (*executorFixture, runtime.TaskAttemptIdentity) {
	t.Helper()
	_, identity := newTestEngine(t)
	artifactRoot, err := objectstore.SetLocalRoot(filepath.Join(t.TempDir(), "artifacts"))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
	})
	fixture := &executorFixture{
		stagingRoot:  filepath.Join(t.TempDir(), "staging"),
		artifactRoot: artifactRoot,
		rootURI:      "file://" + filepath.ToSlash(artifactRoot),
	}
	fixture.executor = fixture.newExecutor(t)
	return fixture, identity
}

// newExecutor returns another Executor on the same staging root, as after a
// restart.
func (f *executorFixture) newExecutor(t *testing.T) *Executor {
	t.Helper()
	executor, err := NewExecutor(Options{StagingRoot: f.stagingRoot, StopGracePeriod: time.Second})
	require.NoError(t, err)
	require.NoError(t, executor.Start(context.Background()))
	return executor
}

// request builds a task with a dataset and a parameter as inputs, and a
// parameter and a model as outputs.
func (f *executorFixture) request(t *testing.T, identity runtime.TaskAttemptIdentity, script string) runtime.TaskExecutionRequest {
	t.Helper()
	datasetPath := filepath.Join(f.artifactRoot, "pipeline", "run", "ingest", "dataset")
	require.NoError(t, os.MkdirAll(filepath.Dir(datasetPath), 0o755))
	require.NoError(t, os.WriteFile(datasetPath, []byte("1\n2\n3\n"), 0o644))
	taskURI := f.rootURI + "/pipeline/run/train-" + identity.AttemptID

	return runtime.TaskExecutionRequest{
		Identity: identity,
		Container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
			Image:   testImage,
			Command: []string{"sh", "-c", script},
			Args: []string{
				"train",
				"{{$.inputs.artifacts['dataset'].path}}",
				"{{$.inputs.parameters['rate']}}",
				"{{$.outputs.parameters['rows'].output_file}}",
				"{{$.outputs.artifacts['model'].path}}",
			},
			Env: []*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{{Name: "STAGE", Value: "training"}},
		},
		ExecutorInput: &pipelinespec.ExecutorInput{
			Inputs: &pipelinespec.ExecutorInput_Inputs{
				ParameterValues: map[string]*structpb.Value{"rate": structpb.NewNumberValue(0.5)},
				Artifacts: map[string]*pipelinespec.ArtifactList{"dataset": {Artifacts: []*pipelinespec.RuntimeArtifact{{
					Name: "dataset",
					Uri:  f.rootURI + "/pipeline/run/ingest/dataset",
					Type: &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Dataset"}},
				}}}},
			},
			Outputs: &pipelinespec.ExecutorInput_Outputs{
				OutputFile: "/tmp/kfp_outputs/output_metadata.json",
				Parameters: map[string]*pipelinespec.ExecutorInput_OutputParameter{"rows": {OutputFile: "/tmp/kfp/outputs/rows"}},
				Artifacts: map[string]*pipelinespec.ArtifactList{"model": {Artifacts: []*pipelinespec.RuntimeArtifact{{
					Name: "model",
					Uri:  taskURI + "/model",
					Type: &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Model"}},
				}}}},
			},
		},
		OutputParameterTypes: map[string]pipelinespec.ParameterType_ParameterTypeEnum{"rows": pipelinespec.ParameterType_NUMBER_INTEGER},
	}
}

// trainScript counts the dataset's rows, writes a model and reports its
// metadata. It gets its output file from the executor input, like real
// components.
const trainScript = `
set -e
dataset="$1"; rate="$2"; rows_file="$3"; model="$4"; output_file=/tmp/kfp_outputs/output_metadata.json
echo "stage=$STAGE rate=$rate"
wc -l < "$dataset" | tr -d ' ' > "$rows_file"
mkdir -p "$model"
echo "weights for rate $rate" > "$model/weights"
echo ran >> "$model/runs"
printf '{"artifacts":{"model":{"artifacts":[{"uri":"%s","metadata":{"framework":"none"}}]}}}' "$model" > "$output_file"
`

func TestExecutor_RunsATaskAndPublishesItsOutputs(t *testing.T) {
	ctx := context.Background()
	fixture, identity := newExecutorFixture(t)
	request := fixture.request(t, identity, trainScript)

	reference, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, ExecutorType, reference.Executor)
	assert.Equal(t, identity, reference.Identity)

	// A repeated submission of the attempt neither fails nor reruns it.
	again, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, reference, again)

	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v", result.Failure)
	require.NoError(t, result.Validate())
	assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())

	model := result.OutputArtifacts["model"].GetArtifacts()[0]
	modelURI := request.ExecutorInput.GetOutputs().GetArtifacts()["model"].GetArtifacts()[0].GetUri()
	assert.Equal(t, modelURI, model.GetUri(), "the durable URI is reported, not the container's path")
	assert.Equal(t, "none", model.GetMetadata().GetFields()["framework"].GetStringValue())

	published := filepath.FromSlash(modelURI[len("file://"):])
	weights, err := os.ReadFile(filepath.Join(published, "weights"))
	require.NoError(t, err)
	assert.Equal(t, "weights for rate 0.5\n", string(weights))
	runs, err := os.ReadFile(filepath.Join(published, "runs"))
	require.NoError(t, err)
	assert.Equal(t, "ran\n", string(runs), "the component ran exactly once")

	source, err := fixture.executor.Logs(ctx, reference)
	require.NoError(t, err)
	assert.Equal(t, identity, source.Identity())
	var logs bytes.Buffer
	require.NoError(t, source.Stream(ctx, false, &logs))
	assert.Contains(t, logs.String(), "stage=training rate=0.5")

	// Waiting again, as after a restart, collects the same result.
	repeated, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.Nil(t, repeated.Failure)
	assert.Equal(t, float64(3), repeated.OutputParameters["rows"].GetNumberValue())

	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
	require.NoError(t, fixture.executor.Cleanup(ctx, reference), "cleanup is idempotent")
	assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(identity))
	assert.FileExists(t, filepath.Join(published, "weights"), "cleanup keeps published artifacts")
	recovered, err := fixture.executor.Recover(ctx, identity, nil)
	require.NoError(t, err)
	assert.Equal(t, runtime.RecoveryStopped, recovered.State)
}

func TestExecutor_ClassifiesFailures(t *testing.T) {
	ctx := context.Background()
	for name, test := range map[string]struct {
		script string
		want   runtime.FailureCondition
	}{
		"nonzero exit":               {"exit 7", runtime.UserWorkloadFailure},
		"missing output parameter":   {`mkdir -p "$4"`, runtime.InvalidDeclaredOutput},
		"malformed output parameter": {`echo many > "$3"; mkdir -p "$4"`, runtime.InvalidDeclaredOutput},
		"missing output artifact":    {`echo 3 > "$3"`, runtime.InvalidDeclaredOutput},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, identity := newExecutorFixture(t)
			request := fixture.request(t, identity, test.script)
			reference, err := fixture.executor.Submit(ctx, request)
			require.NoError(t, err)

			result, err := fixture.executor.Wait(ctx, reference)
			require.NoError(t, err)
			require.NotNil(t, result.Failure)
			assert.Equal(t, test.want, result.Failure.Condition, result.Failure.Message)

			// A failed attempt publishes nothing.
			modelURI := request.ExecutorInput.GetOutputs().GetArtifacts()["model"].GetArtifacts()[0].GetUri()
			assert.NoDirExists(t, filepath.FromSlash(modelURI[len("file://"):]))
			require.NoError(t, fixture.executor.Cleanup(ctx, reference))
		})
	}
}

func TestExecutor_RecoversAnAttemptAfterRestart(t *testing.T) {
	ctx := context.Background()
	fixture, identity := newExecutorFixture(t)
	request := fixture.request(t, identity, "sleep 2\n"+trainScript)
	_, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err)
	require.NoError(t, fixture.executor.Shutdown(ctx))

	// The restarted worker never recorded the reference.
	restarted := fixture.newExecutor(t)
	recovered, err := restarted.Recover(ctx, identity, nil)
	require.NoError(t, err)
	require.Equal(t, runtime.RecoveryRunning, recovered.State)
	require.NotNil(t, recovered.Reference)

	result, err := restarted.Wait(ctx, *recovered.Reference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v", result.Failure)
	assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())
	modelURI := request.ExecutorInput.GetOutputs().GetArtifacts()["model"].GetArtifacts()[0].GetUri()
	runs, err := os.ReadFile(filepath.Join(filepath.FromSlash(modelURI[len("file://"):]), "runs"))
	require.NoError(t, err)
	assert.Equal(t, "ran\n", string(runs), "recovery must not rerun the component")
	require.NoError(t, restarted.Cleanup(ctx, *recovered.Reference))
}

func TestExecutor_CancelStopsTheContainerAndKeepsItsLogs(t *testing.T) {
	ctx := context.Background()
	fixture, identity := newExecutorFixture(t)
	reference, err := fixture.executor.Submit(ctx, fixture.request(t, identity, "echo started; sleep 300"))
	require.NoError(t, err)

	cancellation, err := fixture.executor.Cancel(ctx, reference)
	require.NoError(t, err)
	assert.Equal(t, runtime.TerminationConfirmed, cancellation.State)
	cancellation, err = fixture.executor.Cancel(ctx, reference)
	require.NoError(t, err, "cancel is idempotent")
	assert.Equal(t, runtime.TerminationConfirmed, cancellation.State)

	source, err := fixture.executor.Logs(ctx, reference)
	require.NoError(t, err)
	var logs bytes.Buffer
	require.NoError(t, source.Stream(ctx, false, &logs))
	assert.Contains(t, logs.String(), "started")

	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.NotNil(t, result.Failure)
	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
}

// Artifacts at custom paths are copied out of the container.
func TestExecutor_CollectsAnArtifactFromACustomPath(t *testing.T) {
	ctx := context.Background()
	fixture, identity := newExecutorFixture(t)
	script := `set -e
echo 1 > "$3"
mkdir -p /opt/models
echo "custom weights" > /opt/models/weights
printf '{"artifacts":{"model":{"artifacts":[{"custom_path":"/opt/models/weights"}]}}}' > /tmp/kfp_outputs/output_metadata.json`
	request := fixture.request(t, identity, script)

	reference, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err)
	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v", result.Failure)

	published, err := os.ReadFile(filepath.Join(fixture.artifactRoot, "pipeline", "run", "train-"+identity.AttemptID, "model"))
	require.NoError(t, err)
	assert.Equal(t, "custom weights\n", string(published))
	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
}

func TestExecutor_MountsTheRunsWorkspace(t *testing.T) {
	ctx := context.Background()
	fixture, identity := newExecutorFixture(t)
	provisioner, err := workspace.NewHostDirectory(filepath.Join(t.TempDir(), "workspaces"))
	require.NoError(t, err)
	reference, err := provisioner.Provision(ctx, runtime.WorkspaceRequest{RunID: identity.RunID})
	require.NoError(t, err)
	attachment, err := provisioner.ResolveAttachment(ctx, reference, runtime.ExecutionTarget{Executor: ExecutorType})
	require.NoError(t, err)
	directory, err := workspace.HostPath(&attachment)
	require.NoError(t, err)
	// What an earlier task of the run left in the workspace.
	require.NoError(t, os.WriteFile(filepath.Join(directory, "from-earlier-task"), []byte("shared"), 0o644))

	// The script uses the workspace and produces its declared outputs.
	script := `set -e
cat /kfp-workspace/from-earlier-task
echo "from this task" > /kfp-workspace/from-this-task
echo 1 > "$3"; mkdir -p "$4"; echo weights > "$4/weights"`
	request := fixture.request(t, identity, script)
	request.Workspace = &attachment

	executionReference, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err)
	result, err := fixture.executor.Wait(ctx, executionReference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v", result.Failure)

	written, err := os.ReadFile(filepath.Join(directory, "from-this-task"))
	require.NoError(t, err)
	assert.Equal(t, "from this task\n", string(written))

	// Releasing the attempt leaves the workspace to the run's other tasks.
	require.NoError(t, fixture.executor.Cleanup(ctx, executionReference))
	assert.FileExists(t, filepath.Join(directory, "from-this-task"))
}

func TestExecutor_RejectsWorkItCannotRun(t *testing.T) {
	ctx := context.Background()
	fixture, identity := newExecutorFixture(t)

	empty := fixture.request(t, identity, "true")
	empty.Container = nil
	_, err := fixture.executor.Submit(ctx, empty)
	assert.Equal(t, runtime.FatalInfrastructureFailure, runtime.ConditionOf(err))

	// A workspace that is not a directory on this host cannot be mounted.
	workspace := fixture.request(t, identity, "true")
	workspace.Workspace = &runtime.WorkspaceAttachment{Provisioner: "pvc", Version: 1}
	_, err = fixture.executor.Submit(ctx, workspace)
	require.ErrorContains(t, err, "is not a host directory")
	assert.Equal(t, runtime.FatalInfrastructureFailure, runtime.ConditionOf(err))

	// An attempt ID that is not a plain name is refused, and nothing outside
	// the root is touched.
	beside := filepath.Join(filepath.Dir(fixture.stagingRoot), "escape")
	require.NoError(t, os.MkdirAll(beside, 0o700))
	unsafeIdentity := fixture.request(t, identity, "true")
	unsafeIdentity.Identity.AttemptID = "../escape"
	_, err = fixture.executor.Submit(ctx, unsafeIdentity)
	assert.Equal(t, runtime.FatalInfrastructureFailure, runtime.ConditionOf(err))
	assert.DirExists(t, beside, "a refused attempt ID must not remove a directory outside the staging root")

	require.NoError(t, fixture.executor.Shutdown(ctx))
	_, err = fixture.executor.Submit(ctx, fixture.request(t, identity, "true"))
	assert.Equal(t, runtime.RetryableInfrastructureFailure, runtime.ConditionOf(err))

	// None of the rejected requests launched or staged anything.
	found, err := fixture.executor.engine.Find(ctx, identity)
	require.NoError(t, err)
	assert.Nil(t, found)
	assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(identity))

	foreign := runtime.ExecutionReference{Executor: "kubernetes", Version: 1, Identity: identity}
	_, err = fixture.executor.Wait(ctx, foreign)
	require.ErrorContains(t, err, "was not issued by docker")
}

func TestNewExecutor_ValidatesOptions(t *testing.T) {
	_, err := NewExecutor(Options{StagingRoot: "relative"})
	require.ErrorContains(t, err, "is not an absolute path")
	zero := 0
	_, err = NewExecutor(Options{StagingRoot: t.TempDir(), MaxActiveTasks: &zero})
	require.ErrorContains(t, err, "positive value")

	limit := 4
	executor, err := NewExecutor(Options{StagingRoot: t.TempDir(), MaxActiveTasks: &limit})
	require.NoError(t, err)
	assert.Equal(t, 4, *executor.Capacity().MaxActiveTasks)
	require.NoError(t, executor.Capabilities().Validate())
	assert.True(t, executor.Capabilities().RecoverLostTasks)
	assert.False(t, executor.Capabilities().SupportsMultiUser)
}

// On Linux, a root container's private files are unreadable to the worker, so
// they are read through the container. On macOS this passes either way.
func TestExecutor_CollectsOutputsOnlyTheContainersUserCanRead(t *testing.T) {
	ctx := context.Background()

	t.Run("an output parameter, the executor output file and an artifact directory", func(t *testing.T) {
		fixture, identity := newExecutorFixture(t)
		script := `set -e
umask 077
echo 3 > "$3"
mkdir -p "$4/nested"
echo "private weights" > "$4/nested/weights"
printf '{"artifacts":{"model":{"artifacts":[{"metadata":{"framework":"none"}}]}}}' > /tmp/kfp_outputs/output_metadata.json`
		request := fixture.request(t, identity, script)

		reference, err := fixture.executor.Submit(ctx, request)
		require.NoError(t, err)
		for range 2 {
			// Twice: collection can be repeated after a restart.
			result, err := fixture.executor.Wait(ctx, reference)
			require.NoError(t, err)
			require.Nil(t, result.Failure, "%+v", result.Failure)
			assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())
			assert.Equal(t, "none", result.OutputArtifacts["model"].GetArtifacts()[0].GetMetadata().GetFields()["framework"].GetStringValue())
		}
		published, err := os.ReadFile(filepath.Join(fixture.artifactRoot, "pipeline", "run", "train-"+identity.AttemptID, "model", "nested", "weights"))
		require.NoError(t, err)
		assert.Equal(t, "private weights\n", string(published))

		require.NoError(t, fixture.executor.Cleanup(ctx, reference))
		assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(identity))
	})

	t.Run("an artifact that is a link to a file beside it", func(t *testing.T) {
		fixture, identity := newExecutorFixture(t)
		script := `set -e
umask 077
echo 3 > "$3"
echo "private weights" > "$4.real"
ln -s "$(basename "$4").real" "$4"`
		request := fixture.request(t, identity, script)

		reference, err := fixture.executor.Submit(ctx, request)
		require.NoError(t, err)
		result, err := fixture.executor.Wait(ctx, reference)
		require.NoError(t, err)
		require.Nil(t, result.Failure, "%+v", result.Failure)
		published, err := os.ReadFile(filepath.Join(fixture.artifactRoot, "pipeline", "run", "train-"+identity.AttemptID, "model"))
		require.NoError(t, err)
		assert.Equal(t, "private weights\n", string(published))
		require.NoError(t, fixture.executor.Cleanup(ctx, reference))
	})
}

// Files the worker may not delete are deleted from a container.
func TestExecutor_EmptyDirectoryRemovesWhatContainersLeft(t *testing.T) {
	ctx := context.Background()
	engine, identity := newTestEngine(t)
	fixture, _ := newExecutorFixture(t)
	shared := t.TempDir()
	created, err := engine.Create(ctx, ContainerSpec{
		Identity: identity,
		Image:    testImage,
		Command:  []string{"sh", "-c", "mkdir -p /workspace/data/.cache && echo x > /workspace/data/test_file.txt && echo y > /workspace/data/.cache/entry && chmod -R go-rwx /workspace/data"},
		Mounts:   []Mount{{HostPath: shared, ContainerPath: "/workspace"}},
	})
	require.NoError(t, err)
	require.NoError(t, engine.Start(ctx, created.ID))
	finished, err := engine.Wait(ctx, created.ID)
	require.NoError(t, err)
	require.Zero(t, finished.ExitCode)

	// No image is recorded for this directory, so a local one is used.
	require.NoError(t, fixture.executor.EmptyDirectory(ctx, shared))

	remaining, err := os.ReadDir(shared)
	require.NoError(t, err)
	assert.Empty(t, remaining)
}

// Staged files are removed even if the container is already gone.
func TestExecutor_CleanupRemovesStagedFilesOfAContainerThatIsGone(t *testing.T) {
	ctx := context.Background()
	fixture, identity := newExecutorFixture(t)
	reference, err := fixture.executor.Submit(ctx, fixture.request(t, identity, trainScript))
	require.NoError(t, err)
	_, err = fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	directory := fixture.executor.staging.AttemptDirectory(identity)
	require.DirExists(t, directory)
	containerID, err := fixture.executor.containerID(reference)
	require.NoError(t, err)
	require.NoError(t, fixture.executor.engine.Remove(ctx, containerID))

	recovered, err := fixture.executor.Recover(ctx, identity, &reference)
	require.NoError(t, err)
	require.Equal(t, runtime.RecoveryStopped, recovered.State)
	require.NoError(t, fixture.executor.Cleanup(ctx, reference))
	assert.NoDirExists(t, directory)
}

// Locate must not start a container that was never started, so that it can be
// removed for a stopped run.
func TestExecutor_LocateDoesNotStartAContainerThatWasOnlyCreated(t *testing.T) {
	ctx := context.Background()
	fixture, identity := newExecutorFixture(t)
	marker := filepath.Join(t.TempDir(), "ran")
	shared := filepath.Dir(marker)
	require.NoError(t, os.Chmod(shared, 0o777))
	created, err := fixture.executor.engine.Create(ctx, ContainerSpec{
		Identity: identity,
		Image:    testImage,
		Command:  []string{"sh", "-c", "touch /shared/ran"},
		Mounts:   []Mount{{HostPath: shared, ContainerPath: "/shared"}},
	})
	require.NoError(t, err)

	located, err := fixture.executor.Locate(ctx, identity, nil)
	require.NoError(t, err)
	require.Equal(t, runtime.RecoveryRunning, located.State)
	require.NotNil(t, located.Reference)
	state, err := fixture.executor.engine.Inspect(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, statusCreated, state.Status, "looking for the container started it")

	// Stopping it removes it, and its command never ran.
	cancellation, err := fixture.executor.Cancel(ctx, *located.Reference)
	require.NoError(t, err)
	assert.Equal(t, runtime.TerminationConfirmed, cancellation.State)
	state, err = fixture.executor.engine.Inspect(ctx, created.ID)
	require.NoError(t, err)
	assert.Nil(t, state)
	assert.NoFileExists(t, marker)
}

// A failed submission removes its staged files: nothing refers to them later.
func TestExecutor_AFailedSubmissionLeavesNoStagedFiles(t *testing.T) {
	ctx := context.Background()
	fixture, identity := newExecutorFixture(t)
	request := fixture.request(t, identity, trainScript)
	request.Container.Image = "registry.invalid/no-such-image:1"

	_, err := fixture.executor.Submit(ctx, request)

	require.Error(t, err)
	assert.Equal(t, runtime.RetryableInfrastructureFailure, runtime.ConditionOf(err))
	assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(identity), "the staged files of an attempt that was never launched were left")
}

// A container that cannot start is the attempt's result, not an unknown
// submission.
func TestExecutor_FailsATaskWhoseContainerCannotBeStarted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	fixture, identity := newExecutorFixture(t)
	request := fixture.request(t, identity, "true")
	request.Container.Command = []string{"no-such-command"}

	reference, err := fixture.executor.Submit(ctx, request)
	require.NoError(t, err, "a start that Docker refused was reported as a submission of unknown outcome")
	result, err := fixture.executor.Wait(ctx, reference)
	require.NoError(t, err)
	require.NotNil(t, result.Failure)
	assert.Equal(t, runtime.UserWorkloadFailure, result.Failure.Condition)
	assert.Contains(t, result.Failure.Message, "the container could not be started")
	assert.Contains(t, result.Failure.Message, "no-such-command", "Docker's reason is what tells the user what to change")

	// A restarted worker does not start it again.
	restarted := fixture.newExecutor(t)
	recovered, err := restarted.Recover(ctx, identity, nil)
	require.NoError(t, err, "the container that cannot start was started again")
	require.Equal(t, runtime.RecoveryRunning, recovered.State)
	require.NotNil(t, recovered.Reference)
	result, err = restarted.Wait(ctx, *recovered.Reference)
	require.NoError(t, err)
	require.NotNil(t, result.Failure)
	assert.Contains(t, result.Failure.Message, "no-such-command")

	// It has a log, which is empty, and is cleaned up like any other.
	logs, err := restarted.Logs(ctx, *recovered.Reference)
	require.NoError(t, err)
	var log bytes.Buffer
	require.NoError(t, logs.Stream(ctx, false, &log))
	require.NoError(t, restarted.Cleanup(ctx, *recovered.Reference))
	found, err := restarted.engine.Find(ctx, identity)
	require.NoError(t, err)
	assert.Nil(t, found)
}

// A start abandoned by a stopping worker leaves "context canceled" and exit
// code 128. The next worker starts the container.
func TestExecutor_StartsAContainerWhoseStartWasGivenUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	fixture, identity := newExecutorFixture(t)
	request := fixture.request(t, identity, trainScript)

	// The first worker stops between creating the container and starting it.
	run := fixture.executor.engine.run
	fixture.executor.engine.run = func(ctx context.Context, env []string, stdout, stderr io.Writer, args ...string) error {
		if args[0] == "start" {
			return context.Canceled
		}
		return run(ctx, env, stdout, stderr, args...)
	}
	_, err := fixture.executor.Submit(ctx, request)
	require.Error(t, err)
	require.Equal(t, runtime.UncertainSubmission, runtime.ConditionOf(err))

	// Report the abandoned start until the container is started again.
	restarted := fixture.newExecutor(t)
	run = restarted.engine.run
	started := false
	restarted.engine.run = func(ctx context.Context, env []string, stdout, stderr io.Writer, args ...string) error {
		if args[0] == "start" {
			started = true
		}
		if args[0] != "inspect" || started {
			return run(ctx, env, stdout, stderr, args...)
		}
		var output bytes.Buffer
		if err := run(ctx, env, &output, stderr, args...); err != nil {
			return err
		}
		var inspected []map[string]any
		if err := json.Unmarshal(output.Bytes(), &inspected); err != nil {
			return err
		}
		state := inspected[0]["State"].(map[string]any)
		if state["Status"] == statusCreated {
			state["Error"] = "Canceled: context canceled"
			state["ExitCode"] = 128
		}
		return json.NewEncoder(stdout).Encode(inspected)
	}

	recovered, err := restarted.Recover(ctx, identity, nil)
	require.NoError(t, err)
	require.Equal(t, runtime.RecoveryRunning, recovered.State)
	require.NotNil(t, recovered.Reference)
	result, err := restarted.Wait(ctx, *recovered.Reference)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "a start that was given up was taken for a container that cannot start: %+v", result.Failure)
	assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())
	require.NoError(t, restarted.Cleanup(ctx, *recovered.Reference))
}

// A submission canceled during an image pull ends at once. Nothing was
// launched, and its staged files are removed.
func TestExecutor_ASubmissionGivenUpWhileItsImageIsPulledLaunchesNothing(t *testing.T) {
	fixture, identity := newExecutorFixture(t)
	request := fixture.request(t, identity, "true")
	// An unresponsive registry, so that the pull neither succeeds nor fails.
	request.Container.Image = "10.255.255.1:5000/kfp-test/never-pulled:1"
	ctx, giveUp := context.WithCancel(context.Background())
	time.AfterFunc(time.Second, giveUp)
	defer giveUp()

	began := time.Now()
	_, err := fixture.executor.Submit(ctx, request)

	require.Error(t, err)
	assert.Less(t, time.Since(began), 20*time.Second, "the submission went on after it was given up")
	assert.True(t, runtime.ConditionOf(err).Terminal(), "whether a workload was launched is reported as unknown: %v", err)
	found, findErr := fixture.executor.engine.Find(context.Background(), identity)
	require.NoError(t, findErr)
	assert.Nil(t, found)
	assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(identity), "what was staged for a workload that was never launched is left behind")

	// One that is given up before it began does nothing at all.
	other := identity
	other.AttemptID = identity.AttemptID + "-2"
	_, err = fixture.executor.Submit(ctx, fixture.request(t, other, "true"))
	require.Error(t, err)
	assert.True(t, runtime.ConditionOf(err).Terminal(), "%v", err)
	assert.NoDirExists(t, fixture.executor.staging.AttemptDirectory(other))
}
