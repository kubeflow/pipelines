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

package staging

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

var identity = runtime.TaskAttemptIdentity{RunID: "run", TaskID: "task", AttemptID: "attempt-1"}

type fixture struct {
	area         *Area
	artifactRoot string
	request      runtime.TaskExecutionRequest
}

// newFixture returns an area and a request with one input artifact, one
// input parameter, one output parameter and one output artifact.
func newFixture(t *testing.T, inPlace bool) *fixture {
	t.Helper()
	artifactRoot, err := objectstore.SetLocalRoot(filepath.Join(t.TempDir(), "artifacts"))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
	})
	area, err := New(filepath.Join(t.TempDir(), "staging"), inPlace)
	require.NoError(t, err)
	require.NoError(t, area.Create())

	dataset := filepath.Join(artifactRoot, "run", "ingest", "dataset")
	require.NoError(t, os.MkdirAll(filepath.Dir(dataset), 0o755))
	require.NoError(t, os.WriteFile(dataset, []byte("1\n2\n3\n"), 0o644))
	rootURI := "file://" + filepath.ToSlash(artifactRoot)
	artifact := func(name, uri, schema string) map[string]*pipelinespec.ArtifactList {
		return map[string]*pipelinespec.ArtifactList{name: {Artifacts: []*pipelinespec.RuntimeArtifact{{
			Name: name,
			Uri:  uri,
			Type: &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: schema}},
		}}}}
	}
	return &fixture{
		area:         area,
		artifactRoot: artifactRoot,
		request: runtime.TaskExecutionRequest{
			Identity: identity,
			Container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
				Image:   "unused",
				Command: []string{"sh", "-c", trainScript},
				Args: []string{
					"train",
					"{{$.inputs.artifacts['dataset'].path}}",
					"{{$.inputs.parameters['rate']}}",
					"{{$.outputs.parameters['rows'].output_file}}",
					"{{$.outputs.artifacts['model'].path}}",
				},
			},
			ExecutorInput: &pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{
					ParameterValues: map[string]*structpb.Value{"rate": structpb.NewNumberValue(0.5)},
					Artifacts:       artifact("dataset", rootURI+"/run/ingest/dataset", "system.Dataset"),
				},
				Outputs: &pipelinespec.ExecutorInput_Outputs{
					OutputFile: "/tmp/kfp_outputs/output_metadata.json",
					Parameters: map[string]*pipelinespec.ExecutorInput_OutputParameter{"rows": {OutputFile: "/tmp/kfp/outputs/rows"}},
					Artifacts:  artifact("model", rootURI+"/run/train/model", "system.Model"),
				},
			},
			OutputParameterTypes: map[string]pipelinespec.ParameterType_ParameterTypeEnum{"rows": pipelinespec.ParameterType_NUMBER_INTEGER},
		},
	}
}

// trainScript counts the dataset's rows, writes a model directory and
// reports model metadata. The executor output file has no placeholder: real
// components read its location from the executor input.
const trainScript = `
set -e
dataset="$1"; rate="$2"; rows_file="$3"; model="$4"
wc -l < "$dataset" | tr -d ' ' > "$rows_file"
mkdir -p "$model"
echo "weights for rate $rate" > "$model/weights"
printf '{"artifacts":{"model":{"artifacts":[{"uri":"%s","metadata":{"framework":"none"}}]}}}' "$model" > "$OUTPUT_FILE"
`

func TestNew_RequiresAnAbsoluteRoot(t *testing.T) {
	_, err := New("relative/staging", false)
	require.ErrorContains(t, err, "not an absolute path")
}

