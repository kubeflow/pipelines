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

package kfpruntime

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// compiledPipelines is where the repository keeps the compiled pipelines its
// tests run.
var compiledPipelines = filepath.Join("test_data", "sdk_compiled_pipelines", "valid")

// compiledPipelineDirectories are the directories the end-to-end suite for
// clusters runs (backend/test/end2end), each with the state it expects of
// every pipeline in it. The same pipelines must end the same way here.
var compiledPipelineDirectories = []struct{ name, state string }{
	{"essential", "SUCCEEDED"},
	{"critical", "SUCCEEDED"},
	{"parallel_and_nested", "SUCCEEDED"},
	{"failing", "FAILED"},
}

// compiledPipelineFiles are pipelines of the same collection that are in none
// of those directories, and are run here as well, each with the state it must
// end in.
var compiledPipelineFiles = []struct{ name, state string }{
	// Collects the artifacts of a loop inside a loop with dsl.Collected, and
	// passes the lists on to components and out of a nested pipeline.
	{"collected_artifacts.yaml", "SUCCEEDED"},
}

// outcome is what an executor does with a pipeline, where that is not what
// the pipeline's directory says.
type outcome struct {
	kind outcomeKind
	// reason is, for rejected, what the rejection must say, and for notRun,
	// why the pipeline is not run.
	reason string
}

type outcomeKind int

const (
	// asItsDirectory: the run ends in the state of the pipeline's directory.
	asItsDirectory outcomeKind = iota
	// rejected: the pipeline is refused when the run is created.
	rejected
	// notRun: the pipeline cannot pass here for reasons outside the runtime.
	notRun
)

var runs = outcome{kind: asItsDirectory}

func rejectedFor(reason string) outcome { return outcome{kind: rejected, reason: reason} }
func skippedFor(reason string) outcome  { return outcome{kind: notRun, reason: reason} }

// compiledPipelineExceptions lists the pipelines that an executor does not
// run to the state of their directory, and why. A pipeline that is not listed
// must run on both executors.
var compiledPipelineExceptions = map[string]struct{ docker, subprocess outcome }{
	// What needs a cluster is refused by both executors.
	"critical/missing_kubernetes_optional_inputs.yaml":    {rejectedFor(needsKubernetesSettings), rejectedFor(needsKubernetesSettings)},
	"critical/parameters_simple.yaml":                     {rejectedFor(needsKubernetesSettings), rejectedFor(needsKubernetesSettings)},
	"critical/pipeline_with_pod_metadata.yaml":            {rejectedFor(needsKubernetesSettings), rejectedFor(needsKubernetesSettings)},
	"critical/pipeline_with_secret_as_env.yaml":           {rejectedFor(needsKubernetesSettings), rejectedFor(needsKubernetesSettings)},
	"parallel_and_nested/nested_parallel_for_secret.yaml": {rejectedFor(needsKubernetesSettings), rejectedFor(needsKubernetesSettings)},
	"parallel_and_nested/parallel_for_secret.yaml":        {rejectedFor(needsKubernetesSettings), rejectedFor(needsKubernetesSettings)},
	"critical/pipeline_with_volume_long_name.yaml":        {rejectedFor(needsKubernetesOperation), rejectedFor(needsKubernetesOperation)},
	"parallel_and_nested/parallel_for_mount_pvc.yaml":     {rejectedFor(needsKubernetesOperation), rejectedFor(needsKubernetesOperation)},
	"critical/pipeline_with_importer_workspace.yaml":      {rejectedFor("uses an importer that downloads to a workspace"), rejectedFor("uses an importer that downloads to a workspace")},

	// Imports a model from an OCI registry that does not exist, for
	// Kubernetes to mount as an image volume. The address is a run input, so
	// the pipeline cannot be refused before it runs.
	"critical/modelcar.yaml": {skippedFor(needsImageVolume), skippedFor(needsImageVolume)},

	// Its component asserts that a task's final status is COMPLETE. The
	// driver, which Argo-backed deployments use as well, reports SUCCEEDED.
	"critical/pipeline_with_input_status_state.yaml": {skippedFor(expectsOldFinalStatus), skippedFor(expectsOldFinalStatus)},

	// Container components are what the Docker executor is for.
	"critical/container_component_with_no_inputs.yaml":                {runs, rejectedFor(needsContainer)},
	"critical/pipeline_with_env.yaml":                                 {runs, rejectedFor(needsContainer)},
	"critical/producer_consumer_param_pipeline.yaml":                  {runs, rejectedFor(needsContainer)},
	"critical/two_step_pipeline_containerized.yaml":                   {runs, rejectedFor(needsContainer)},
	"essential/container_no_input.yaml":                               {runs, rejectedFor(needsContainer)},
	"essential/pipeline_with_after.yaml":                              {runs, rejectedFor(needsContainer)},
	"essential/pipeline_with_nested_conditions_yaml.yaml":             {runs, rejectedFor(needsContainer)},
	"essential/pipeline_with_outputs.yaml":                            {runs, rejectedFor(needsContainer)},
	"essential/placeholder_with_if_placeholder_none_input_value.yaml": {runs, rejectedFor(needsContainer)},
	"parallel_and_nested/pipeline_in_pipeline.yaml":                   {runs, rejectedFor(needsContainer)},
	"parallel_and_nested/pipeline_in_pipeline_complex.yaml":           {runs, rejectedFor(needsContainer)},
	"parallel_and_nested/pipeline_in_pipeline_loaded_from_yaml.yaml":  {runs, rejectedFor(needsContainer)},
}

