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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stagingEntries lists what the executor has staged and not yet released.
func stagingEntries(t *testing.T, s *server) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.data, "runtime", "staging"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// TestRunsPipelinesWithoutKubernetes is the KEP-15214 acceptance for
// single-host execution: a pipeline whose tasks exchange an artifact and a
// parameter runs to completion with no cluster, object store server or
// database server, and its results, logs and failures are visible through the
// API.
func TestRunsPipelinesWithoutKubernetes(t *testing.T) {
	requireSuite(t)
	s := newServer(t)
	s.start()
	pipelineID, versionID := s.uploadPipeline("greet", "greet.yaml")

	var succeeded run
	t.Run("a run executes and records its tasks", func(t *testing.T) {
		created := s.createRun("greet alex", pipelineID, versionID, "alex")
		assert.Equal(t, "PENDING", created.State)

		succeeded = s.waitFor(created.RunID, "SUCCEEDED", "FAILED")
		require.Equal(t, "SUCCEEDED", succeeded.State)
		assert.NotEqual(t, "1970-01-01T00:00:00Z", succeeded.FinishedAt, "a finished run records when it finished")

		tasks := s.tasks(succeeded.RunID)
		for _, name := range []string{"ROOT", "produce", "consume"} {
			require.Contains(t, tasks, name)
			assert.Equal(t, "SUCCEEDED", tasks[name].State, name)
		}
		require.Len(t, tasks["produce"].Outputs.Parameters, 1)
		assert.Equal(t, "length", tasks["produce"].Outputs.Parameters[0].Key)
		assert.EqualValues(t, 10, tasks["produce"].Outputs.Parameters[0].Value)

		// The artifact is stored under its own name with nothing beside it
		// but the task's log.
		greeting, err := os.ReadFile(tasks["produce"].artifactPath(t, "greeting"))
		require.NoError(t, err)
		assert.Equal(t, "hello alex", string(greeting))

		// "consume" exits nonzero unless the artifact and the parameter it
		// received agree, and prints both.
		log, err := os.ReadFile(tasks["consume"].artifactPath(t, "executor-logs"))
		require.NoError(t, err)
		assert.Equal(t, "greeting: hello alex length: 10\n", string(log))
	})

	t.Run("a run with the same inputs reuses the cached tasks", func(t *testing.T) {
		before := len(attemptContainers(t))
		cached := s.waitFor(s.createRun("greet alex again", pipelineID, versionID, "alex").RunID, "SUCCEEDED", "FAILED")
		require.Equal(t, "SUCCEEDED", cached.State)

		tasks := s.tasks(cached.RunID)
		assert.Equal(t, "CACHED", tasks["produce"].State)
		assert.Equal(t, "CACHED", tasks["consume"].State)
		assert.Len(t, attemptContainers(t), before, "a cache hit launches nothing")
	})

	t.Run("a failing component fails its task and the run", func(t *testing.T) {
		failed := s.waitFor(s.createRun("greet fail", pipelineID, versionID, "fail").RunID, "SUCCEEDED", "FAILED")
		require.Equal(t, "FAILED", failed.State)

		tasks := s.tasks(failed.RunID)
		assert.Equal(t, "FAILED", tasks["produce"].State)
		assert.Contains(t, tasks["produce"].StatusMetadata.Message, "exited with code 7")
		assert.Equal(t, "FAILED", tasks["ROOT"].State)
		assert.NotContains(t, tasks, "consume", "a task downstream of a failure never starts")

		// The log that explains the failure is retained and linked.
		log, err := os.ReadFile(tasks["produce"].artifactPath(t, "executor-logs"))
		require.NoError(t, err)
		assert.Contains(t, string(log), "asked to fail")
	})

	t.Run("a task that fails once is retried, and its result reused afterwards", func(t *testing.T) {
		flaky := s.waitFor(s.createRun("greet flaky", pipelineID, versionID, "flaky").RunID, "SUCCEEDED", "FAILED")
		require.Equal(t, "SUCCEEDED", flaky.State)

		tasks := s.tasks(flaky.RunID)
		assert.Equal(t, "SUCCEEDED", tasks["produce"].State)
		assert.Equal(t, "SUCCEEDED", tasks["consume"].State)
		// The task's log is the one of the attempt that succeeded.
		log, err := os.ReadFile(tasks["produce"].artifactPath(t, "executor-logs"))
		require.NoError(t, err)
		assert.Contains(t, string(log), "producing for flaky")
		assert.NotContains(t, string(log), "the first attempt fails")

		// What the retry produced is a result like any other.
		before := len(attemptContainers(t))
		again := s.waitFor(s.createRun("greet flaky again", pipelineID, versionID, "flaky").RunID, "SUCCEEDED", "FAILED")
		require.Equal(t, "SUCCEEDED", again.State)
		assert.Equal(t, "CACHED", s.tasks(again.RunID)["produce"].State)
		assert.Len(t, attemptContainers(t), before, "a cache hit launches nothing")
	})

	t.Run("finished runs leave nothing behind", func(t *testing.T) {
		assert.Empty(t, attemptContainers(t))
		assert.Empty(t, stagingEntries(t, s))
	})

	t.Run("an unsupported pipeline is rejected at submission", func(t *testing.T) {
		spec := pipelineSpec(t, "greet.yaml")
		// A task that needs a GPU must not be run without one.
		executors := spec["deploymentSpec"].(map[string]any)["executors"].(map[string]any)
		executors["exec-produce"].(map[string]any)["container"].(map[string]any)["resources"] = map[string]any{"accelerator": map[string]any{"type": "nvidia.com/gpu", "count": 1}}

		status, message := s.call(http.MethodPost, "/runs", map[string]any{
			"display_name":   "with a GPU",
			"pipeline_spec":  spec,
			"runtime_config": map[string]any{"parameters": map[string]string{"name": "alex"}},
		}, nil)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Contains(t, message, `task "produce" uses an accelerator`)
	})

	t.Run("operations that need Kubernetes are rejected with a reason", func(t *testing.T) {
		status, message := s.call(http.MethodPost, "/recurringruns", map[string]any{"display_name": "nightly"}, nil)
		assert.Equal(t, http.StatusNotImplemented, status)
		assert.Contains(t, message, "Recurring runs need the scheduled-workflow controller")

		status, message = s.call(http.MethodPost, "/runs/"+succeeded.RunID+":retry", nil, nil)
		assert.Equal(t, http.StatusNotImplemented, status)
		assert.Contains(t, message, "cannot retry a run yet. Create a new run instead")

		var health struct {
			Capabilities map[string]struct {
				Supported bool   `json:"supported"`
				Reason    string `json:"reason"`
			} `json:"capabilities"`
		}
		s.get("/healthz", &health)
		assert.False(t, health.Capabilities["recurring_runs"].Supported)
		assert.NotEmpty(t, health.Capabilities["recurring_runs"].Reason)
	})

	t.Run("a run can be stopped and then deleted", func(t *testing.T) {
		slow := s.createRun("greet slow, stopped", pipelineID, versionID, "slow")
		require.Eventually(t, func() bool { return len(attemptContainers(t)) == 1 }, time.Minute, 200*time.Millisecond,
			"the slow task's container must be running before the run is stopped")

		// A run that is still executing cannot be deleted.
		status, message := s.call(http.MethodDelete, "/runs/"+slow.RunID, nil, nil)
		assert.Equal(t, http.StatusBadRequest, status, message)
		assert.Contains(t, message, "has not finished")

		status, message = s.call(http.MethodPost, "/runs/"+slow.RunID+":terminate", nil, nil)
		require.Equal(t, http.StatusOK, status, message)
		stopped := s.waitFor(slow.RunID, "CANCELED", "FAILED", "SUCCEEDED")
		require.Equal(t, "CANCELED", stopped.State)

		tasks := s.tasks(slow.RunID)
		// The UI shows a failed task with this message as canceled.
		assert.Equal(t, "FAILED", tasks["produce"].State)
		assert.Equal(t, "terminated", tasks["produce"].StatusMetadata.Message)
		assert.NotContains(t, tasks, "consume")
		// The log shows how far the stopped task got.
		log, err := os.ReadFile(tasks["produce"].artifactPath(t, "executor-logs"))
		require.NoError(t, err)
		assert.Contains(t, string(log), "producing for slow")
		assert.Empty(t, attemptContainers(t), "the workload is stopped and released")
		assert.Empty(t, stagingEntries(t, s))

		status, message = s.call(http.MethodDelete, "/runs/"+slow.RunID, nil, nil)
		require.Equal(t, http.StatusOK, status, message)
		status, _ = s.call(http.MethodGet, "/runs/"+slow.RunID, nil, nil)
		assert.Equal(t, http.StatusNotFound, status)
	})

	t.Run("a restarted server continues an interrupted run with the same container", func(t *testing.T) {
		lingering := s.createRun("greet linger", pipelineID, versionID, "linger")
		require.Eventually(t, func() bool { return len(attemptContainers(t)) == 1 }, time.Minute, 200*time.Millisecond,
			"the task's container must be running before the crash")
		container := attemptContainers(t)[0]
		before := s.tasks(lingering.RunID)["produce"]
		require.Equal(t, "RUNNING", before.State)

		s.kill()
		require.Equal(t, []string{container}, attemptContainers(t), "a crashed server cannot stop its workload")
		s.start()

		// The new server finds the container by its labels and waits for it:
		// it neither stops it nor starts another.
		time.Sleep(2 * time.Second)
		require.Equal(t, []string{container}, attemptContainers(t))

		finished := s.waitFor(lingering.RunID, "FAILED", "SUCCEEDED")
		tasks := s.tasks(lingering.RunID)
		require.Equal(t, "SUCCEEDED", finished.State, "produce: %s", tasks["produce"].StatusMetadata.Message)
		assert.Equal(t, before.TaskID, tasks["produce"].TaskID, "the task that was running is the one that finished")
		assert.Equal(t, "SUCCEEDED", tasks["produce"].State)
		// The run went on from there: the next task got the first one's output.
		assert.Equal(t, "SUCCEEDED", tasks["consume"].State)
		greeting, err := os.ReadFile(tasks["produce"].artifactPath(t, "greeting"))
		require.NoError(t, err)
		assert.Equal(t, "hello linger", string(greeting))
		log, err := os.ReadFile(tasks["produce"].artifactPath(t, "executor-logs"))
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(log), "producing for linger"), "the component ran once")

		assert.Empty(t, attemptContainers(t))
		assert.Empty(t, stagingEntries(t, s))

		// What finished before the crash is intact.
		var kept run
		s.get("/runs/"+succeeded.RunID, &kept)
		assert.Equal(t, "SUCCEEDED", kept.State)
		greeting, err = os.ReadFile(s.tasks(succeeded.RunID)["produce"].artifactPath(t, "greeting"))
		require.NoError(t, err)
		assert.Equal(t, "hello alex", string(greeting))
	})

	t.Run("a run stopped while the server was down is stopped when it is back", func(t *testing.T) {
		slow := s.createRun("greet slow, server down", pipelineID, versionID, "slow")
		require.Eventually(t, func() bool { return len(attemptContainers(t)) == 1 }, time.Minute, 200*time.Millisecond)
		// The stop request is recorded, and the server dies before acting
		// on it.
		status, message := s.call(http.MethodPost, "/runs/"+slow.RunID+":terminate", nil, nil)
		require.Equal(t, http.StatusOK, status, message)
		s.kill()
		s.start()

		stopped := s.waitFor(slow.RunID, "CANCELED", "FAILED", "SUCCEEDED")
		assert.Equal(t, "CANCELED", stopped.State)
		assert.Empty(t, attemptContainers(t), "the container left running is stopped and released")
		assert.Empty(t, stagingEntries(t, s))
	})

	t.Run("garbage collection finds nothing left by these runs", func(t *testing.T) {
		// Every run above released what it held, including the ones that
		// were stopped, failed or interrupted.
		var report struct {
			Settled  []string          `json:"settled"`
			Kept     map[string]string `json:"kept"`
			Attempts int               `json:"attempts"`
		}
		status, message := s.call(http.MethodPost, "/runtime/garbage-collection", nil, &report)
		require.Equal(t, http.StatusOK, status, message)
		assert.Empty(t, report.Settled)
		assert.Empty(t, report.Kept)
		assert.Zero(t, report.Attempts)

		status, _ = s.call(http.MethodGet, "/runtime/garbage-collection", nil, nil)
		assert.Equal(t, http.StatusMethodNotAllowed, status)
	})

	t.Run("a second server over the same data does not start a second worker", func(t *testing.T) {
		// Whatever started the first server may have died without a trace
		// of it. A second worker would pick up the same runs and launch
		// their tasks again.
		output := s.startSecond(60 * time.Second)
		assert.Contains(t, output, "already executes the runs of this installation")
		assert.Contains(t, output, fmt.Sprintf("process %d", s.process.Process.Pid))

		// It is the database the two must not share. A second server that
		// stages its tasks somewhere else would still execute the same runs.
		elsewhere := "RUNTIME_STAGINGROOT=" + filepath.Join(t.TempDir(), "staging")
		output = s.startSecond(60*time.Second, elsewhere)
		assert.Contains(t, output, "already executes the runs of this installation",
			"a second worker over the same database started, with another staging directory")

		// The first one is not disturbed.
		var kept run
		s.get("/runs/"+succeeded.RunID, &kept)
		assert.Equal(t, "SUCCEEDED", kept.State)
	})

	t.Run("a termination signal stops the server", func(t *testing.T) {
		// Without a cluster nothing kills a server that ignores the signal:
		// whatever started it, a launcher or a service manager, would hang.
		require.NoError(t, s.terminate(10*time.Second), "the server must exit cleanly by itself")

		// It stopped without damage: a new server serves the same data.
		s.start()
		var kept run
		s.get("/runs/"+succeeded.RunID, &kept)
		assert.Equal(t, "SUCCEEDED", kept.State)
	})
}