func TestPrepare_KeepsRequestPathsForAWorkloadThatSeesThemMounted(t *testing.T) {
	f := newFixture(t, false)
	prepared, err := f.area.Prepare(context.Background(), f.request)
	require.NoError(t, err)

	datasetPath := filepath.ToSlash(filepath.Join(f.artifactRoot, "run", "ingest", "dataset"))
	modelPath := filepath.ToSlash(filepath.Join(f.artifactRoot, "run", "train", "model"))
	// The SDK only treats a URI without a scheme as a local path.
	assert.Equal(t, datasetPath, prepared.ExecutorInput.GetInputs().GetArtifacts()["dataset"].GetArtifacts()[0].GetUri())
	assert.Equal(t, modelPath, prepared.ExecutorInput.GetOutputs().GetArtifacts()["model"].GetArtifacts()[0].GetUri())
	assert.Equal(t, "/tmp/kfp_outputs/output_metadata.json", prepared.ExecutorInput.GetOutputs().GetOutputFile())
	assert.Equal(t, []string{"sh", "-c", trainScript, "train", datasetPath, "0.5", "/tmp/kfp/outputs/rows", modelPath}, prepared.Command)

	// The input is staged, and every directory the workload needs exists
	// under the attempt's directory.
	staged, err := os.ReadFile(f.area.HostPath(identity, datasetPath))
	require.NoError(t, err)
	assert.Equal(t, "1\n2\n3\n", string(staged))
	requestPaths := []string{}
	for _, directory := range prepared.Directories {
		requestPaths = append(requestPaths, directory.RequestPath)
		assert.Equal(t, f.area.HostPath(identity, directory.RequestPath), directory.HostPath)
		assert.DirExists(t, directory.HostPath)
	}
	assert.ElementsMatch(t, []string{
		"/tmp/kfp_outputs",
		"/tmp/kfp/outputs",
		filepath.ToSlash(filepath.Join(f.artifactRoot, "run", "ingest")),
		filepath.ToSlash(filepath.Join(f.artifactRoot, "run", "train")),
	}, requestPaths)

	// The request itself is not changed.
	assert.True(t, strings.HasPrefix(f.request.ExecutorInput.GetOutputs().GetArtifacts()["model"].GetArtifacts()[0].GetUri(), "file://"))
}

func TestPrepare_NestedDirectoriesAreCoveredByTheirParent(t *testing.T) {
	f := newFixture(t, false)
	f.request.ExecutorInput.Outputs.Parameters["deep"] = &pipelinespec.ExecutorInput_OutputParameter{OutputFile: "/tmp/kfp/outputs/nested/deep"}
	prepared, err := f.area.Prepare(context.Background(), f.request)
	require.NoError(t, err)
	for _, directory := range prepared.Directories {
		assert.NotEqual(t, "/tmp/kfp/outputs/nested", directory.RequestPath, "the parent directory already covers it")
	}
	assert.DirExists(t, f.area.HostPath(identity, "/tmp/kfp/outputs/nested"))
}

// runInPlace runs the prepared command as a host process, the way an
// executor without containers does.
func runInPlace(t *testing.T, prepared Prepared) {
	t.Helper()
	command := exec.Command(prepared.Command[0], prepared.Command[1:]...)
	command.Env = append(os.Environ(), "OUTPUT_FILE="+prepared.ExecutorInput.GetOutputs().GetOutputFile())
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
}