const (
	needsKubernetesSettings  = "uses Kubernetes-specific settings"
	needsKubernetesOperation = "uses a Kubernetes operation"
	needsContainer           = "uses a component that needs its container image"
	expectsOldFinalStatus    = "expects a final status state that the driver no longer reports"
	needsImageVolume         = "needs Kubernetes to mount a model from an OCI registry"
)

// requiredInput returns a value for a pipeline input that has no default, the
// way the cluster suite's GetPipelineRunTimeInputs does, but always the same
// one.
func requiredInput(parameterType string) any {
	switch parameterType {
	case "NUMBER_INTEGER":
		return 7
	case "NUMBER_DOUBLE":
		return 0.5
	case "BOOLEAN":
		return true
	case "LIST":
		return []string{"item"}
	case "STRUCT":
		return map[string]any{"A": "1", "B": "2"}
	default:
		return "text"
	}
}

// requiredInputs returns values for the inputs that the compiled pipeline at
// path requires.
func requiredInputs(t *testing.T, path string) map[string]any {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	var spec struct {
		Root struct {
			InputDefinitions struct {
				Parameters map[string]struct {
					ParameterType string `json:"parameterType"`
					IsOptional    bool   `json:"isOptional"`
					DefaultValue  any    `json:"defaultValue"`
				} `json:"parameters"`
			} `json:"inputDefinitions"`
		} `json:"root"`
	}
	// The platform spec, when there is one, is a second document.
	require.NoError(t, yaml.Unmarshal([]byte(strings.Split(string(content), "\n---\n")[0]), &spec), path)
	inputs := map[string]any{}
	for name, parameter := range spec.Root.InputDefinitions.Parameters {
		if parameter.DefaultValue == nil && !parameter.IsOptional {
			inputs[name] = requiredInput(parameter.ParameterType)
		}
	}
	return inputs
}

// sdkRequirement matches the SDK version a compiled pipeline installs in its
// Python components.
var sdkRequirement = regexp.MustCompile(`kfp==[0-9]+\.[0-9]+\.[0-9]+`)

// sdkUnderTestEnv names the pip requirement that replaces the SDK version the
// compiled pipelines pin, such as a Git reference to a pull request. Without
// it they install the released SDK of the checkout's version.
const sdkUnderTestEnv = "KFP_RUNTIME_E2E_SDK"

// sdkUnderTest returns the pip requirement for the SDK the pipelines' Python
// components install. As in the cluster suite, it replaces the version each
// compiled pipeline pins: several of them use features, or run on Python
// versions, that the SDK did not have when they were compiled.
func sdkUnderTest(t *testing.T) string {
	t.Helper()
	if requirement := os.Getenv(sdkUnderTestEnv); requirement != "" {
		return requirement
	}
	content, err := os.ReadFile(filepath.Join(repositoryRoot(), "sdk", "python", "kfp", "version.py"))
	require.NoError(t, err)
	version := regexp.MustCompile(`__version__ = '([0-9.]+)'`).FindStringSubmatch(string(content))
	require.NotNil(t, version, "sdk/python/kfp/version.py states no version")
	return "kfp==" + version[1]
}

// withSDKUnderTest writes a copy of the compiled pipeline at path that
// installs the SDK under test and returns where it is.
func withSDKUnderTest(t *testing.T, path, requirement, directory string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	target := filepath.Join(directory, strings.ReplaceAll(strings.TrimPrefix(path, filepath.Join(repositoryRoot(), compiledPipelines)+string(filepath.Separator)), string(filepath.Separator), "__"))
	require.NoError(t, os.WriteFile(target, sdkRequirement.ReplaceAll(content, []byte(requirement)), 0o644))
	return target
}

var notNameCharacters = regexp.MustCompile(`[^a-z0-9]+`)

// failedTasks describes the failed tasks of a run, for a test failure.
func failedTasks(tasks map[string]task) string {
	var failures []string
	for name, recorded := range tasks {
		if recorded.State == "FAILED" && recorded.StatusMetadata.Message != "" {
			failures = append(failures, fmt.Sprintf("%s: %s%s", name, recorded.StatusMetadata.Message, logTail(recorded)))
		}
	}
	sort.Strings(failures)
	return strings.Join(failures, "; ")
}

// logTailLines is how much of a failed task's log a test failure shows.
const logTailLines = 30