// The subprocess executor runs the same kind of pipeline with no Docker
// daemon at all, as long as its components are lightweight Python components.
// Each task installs its packages from the package index into a virtual
// environment of its own, so the test needs network access and python3 with
// the venv module.
func TestRunsLightweightPythonComponentsWithoutDocker(t *testing.T) {
	requireSuite(t)
	s := newServer(t)
	s.executor = "subprocess"
	s.start()

	t.Run("a pipeline of Python components runs as host processes", func(t *testing.T) {
		var created run
		status, message := s.call(http.MethodPost, "/runs", map[string]any{
			"display_name":  "python artifacts",
			"pipeline_spec": pipelineSpec(t, "python_artifacts.yaml"),
		}, &created)
		require.Equal(t, http.StatusOK, status, message)
		finished := s.waitWithin(10*time.Minute, created.RunID, "SUCCEEDED", "FAILED")
		tasks := s.tasks(created.RunID)
		require.Equal(t, "SUCCEEDED", finished.State, "gen-data: %s; train-model: %s",
			tasks["gen-data"].StatusMetadata.Message, tasks["train-model"].StatusMetadata.Message)
		assert.Equal(t, "SUCCEEDED", tasks["gen-data"].State)
		assert.Equal(t, "SUCCEEDED", tasks["train-model"].State)

		// The artifact one task wrote and the next one read is in the
		// artifact root, and the log says the image was not used.
		dataset, err := os.ReadFile(tasks["gen-data"].artifactPath(t, "Output"))
		require.NoError(t, err)
		assert.NotEmpty(t, dataset)
		log, err := os.ReadFile(tasks["gen-data"].artifactPath(t, "executor-logs"))
		require.NoError(t, err)
		assert.Contains(t, string(log), `ignores this component's image "python:3.11"`)

		// Each attempt's virtual environment is gone with its staging.
		assert.Empty(t, stagingEntries(t, s))
	})

	t.Run("a component that needs its image is rejected at submission", func(t *testing.T) {
		status, message := s.call(http.MethodPost, "/runs", map[string]any{
			"display_name":   "containers",
			"pipeline_spec":  pipelineSpec(t, "greet.yaml"),
			"runtime_config": map[string]any{"parameters": map[string]string{"name": "alex"}},
		}, nil)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Contains(t, message, "the configured executor cannot run this pipeline")
		assert.Contains(t, message, `task "produce" uses a component that needs its container image`)
		assert.Contains(t, message, "Use the Docker executor")
	})
}