func TestInPlace_AHostProcessWorksInsideTheAttemptDirectory(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, true)
	prepared, err := f.area.Prepare(ctx, f.request)
	require.NoError(t, err)

	// Every path the process is given is inside the attempt's directory:
	// nothing is written to the artifact root or to /tmp before the outputs
	// are collected.
	attemptDirectory := f.area.AttemptDirectory(identity) + string(filepath.Separator)
	outputs := prepared.ExecutorInput.GetOutputs()
	for _, given := range []string{
		outputs.GetOutputFile(),
		outputs.GetParameters()["rows"].GetOutputFile(),
		outputs.GetArtifacts()["model"].GetArtifacts()[0].GetUri(),
		prepared.ExecutorInput.GetInputs().GetArtifacts()["dataset"].GetArtifacts()[0].GetUri(),
		prepared.Command[4],
		prepared.Command[6],
		prepared.Command[7],
	} {
		assert.True(t, strings.HasPrefix(given, attemptDirectory), "%q is outside the attempt directory", given)
	}

	runInPlace(t, prepared)
	modelFile := filepath.Join(f.artifactRoot, "run", "train", "model", "weights")
	assert.NoFileExists(t, modelFile, "nothing is published before the outputs are collected")

	result, err := f.area.Collect(ctx, identity, nil)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v", result.Failure)
	assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())
	model := result.OutputArtifacts["model"].GetArtifacts()[0]
	// The recorded artifact keeps its real URI, not where it was staged.
	assert.Equal(t, f.request.ExecutorInput.GetOutputs().GetArtifacts()["model"].GetArtifacts()[0].GetUri(), model.GetUri())
	assert.Equal(t, "none", model.GetMetadata().GetFields()["framework"].GetStringValue())
	published, err := os.ReadFile(modelFile)
	require.NoError(t, err)
	assert.Equal(t, "weights for rate 0.5\n", string(published))
}

func TestCollect_ReadsWhatAMountedWorkloadWrote(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, false)
	_, err := f.area.Prepare(ctx, f.request)
	require.NoError(t, err)

	// What a container writes to its mounted directories lands here.
	modelPath := filepath.ToSlash(filepath.Join(f.artifactRoot, "run", "train", "model"))
	require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
	require.NoError(t, os.WriteFile(f.area.HostPath(identity, modelPath), []byte("weights"), 0o644))

	result, err := f.area.Collect(ctx, identity, nil)
	require.NoError(t, err)
	require.Nil(t, result.Failure, "%+v", result.Failure)
	assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())
	published, err := os.ReadFile(filepath.FromSlash(modelPath))
	require.NoError(t, err)
	assert.Equal(t, "weights", string(published))

	// Collecting again, as after a restart, gives the same result.
	again, err := f.area.Collect(ctx, identity, nil)
	require.NoError(t, err)
	require.Nil(t, again.Failure)
	assert.Equal(t, float64(3), again.OutputParameters["rows"].GetNumberValue())
}

func TestCollect_ReportsOutputsTheComponentDidNotWrite(t *testing.T) {
	ctx := context.Background()
	for _, inPlace := range []bool{false, true} {
		f := newFixture(t, inPlace)
		_, err := f.area.Prepare(ctx, f.request)
		require.NoError(t, err)

		result, err := f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.NotNil(t, result.Failure)
		assert.Equal(t, runtime.InvalidDeclaredOutput, result.Failure.Condition)
		assert.Contains(t, result.Failure.Message, `did not write output parameter "rows"`)

		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
		result, err = f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.NotNil(t, result.Failure)
		assert.Equal(t, runtime.InvalidDeclaredOutput, result.Failure.Condition)
		assert.Contains(t, result.Failure.Message, `declared output artifact "model" is missing`)
		assert.NoDirExists(t, filepath.Join(f.artifactRoot, "run", "train"), "a failed attempt publishes nothing")
	}
}

func TestCollect_WithoutAStagedRequestIsFatal(t *testing.T) {
	f := newFixture(t, false)
	result, err := f.area.Collect(context.Background(), identity, nil)
	require.NoError(t, err)
	require.NotNil(t, result.Failure)
	assert.Equal(t, runtime.FatalInfrastructureFailure, result.Failure.Condition)
}