// logTail returns the end of a task's retained log, which says why a
// component failed, or "" when the task has none.
func logTail(recorded task) string {
	for _, output := range recorded.Outputs.Artifacts {
		if output.Key != "executor-logs" || len(output.Artifacts) != 1 {
			continue
		}
		path, isFile := strings.CutPrefix(output.Artifacts[0].URI, "file://")
		if !isFile {
			continue
		}
		content, err := os.ReadFile(filepath.FromSlash(path))
		if err != nil {
			return fmt.Sprintf(" (its log could not be read: %v)", err)
		}
		lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
		if len(lines) > logTailLines {
			lines = lines[len(lines)-logTailLines:]
		}
		return "\n    the end of its log:\n      " + strings.Join(lines, "\n      ")
	}
	return ""
}

// The pipelines that the cluster suite runs are run here on each executor,
// with the same expectations. What an executor cannot run is listed with the
// reason, and must then be rejected with that reason rather than fail later.
func TestCompiledPipelines(t *testing.T) {
	requireSuite(t)
	root := filepath.Join(repositoryRoot(), compiledPipelines)
	expectedState := map[string]string{}
	var pipelines []string
	for _, directory := range compiledPipelineDirectories {
		files, err := filepath.Glob(filepath.Join(root, directory.name, "*.yaml"))
		require.NoError(t, err)
		require.NotEmpty(t, files, directory.name)
		for _, file := range files {
			pipeline := directory.name + "/" + filepath.Base(file)
			pipelines = append(pipelines, pipeline)
			expectedState[pipeline] = directory.state
		}
	}
	for _, file := range compiledPipelineFiles {
		require.FileExists(t, filepath.Join(root, file.name))
		pipelines = append(pipelines, file.name)
		expectedState[file.name] = file.state
	}
	sort.Strings(pipelines)
	for pipeline := range compiledPipelineExceptions {
		require.Contains(t, expectedState, pipeline, "compiledPipelineExceptions lists a pipeline that does not exist")
	}

	requirement := sdkUnderTest(t)
	t.Logf("Python components install %s", requirement)

	for _, executor := range []string{"docker", "subprocess"} {
		t.Run(executor, func(t *testing.T) {
			// The two installations share nothing, so they run side by side.
			t.Parallel()
			rewritten := t.TempDir()
			expected := func(pipeline string) outcome {
				if executor == "subprocess" {
					return compiledPipelineExceptions[pipeline].subprocess
				}
				return compiledPipelineExceptions[pipeline].docker
			}
			s := newServer(t)
			s.executor = executor
			s.start()

			started := map[string]run{}
			for _, pipeline := range pipelines {
				if expected(pipeline).kind == notRun {
					t.Logf("%s is not run on %s: it %s", pipeline, executor, expected(pipeline).reason)
					continue
				}
				path := filepath.Join(root, filepath.FromSlash(pipeline))
				name := strings.Trim(notNameCharacters.ReplaceAllString(strings.ToLower(strings.TrimSuffix(pipeline, ".yaml")), "-"), "-")
				pipelineID, versionID := s.uploadPipelineFile(name, withSDKUnderTest(t, path, requirement, rewritten))
				var created run
				status, message := s.call(http.MethodPost, "/runs", map[string]any{
					"display_name":               pipeline,
					"pipeline_version_reference": map[string]string{"pipeline_id": pipelineID, "pipeline_version_id": versionID},
					"runtime_config":             map[string]any{"parameters": requiredInputs(t, path)},
				}, &created)
				if expected(pipeline).kind == rejected {
					if assert.Equal(t, http.StatusBadRequest, status, "%s must be rejected: %s", pipeline, message) {
						assert.Contains(t, message, expected(pipeline).reason, pipeline)
					}
					continue
				}
				if assert.Equal(t, http.StatusOK, status, "%s: %s", pipeline, message) {
					started[pipeline] = created
				}
			}

			// All runs execute at once, bounded by the server's own limits.
			deadline := time.Now().Add(40 * time.Minute)
			finished := map[string]run{}
			for len(finished) < len(started) && time.Now().Before(deadline) {
				for pipeline, created := range started {
					if _, done := finished[pipeline]; done {
						continue
					}
					var current run
					s.get("/runs/"+created.RunID, &current)
					switch current.State {
					case "SUCCEEDED", "FAILED", "CANCELED":
						finished[pipeline] = current
					}
				}
				time.Sleep(time.Second)
			}
			for _, pipeline := range pipelines {
				created, ran := started[pipeline]
				if !ran {
					continue
				}
				result, done := finished[pipeline]
				if !assert.True(t, done, "%s did not finish in time", pipeline) {
					continue
				}
				assert.Equal(t, expectedState[pipeline], result.State, "%s: %s", pipeline, failedTasks(s.tasks(created.RunID)))
			}

			// Whatever the pipelines did, nothing of them is left running or
			// staged.
			if len(finished) == len(started) {
				assert.Empty(t, stagingEntries(t, s))
				if executor == "docker" {
					assert.Empty(t, attemptContainers(t))
				}
			}
		})
	}
}