// Tasks of a run exchange files through a workspace: one writes a file there
// and passes its path on, the next reads it. The workspace is a host
// directory that exists for the duration of the run. A container has it
// mounted at the workspace path; a host process is given the directory
// itself, and the path is recorded the same way for both.
func TestTasksShareAWorkspace(t *testing.T) {
	requireSuite(t)
	for _, executor := range []string{"docker", "subprocess"} {
		t.Run(executor, func(t *testing.T) {
			s := newServer(t)
			s.executor = executor
			s.start()
			pipelineID, versionID := s.uploadPipeline("workspace", "python_workspace.yaml")

			var created run
			status, message := s.call(http.MethodPost, "/runs", map[string]any{
				"display_name":               "shared workspace",
				"pipeline_version_reference": map[string]string{"pipeline_id": pipelineID, "pipeline_version_id": versionID},
			}, &created)
			require.Equal(t, http.StatusOK, status, message)
			finished := s.waitWithin(10*time.Minute, created.RunID, "SUCCEEDED", "FAILED")
			tasks := s.tasks(created.RunID)
			require.Equal(t, "SUCCEEDED", finished.State, "write: %s; read: %s",
				tasks["write-to-workspace"].StatusMetadata.Message, tasks["read-from-workspace"].StatusMetadata.Message)

			assert.Equal(t, "/kfp-workspace/data/test_file.txt", tasks["write-to-workspace"].outputParameter(t, "Output"))
			assert.Equal(t, "Hello from workspace!", tasks["read-from-workspace"].outputParameter(t, "Output"))

			// The run is over, and so is its workspace.
			workspaces, err := os.ReadDir(filepath.Join(s.data, "runtime", "workspaces"))
			require.NoError(t, err)
			assert.Empty(t, workspaces)
			assert.Empty(t, stagingEntries(t, s))
			// With nothing left to clean up, the run can be deleted.
			status, message = s.call(http.MethodDelete, "/runs/"+created.RunID, nil, nil)
			assert.Equal(t, http.StatusOK, status, message)
		})
	}
}