func TestPrepare_RejectsWhatCannotBeStaged(t *testing.T) {
	ctx := context.Background()

	f := newFixture(t, false)
	f.request.Identity.AttemptID = "../escape"
	_, err := f.area.Prepare(ctx, f.request)
	require.ErrorContains(t, err, "not usable as a directory")
	assert.Equal(t, runtime.FatalInfrastructureFailure, runtime.ConditionOf(err))

	f = newFixture(t, false)
	f.request.Container.Command = nil
	_, err = f.area.Prepare(ctx, f.request)
	require.ErrorContains(t, err, "has no command")

	f = newFixture(t, false)
	f.request.ExecutorInput.Outputs.Artifacts["model"].Artifacts[0].Uri = "https://example.com/model"
	_, err = f.area.Prepare(ctx, f.request)
	require.ErrorContains(t, err, "has no local path")

	f = newFixture(t, false)
	f.request.ExecutorInput.Outputs.Parameters["rows"].OutputFile = "/rows"
	_, err = f.area.Prepare(ctx, f.request)
	require.ErrorContains(t, err, "must be in a subdirectory")
}

func TestPrepare_ReplacesWhatAnInterruptedSubmissionLeft(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, false)
	leftover := filepath.Join(f.area.AttemptDirectory(identity), "root", "tmp", "kfp", "outputs", "rows")
	require.NoError(t, os.MkdirAll(filepath.Dir(leftover), 0o755))
	require.NoError(t, os.WriteFile(leftover, []byte("stale"), 0o644))

	_, err := f.area.Prepare(ctx, f.request)
	require.NoError(t, err)
	assert.NoFileExists(t, leftover)
}

// reportCustomPath writes the executor output of a component that put its
// model at a path of its own choosing.
func reportCustomPath(t *testing.T, f *fixture, customPath string) {
	t.Helper()
	require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
	output := `{"artifacts":{"model":{"artifacts":[{"custom_path":"` + customPath + `"}]}}}`
	require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp_outputs/output_metadata.json"), []byte(output), 0o644))
}

func (f *fixture) publishedModel(t *testing.T) string {
	t.Helper()
	published, err := os.ReadFile(filepath.Join(f.artifactRoot, "run", "train", "model"))
	require.NoError(t, err)
	return string(published)
}

// A component may write an artifact where it wants and report the path. The
// content is then taken from there, wherever "there" is for the workload.
func TestCollect_TakesAnArtifactFromTheCustomPathItsComponentChose(t *testing.T) {
	ctx := context.Background()

	t.Run("a host process wrote it on this host", func(t *testing.T) {
		f := newFixture(t, true)
		_, err := f.area.Prepare(ctx, f.request)
		require.NoError(t, err)
		written := filepath.Join(t.TempDir(), "my-model")
		require.NoError(t, os.WriteFile(written, []byte("custom"), 0o644))
		reportCustomPath(t, f, filepath.ToSlash(written))

		result, err := f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.Nil(t, result.Failure, "%+v", result.Failure)
		assert.Equal(t, "custom", f.publishedModel(t))
		model := result.OutputArtifacts["model"].GetArtifacts()[0]
		assert.Equal(t, f.request.ExecutorInput.GetOutputs().GetArtifacts()["model"].GetArtifacts()[0].GetUri(), model.GetUri())
		assert.Empty(t, model.GetCustomPath(), "the published copy is the artifact from here on")
	})

	t.Run("a container wrote it outside what it shares with the host", func(t *testing.T) {
		f := newFixture(t, false)
		_, err := f.area.Prepare(ctx, f.request)
		require.NoError(t, err)
		reportCustomPath(t, f, "/opt/my-model")

		// Without a way into the container the artifact cannot be read.
		result, err := f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.NotNil(t, result.Failure)
		assert.Equal(t, runtime.InvalidDeclaredOutput, result.Failure.Condition)
		assert.Contains(t, result.Failure.Message, `custom path "/opt/my-model" is outside the directories`)

		var fetched []string
		fetch := func(_ context.Context, workloadPath, destination string) error {
			fetched = append(fetched, workloadPath)
			return os.WriteFile(destination, []byte("from the container"), 0o644)
		}
		for range 2 {
			// Twice: collection can be repeated after a restart.
			result, err = f.area.Collect(ctx, identity, fetch)
			require.NoError(t, err)
			require.Nil(t, result.Failure, "%+v", result.Failure)
		}
		assert.Equal(t, []string{"/opt/my-model", "/opt/my-model"}, fetched)
		assert.Equal(t, "from the container", f.publishedModel(t))

		// What the container has not written is the component's failure.
		result, err = f.area.Collect(ctx, identity, func(context.Context, string, string) error {
			return os.ErrNotExist
		})
		require.NoError(t, err)
		require.NotNil(t, result.Failure)
		assert.Equal(t, runtime.InvalidDeclaredOutput, result.Failure.Condition)
	})

	t.Run("a container wrote it in a directory it shares with the host", func(t *testing.T) {
		f := newFixture(t, false)
		_, err := f.area.Prepare(ctx, f.request)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/my-model"), []byte("shared"), 0o644))
		reportCustomPath(t, f, "/tmp/kfp/outputs/my-model")

		result, err := f.area.Collect(ctx, identity, func(context.Context, string, string) error {
			t.Fatal("nothing needs fetching")
			return nil
		})
		require.NoError(t, err)
		require.Nil(t, result.Failure, "%+v", result.Failure)
		assert.Equal(t, "shared", f.publishedModel(t))
	})

	t.Run("a relative path is refused", func(t *testing.T) {
		f := newFixture(t, true)
		_, err := f.area.Prepare(ctx, f.request)
		require.NoError(t, err)
		reportCustomPath(t, f, "my-model")
		result, err := f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.NotNil(t, result.Failure)
		assert.Contains(t, result.Failure.Message, "is not absolute")
	})
}

// mode names a subtest after how its workload runs. Each name is used once:
// a repeated one gets a "#" appended, which no artifact root may contain.
func mode(inPlace bool) string {
	if inPlace {
		return "in place, "
	}
	return "mounted, "
}

// A component may return an artifact it was given, as in
// "def forward(x: Dataset) -> Dataset: return x". It reports the artifact as
// it saw it: by a path, and for a process that ran in place by where the
// input was staged. What is recorded is where the artifact is stored, which
// is what the tasks after this one are given.
func TestCollect_AnInputArtifactThatIsReturnedKeepsWhereItIsStored(t *testing.T) {
	ctx := context.Background()
	for _, inPlace := range []bool{false, true} {
		f := newFixture(t, inPlace)
		prepared, err := f.area.Prepare(ctx, f.request)
		require.NoError(t, err)
		given := prepared.ExecutorInput.GetInputs().GetArtifacts()["dataset"].GetArtifacts()[0]
		require.NotEmpty(t, given.GetUri())
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
		output := `{"artifacts":{"model":{"artifacts":[{"uri":"` + given.GetUri() + `","custom_path":"` + given.GetCustomPath() + `","metadata":{"rows":3}}]}}}`
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp_outputs/output_metadata.json"), []byte(output), 0o644))

		result, err := f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.Nil(t, result.Failure, "%+v", result.Failure)
		model := result.OutputArtifacts["model"].GetArtifacts()[0]
		stored := f.request.ExecutorInput.GetInputs().GetArtifacts()["dataset"].GetArtifacts()[0].GetUri()
		assert.Equal(t, stored, model.GetUri(), "in place: %v", inPlace)
		assert.Empty(t, model.GetCustomPath())
		assert.Equal(t, float64(3), model.GetMetadata().GetFields()["rows"].GetNumberValue())
		content, err := os.ReadFile(filepath.Join(f.artifactRoot, "run", "ingest", "dataset"))
		require.NoError(t, err)
		assert.Equal(t, "1\n2\n3\n", string(content))
	}
}