// A container runs as its image's user, root unless the image says otherwise.
// On a Linux host, where the server is usually not root, what such a
// container writes with a restrictive mode is unreadable to the server. The
// task succeeded all the same: its outputs are recorded and published, and
// nothing of it is left behind. (On macOS the server can read what a
// container wrote whatever its mode, and this passes either way.)
func TestCollectsOutputsOnlyTheContainersUserCanRead(t *testing.T) {
	requireSuite(t)
	s := newServer(t)
	s.start()
	pipelineID, versionID := s.uploadPipeline("private-outputs", "private_outputs.yaml")

	var created run
	status, message := s.call(http.MethodPost, "/runs", map[string]any{
		"display_name":               "private outputs",
		"pipeline_version_reference": map[string]string{"pipeline_id": pipelineID, "pipeline_version_id": versionID},
	}, &created)
	require.Equal(t, http.StatusOK, status, message)
	finished := s.waitFor(created.RunID, "SUCCEEDED", "FAILED")
	tasks := s.tasks(created.RunID)
	require.Equal(t, "SUCCEEDED", finished.State, "train: %s; evaluate: %s",
		tasks["train"].StatusMetadata.Message, tasks["evaluate"].StatusMetadata.Message)

	assert.EqualValues(t, 15, tasks["train"].outputParameter(t, "size"))
	weights, err := os.ReadFile(filepath.Join(tasks["train"].artifactPath(t, "model"), "nested", "weights"))
	require.NoError(t, err)
	assert.Equal(t, "private weights", string(weights))
	// "evaluate" exits nonzero unless the model and the size it received
	// agree, and prints both.
	log, err := os.ReadFile(tasks["evaluate"].artifactPath(t, "executor-logs"))
	require.NoError(t, err)
	assert.Equal(t, "weights: private weights size: 15\n", string(log))

	assert.Empty(t, attemptContainers(t))
	assert.Empty(t, stagingEntries(t, s))
	status, message = s.call(http.MethodDelete, "/runs/"+created.RunID, nil, nil)
	assert.Equal(t, http.StatusOK, status, message)
}