// The SDK writes a preview of a Dataset or Model beside the artifact, as
// <artifact path>.kfp-preview.json, and announces it in the artifact's
// metadata. It is published beside the artifact, as the launcher does on a
// cluster. A preview is optional: one that cannot be published is no longer
// announced, and the task succeeds all the same.
func TestCollect_PublishesThePreviewBesideAnArtifact(t *testing.T) {
	ctx := context.Background()
	const announced = `{"artifacts":{"model":{"artifacts":[{"metadata":{"_kfp_preview":{"version":2,"storage":"sibling"},"framework":"none"}}]}}}`
	for _, inPlace := range []bool{false, true} {
		prepare := func(t *testing.T) (f *fixture, staged, published string) {
			f = newFixture(t, inPlace)
			_, err := f.area.Prepare(ctx, f.request)
			require.NoError(t, err)
			published = filepath.Join(f.artifactRoot, "run", "train", "model")
			staged = f.area.HostPath(identity, filepath.ToSlash(published))
			require.NoError(t, os.MkdirAll(staged, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(staged, "weights"), []byte("weights"), 0o644))
			require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
			require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp_outputs/output_metadata.json"), []byte(announced), 0o644))
			return f, staged, published
		}
		collect := func(t *testing.T, f *fixture) map[string]*structpb.Value {
			result, err := f.area.Collect(ctx, identity, nil)
			require.NoError(t, err)
			require.Nil(t, result.Failure, "%+v", result.Failure)
			metadata := result.OutputArtifacts["model"].GetArtifacts()[0].GetMetadata().GetFields()
			assert.Equal(t, "none", metadata["framework"].GetStringValue())
			return metadata
		}

		t.Run(mode(inPlace)+"a preview", func(t *testing.T) {
			f, staged, published := prepare(t)
			require.NoError(t, os.WriteFile(staged+".kfp-preview.json", []byte(`{"version":2}`), 0o644))

			metadata := collect(t, f)
			assert.Contains(t, metadata, "_kfp_preview")
			preview, err := os.ReadFile(published + ".kfp-preview.json")
			require.NoError(t, err, "the preview was left behind with the attempt")
			assert.Equal(t, `{"version":2}`, string(preview))
			assert.NoFileExists(t, filepath.Join(published, ".kfp-preview.json"), "a preview is not part of the artifact")
		})

		t.Run(mode(inPlace)+"none was written", func(t *testing.T) {
			f, _, published := prepare(t)

			assert.NotContains(t, collect(t, f), "_kfp_preview", "a preview is announced that is not there")
			assert.NoFileExists(t, published+".kfp-preview.json")
		})

		t.Run(mode(inPlace)+"one that is too large", func(t *testing.T) {
			f, staged, published := prepare(t)
			require.NoError(t, os.WriteFile(staged+".kfp-preview.json", make([]byte, 64*1024+1), 0o644))

			assert.NotContains(t, collect(t, f), "_kfp_preview")
			assert.NoFileExists(t, published+".kfp-preview.json")
		})

		t.Run(mode(inPlace)+"one that is a directory", func(t *testing.T) {
			f, staged, published := prepare(t)
			require.NoError(t, os.Mkdir(staged+".kfp-preview.json", 0o755))

			assert.NotContains(t, collect(t, f), "_kfp_preview")
			assert.NoDirExists(t, published+".kfp-preview.json")
		})
	}

	t.Run("a link out of the attempt", func(t *testing.T) {
		f := newFixture(t, false)
		_, err := f.area.Prepare(ctx, f.request)
		require.NoError(t, err)
		published := filepath.Join(f.artifactRoot, "run", "train", "model")
		staged := f.area.HostPath(identity, filepath.ToSlash(published))
		require.NoError(t, os.WriteFile(staged, []byte("weights"), 0o644))
		secret := filepath.Join(t.TempDir(), "secret")
		require.NoError(t, os.WriteFile(secret, []byte("of the host"), 0o600))
		require.NoError(t, os.Symlink(secret, staged+".kfp-preview.json"))
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp_outputs/output_metadata.json"), []byte(announced), 0o644))

		result, err := f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.Nil(t, result.Failure, "%+v", result.Failure)
		assert.NotContains(t, result.OutputArtifacts["model"].GetArtifacts()[0].GetMetadata().GetFields(), "_kfp_preview")
		assert.NoFileExists(t, published+".kfp-preview.json", "a file of the host was published")
	})
}