// A run that was in flight when the server stopped belongs to the executor
// that started it. Started with the other executor, the server does not
// come up: it says which runs keep it from doing so, as the last thing it
// prints, and leaves them as they are. Started again with their executor, it
// continues them.
func TestUnfinishedRunsKeepAnInstallationWithTheirExecutor(t *testing.T) {
	requireSuite(t)
	s := newServer(t)
	s.start()
	pipelineID, versionID := s.uploadPipeline("greet", "greet.yaml")
	slow := s.createRun("greet slow", pipelineID, versionID, "slow")
	require.Eventually(t, func() bool { return len(attemptContainers(t)) == 1 }, time.Minute, 200*time.Millisecond,
		"the task's container must be running before the server stops")
	container := attemptContainers(t)[0]
	require.NoError(t, s.terminate(10*time.Second))
	require.Equal(t, []string{container}, attemptContainers(t), "stopping the server leaves a running task running")

	s.executor = "subprocess"
	output := s.startSecond(60 * time.Second)
	require.Contains(t, output, "1 unfinished runs were started with another executor than subprocess")
	require.Contains(t, output, slow.RunID+" (docker)")
	// Whoever started the server shows the end of what it printed: "kfp
	// local" its last fifteen lines. The reason is there, and nothing of
	// the server was started over these runs first.
	lines := strings.Split(strings.TrimSpace(output), "\n")
	shown := strings.Join(lines[max(0, len(lines)-15):], "\n")
	assert.Contains(t, shown, "Start with the executor they belong to", "the reason is not in what the server printed last")
	assert.NotContains(t, output, "goroutine ", "the reason is followed by a dump of the server's stacks")
	assert.NotContains(t, output, "Starting RPC server", "the server began to serve before it refused to start")
	require.Equal(t, []string{container}, attemptContainers(t))

	// Nothing about the run was changed, and its executor continues it.
	s.executor = "docker"
	s.start()
	var kept run
	s.get("/runs/"+slow.RunID, &kept)
	require.Equal(t, "RUNNING", kept.State, "a server that could not execute the run gave it another state")
	time.Sleep(2 * time.Second)
	require.Equal(t, []string{container}, attemptContainers(t), "the run is continued with the container it had")

	status, message := s.call(http.MethodPost, "/runs/"+slow.RunID+":terminate", nil, nil)
	require.Equal(t, http.StatusOK, status, message)
	canceled := s.waitFor(slow.RunID, "CANCELED", "FAILED", "SUCCEEDED")
	require.Equal(t, "CANCELED", canceled.State)
	require.Eventually(t, func() bool { return len(attemptContainers(t)) == 0 }, time.Minute, 200*time.Millisecond)

	// With nothing unfinished, the other executor starts.
	require.NoError(t, s.terminate(10*time.Second))
	s.executor = "subprocess"
	s.start()
}

// The worker can be a process of its own beside an API server that executes
// nothing itself, sharing its database.
func TestRunsAreExecutedByAnIndependentWorker(t *testing.T) {
	requireSuite(t)
	s := newServer(t)
	s.extraEnvironment = []string{"RUNTIME_WORKER=external"}
	s.start()
	pipelineID, versionID := s.uploadPipeline("greet", "greet.yaml")

	// Without a worker the server accepts the run and leaves it pending.
	created := s.createRun("greet alex", pipelineID, versionID, "alex")
	time.Sleep(3 * time.Second)
	var waiting run
	s.get("/runs/"+created.RunID, &waiting)
	require.Equal(t, "PENDING", waiting.State, "the API server must not execute runs itself")
	status, message := s.call(http.MethodPost, "/runtime/garbage-collection", nil, nil)
	assert.Equal(t, http.StatusNotImplemented, status, message)

	stopWorker := s.startIndependentWorker()
	finished := s.waitFor(created.RunID, "SUCCEEDED", "FAILED")
	tasks := s.tasks(created.RunID)
	require.Equal(t, "SUCCEEDED", finished.State, "produce: %s", tasks["produce"].StatusMetadata.Message)
	greeting, err := os.ReadFile(tasks["produce"].artifactPath(t, "greeting"))
	require.NoError(t, err)
	assert.Equal(t, "hello alex", string(greeting))

	require.NoError(t, stopWorker(), "the worker must exit cleanly on a termination signal")
}