// A container shares directories with the host, and a link it leaves there is
// followed on the host. Nothing a component writes may make the worker read,
// and publish, a file of the host.
func TestCollect_DoesNotFollowLinksOutOfTheAttempt(t *testing.T) {
	ctx := context.Background()
	secret := filepath.Join(t.TempDir(), "host-secret")
	require.NoError(t, os.WriteFile(secret, []byte("3"), 0o600))

	prepared := func(t *testing.T) *fixture {
		f := newFixture(t, false)
		_, err := f.area.Prepare(ctx, f.request)
		require.NoError(t, err)
		return f
	}
	modelPath := func(f *fixture) string {
		return f.area.HostPath(identity, filepath.ToSlash(filepath.Join(f.artifactRoot, "run", "train", "model")))
	}
	refused := func(t *testing.T, f *fixture, what string) {
		t.Helper()
		result, err := f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.NotNil(t, result.Failure, "a link to a host file was followed")
		assert.Contains(t, result.Failure.Message, what)
		assert.NoFileExists(t, filepath.Join(f.artifactRoot, "run", "train", "model"), "nothing of the host may be published")
	}

	t.Run("an artifact that is a link", func(t *testing.T) {
		f := prepared(t)
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
		require.NoError(t, os.Symlink(secret, modelPath(f)))
		refused(t, f, "outside what the task may write")
	})

	t.Run("a link inside an artifact directory", func(t *testing.T) {
		f := prepared(t)
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(modelPath(f), "nested"), 0o755))
		require.NoError(t, os.Symlink(secret, filepath.Join(modelPath(f), "nested", "weights")))
		refused(t, f, "outside what the task may write")
	})

	// Reading a tree follows a link to a directory and reads what is in it;
	// walking the tree does not enter it. The check has to go where the
	// reader goes.
	t.Run("an artifact that is a link to a directory holding a link", func(t *testing.T) {
		f := prepared(t)
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
		real := filepath.Join(filepath.Dir(modelPath(f)), "real")
		require.NoError(t, os.MkdirAll(real, 0o755))
		require.NoError(t, os.Symlink(secret, filepath.Join(real, "weights")))
		require.NoError(t, os.Symlink("real", modelPath(f)))
		refused(t, f, "outside what the task may write")
	})

	t.Run("a link inside an artifact to a directory holding a link", func(t *testing.T) {
		f := prepared(t)
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
		elsewhere := filepath.Join(filepath.Dir(modelPath(f)), "elsewhere")
		require.NoError(t, os.MkdirAll(elsewhere, 0o755))
		require.NoError(t, os.Symlink(secret, filepath.Join(elsewhere, "weights")))
		require.NoError(t, os.MkdirAll(modelPath(f), 0o755))
		require.NoError(t, os.Symlink(elsewhere, filepath.Join(modelPath(f), "nested")))
		// And links that lead back to where they started end the check.
		require.NoError(t, os.Symlink(modelPath(f), filepath.Join(elsewhere, "back")))
		refused(t, f, "outside what the task may write")
	})

	t.Run("an output parameter that is a link", func(t *testing.T) {
		f := prepared(t)
		require.NoError(t, os.Symlink(secret, f.area.HostPath(identity, "/tmp/kfp/outputs/rows")))
		refused(t, f, `output parameter "rows"`)
	})

	t.Run("a custom path that climbs out", func(t *testing.T) {
		f := prepared(t)
		// From the attempt's own directory, enough ".." reach the secret.
		climb := "/" + strings.Repeat("../", 40) + strings.TrimPrefix(filepath.ToSlash(secret), "/")
		reportCustomPath(t, f, climb)
		var asked []string
		result, err := f.area.Collect(ctx, identity, func(_ context.Context, workloadPath, _ string) error {
			asked = append(asked, workloadPath)
			return os.ErrNotExist
		})
		require.NoError(t, err)
		require.NotNil(t, result.Failure)
		// The path is taken as the container's own, with the climbing removed.
		assert.Equal(t, []string{filepath.ToSlash(secret)}, asked)
		assert.NoFileExists(t, filepath.Join(f.artifactRoot, "run", "train", "model"))
	})

	t.Run("a link that stays inside the attempt is fine", func(t *testing.T) {
		f := prepared(t)
		require.NoError(t, os.WriteFile(f.area.HostPath(identity, "/tmp/kfp/outputs/rows"), []byte("3"), 0o644))
		real := f.area.HostPath(identity, "/tmp/kfp/outputs/real-model")
		require.NoError(t, os.WriteFile(real, []byte("weights"), 0o644))
		require.NoError(t, os.Symlink(real, modelPath(f)))
		result, err := f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.Nil(t, result.Failure, "%+v", result.Failure)
		assert.Equal(t, "weights", f.publishedModel(t))
	})
}

// An input artifact's URI is the pipeline's to choose, and this process
// downloads it to where the URI says. ".." in it must not lead the download
// out of the attempt's directory, to a file of the host.
func TestPrepare_RefusesAnInputArtifactWhosePathClimbs(t *testing.T) {
	f := newFixture(t, false)
	dataset := f.request.ExecutorInput.GetInputs().GetArtifacts()["dataset"].GetArtifacts()[0]
	outside := filepath.Join(filepath.Dir(f.area.Root()), "written-by-the-worker")
	// From the mirror of the request's paths, enough ".." reach it.
	dataset.Uri = "s3://bucket/" + strings.Repeat("../", 12) + strings.TrimPrefix(filepath.ToSlash(outside), "/")

	_, err := f.area.Prepare(context.Background(), f.request)

	// Refused for its path, before any download is attempted.
	require.ErrorContains(t, err, `whose path contains ".."`)
	assert.Equal(t, runtime.FatalInfrastructureFailure, runtime.ConditionOf(err))
	assert.NoFileExists(t, outside)
	assert.NoDirExists(t, filepath.Dir(outside)+"/s3")

	// Whatever path is asked for, the host path of it is inside the
	// attempt's directory.
	for _, requestPath := range []string{"/s3/bucket/../../../../../etc/passwd", "../../etc/passwd", "/a/b/../c"} {
		host := f.area.HostPath(identity, requestPath)
		assert.True(t, strings.HasPrefix(host, f.area.AttemptDirectory(identity)+string(filepath.Separator)), "%s leads to %s", requestPath, host)
	}
}

func TestDiscard_RemovesOnlyAnAttemptsOwnDirectory(t *testing.T) {
	parent := t.TempDir()
	area, err := New(filepath.Join(parent, "staging"), false)
	require.NoError(t, err)
	require.NoError(t, area.Create())
	beside := filepath.Join(parent, "escape")
	require.NoError(t, os.MkdirAll(beside, 0o700))
	attempt := runtime.TaskAttemptIdentity{AttemptID: "attempt-1"}
	other := runtime.TaskAttemptIdentity{AttemptID: "attempt-2"}
	for _, identity := range []runtime.TaskAttemptIdentity{attempt, other} {
		require.NoError(t, os.MkdirAll(area.AttemptDirectory(identity), 0o700))
	}

	// IDs that Prepare refuses name the root, its parent or a neighbor.
	for _, id := range []string{"../escape", ".", "..", "", "attempt-2/.."} {
		require.NoError(t, area.Discard(runtime.TaskAttemptIdentity{AttemptID: id}))
	}
	assert.DirExists(t, beside)
	assert.DirExists(t, area.Root())
	assert.DirExists(t, area.AttemptDirectory(attempt))
	assert.DirExists(t, area.AttemptDirectory(other))

	require.NoError(t, area.Discard(attempt))
	assert.NoDirExists(t, area.AttemptDirectory(attempt))
	assert.DirExists(t, area.AttemptDirectory(other))
}
