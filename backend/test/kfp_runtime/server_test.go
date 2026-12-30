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

// Package kfpruntime tests the real API server binary on the KFP runtime,
// without Kubernetes.
//
// It needs Docker, and only runs with KFP_RUNTIME_E2E set. It takes about ten
// minutes:
//
//	KFP_RUNTIME_E2E=1 go test ./backend/test/kfp_runtime -count=1 -timeout 60m
package kfpruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// enableEnv opts in to this suite.
const enableEnv = "KFP_RUNTIME_E2E"

// attemptLabel is on every container the Docker executor creates.
const attemptLabel = "pipelines.kubeflow.org/attempt-id"

// binary is the API server built once for the suite.
var binary string

func TestMain(m *testing.M) {
	if os.Getenv(enableEnv) == "" {
		// Each test skips with an explanation.
		os.Exit(m.Run())
	}
	directory, err := os.MkdirTemp("", "kfp-runtime-e2e")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binary = filepath.Join(directory, "apiserver")
	build := exec.Command("go", "build", "-o", binary, "./backend/src/apiserver")
	build.Dir = repositoryRoot()
	if output, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to build the API server: %v\n%s", err, output)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(directory)
	os.Exit(code)
}

func repositoryRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

// requireSuite skips unless the suite is enabled.
func requireSuite(t *testing.T) {
	t.Helper()
	if os.Getenv(enableEnv) == "" {
		t.Skipf("set %s=1 to run the KFP runtime end-to-end suite; it builds the API server and needs Docker", enableEnv)
	}
}

// dockerHost returns the daemon's address, for a process with another HOME.
func dockerHost(t *testing.T) string {
	t.Helper()
	if host := os.Getenv("DOCKER_HOST"); host != "" {
		return host
	}
	output, err := exec.Command("docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
	require.NoError(t, err, "the suite needs a reachable Docker daemon")
	return strings.TrimSpace(string(output))
}

// server is one API server process over a data directory.
type server struct {
	t       *testing.T
	data    string
	home    string
	base    string
	logPath string
	// executor is the workload executor the server is started with.
	executor string
	// extraEnvironment is added to the server's and worker's environment.
	extraEnvironment []string
	// rpcPort is the gRPC port of the running server.
	rpcPort int
	process *exec.Cmd
	// exited receives how the current process ended.
	exited chan error
}

// freePort returns a TCP port that was free a moment ago.
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// newServer returns a server over a new data directory. Start it with start.
func newServer(t *testing.T) *server {
	t.Helper()
	root := t.TempDir()
	return &server{t: t, data: filepath.Join(root, "data"), home: filepath.Join(root, "home"), logPath: filepath.Join(root, "apiserver.log"), executor: "docker"}
}

// start launches the API server and waits until it is ready. Data is kept
// across restarts.
func (s *server) start() {
	s.t.Helper()
	require.NoError(s.t, os.MkdirAll(s.home, 0o755))
	httpPort, rpcPort := freePort(s.t), freePort(s.t)
	s.base = fmt.Sprintf("http://127.0.0.1:%d/apis/v2", httpPort)

	logFile, err := os.OpenFile(s.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(s.t, err)
	s.rpcPort = rpcPort
	s.process = exec.Command(binary,
		"--config="+filepath.Join(repositoryRoot(), "backend", "src", "apiserver", "config"),
		"--sampleconfig=",
		fmt.Sprintf("--rpcPortFlag=127.0.0.1:%d", rpcPort),
		fmt.Sprintf("--httpPortFlag=127.0.0.1:%d", httpPort),
		"-logtostderr=true",
	)
	s.process.Env = s.environment()
	s.process.Stdout, s.process.Stderr = logFile, logFile
	require.NoError(s.t, s.process.Start())
	logFile.Close()

	exited := make(chan error, 1)
	process := s.process
	go func() { exited <- process.Wait() }()
	s.exited = exited
	s.t.Cleanup(func() {
		process.Process.Kill()
		<-exited
		if s.t.Failed() {
			if log, err := os.ReadFile(s.logPath); err == nil {
				s.t.Logf("API server log:\n%s", tail(string(log), 60))
			}
		}
	})

	deadline := time.Now().Add(90 * time.Second)
	for {
		response, err := http.Get(s.base + "/healthz")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		select {
		case err := <-exited:
			exited <- err
			log, _ := os.ReadFile(s.logPath)
			s.t.Fatalf("the API server exited during startup: %v\n%s", err, tail(string(log), 40))
		default:
		}
		require.True(s.t, time.Now().Before(deadline), "the API server did not become healthy")
		time.Sleep(200 * time.Millisecond)
	}
}

// startSecond starts another server over the same data and returns its output
// once it exits, or fails after the timeout.
func (s *server) startSecond(timeout time.Duration, extraEnvironment ...string) string {
	s.t.Helper()
	second := exec.Command(binary,
		"--config="+filepath.Join(repositoryRoot(), "backend", "src", "apiserver", "config"),
		"--sampleconfig=",
		fmt.Sprintf("--rpcPortFlag=127.0.0.1:%d", freePort(s.t)),
		fmt.Sprintf("--httpPortFlag=127.0.0.1:%d", freePort(s.t)),
		"-logtostderr=true",
	)
	second.Env = append(s.environment(), extraEnvironment...)
	var output bytes.Buffer
	second.Stdout, second.Stderr = &output, &output
	require.NoError(s.t, second.Start())
	exited := make(chan error, 1)
	go func() { exited <- second.Wait() }()
	select {
	case err := <-exited:
		require.Error(s.t, err, "the second server exited as if it had done its work")
	case <-time.After(timeout):
		second.Process.Kill()
		<-exited
		s.t.Fatalf("a second server over the same data was still running after %s:\n%s", timeout, tail(output.String(), 20))
	}
	return output.String()
}

// environment returns the server's environment, without any Kubernetes access.
func (s *server) environment() []string {
	return append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + s.home,
		"KUBECONFIG=" + filepath.Join(s.home, "absent-kubeconfig"),
		"DOCKER_HOST=" + s.dockerHost(),
		"DBDRIVERNAME=sqlite",
		"DBCONFIG_SQLITECONFIG_PATH=" + filepath.Join(s.data, "metadata.sqlite"),
		"OBJECTSTORECONFIG_LOCALROOT=" + s.artifactRoot(),
		"RUNTIME_ENGINE=kfp",
		"RUNTIME_EXECUTOR=" + s.executor,
		"POD_NAMESPACE=local",
	}, s.extraEnvironment...)
}

// startIndependentWorker starts a worker for a server with
// RUNTIME_WORKER=external. The returned function stops it and reports how it
// exited.
func (s *server) startIndependentWorker() func() error {
	s.t.Helper()
	logFile, err := os.OpenFile(s.logPath+".worker", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(s.t, err)
	worker := exec.Command(binary,
		"--config="+filepath.Join(repositoryRoot(), "backend", "src", "apiserver", "config"),
		"--sampleconfig=",
		"-runtimeWorkerOnly",
		"-logtostderr=true",
	)
	worker.Env = append(s.environment(), fmt.Sprintf("RUNTIME_APISERVERADDRESS=127.0.0.1:%d", s.rpcPort))
	worker.Stdout, worker.Stderr = logFile, logFile
	require.NoError(s.t, worker.Start())
	logFile.Close()
	exited := make(chan error, 1)
	go func() { exited <- worker.Wait() }()
	s.t.Cleanup(func() {
		worker.Process.Kill()
		if s.t.Failed() {
			if log, err := os.ReadFile(s.logPath + ".worker"); err == nil {
				s.t.Logf("worker log:\n%s", tail(string(log), 40))
			}
		}
	})
	return func() error {
		require.NoError(s.t, worker.Process.Signal(syscall.SIGTERM))
		select {
		case err := <-exited:
			return err
		case <-time.After(15 * time.Second):
			return fmt.Errorf("the worker was still running 15s after SIGTERM")
		}
	}
}

// terminate signals the server and returns how it exited. It must exit by
// itself.
func (s *server) terminate(timeout time.Duration) error {
	s.t.Helper()
	require.NoError(s.t, s.process.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-s.exited:
		s.exited <- err
		return err
	case <-time.After(timeout):
		return fmt.Errorf("the API server was still running %s after SIGTERM", timeout)
	}
}

// kill stops the server without letting it shut down, as a crash would.
func (s *server) kill() {
	s.t.Helper()
	require.NoError(s.t, s.process.Process.Kill())
	// Wait for the port and the database lock to be released.
	time.Sleep(500 * time.Millisecond)
}

func (s *server) artifactRoot() string {
	return filepath.Join(s.data, "artifacts")
}

func tail(text string, lines int) string {
	all := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}

// call sends a JSON request, decodes the response into result, and returns the
// status and any error message.
func (s *server) call(method, path string, body, result any) (int, string) {
	s.t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(s.t, err)
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, s.base+path, reader)
	require.NoError(s.t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(s.t, err)
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	require.NoError(s.t, err)
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(content, &failure) != nil || failure.Message == "" {
			failure.Message = string(content)
		}
		return response.StatusCode, failure.Message
	}
	if result != nil {
		require.NoError(s.t, json.Unmarshal(content, result), string(content))
	}
	return response.StatusCode, ""
}

// firstLogLine follows the log of a task and returns its first line, which must
// arrive while the task still runs.
func (s *server) firstLogLine(runID, taskID string) string {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/runs/"+runID+"/nodes/"+taskID+"/log?follow=true", nil)
		require.NoError(s.t, err)
		response, err := http.DefaultClient.Do(request)
		require.NoError(s.t, err)
		if response.StatusCode == http.StatusOK {
			line, err := bufio.NewReader(response.Body).ReadString('\n')
			response.Body.Close()
			require.NoError(s.t, err)
			return line
		}
		response.Body.Close()
		require.Equal(s.t, http.StatusNotFound, response.StatusCode, "a task that is not launched yet has no log")
		time.Sleep(200 * time.Millisecond)
	}
	s.t.Fatalf("task %s had no log within the time limit", taskID)
	return ""
}

// get is call for a request that must succeed.
func (s *server) get(path string, result any) {
	s.t.Helper()
	status, message := s.call(http.MethodGet, path, nil, result)
	require.Equal(s.t, http.StatusOK, status, "%s: %s", path, message)
}

// pipelineSpec reads a testdata pipeline as a JSON object.
func pipelineSpec(t *testing.T, name string) map[string]any {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	spec := map[string]any{}
	require.NoError(t, yaml.Unmarshal(content, &spec))
	return spec
}

// uploadPipeline uploads a testdata pipeline and returns its ID and version ID.
func (s *server) uploadPipeline(name, file string) (string, string) {
	s.t.Helper()
	return s.uploadPipelineFile(name, filepath.Join("testdata", file))
}

// uploadPipelineFile uploads a pipeline and returns its ID and version ID.
func (s *server) uploadPipelineFile(name, path string) (string, string) {
	s.t.Helper()
	file := filepath.Base(path)
	content, err := os.ReadFile(path)
	require.NoError(s.t, err)
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	part, err := writer.CreateFormFile("uploadfile", file)
	require.NoError(s.t, err)
	_, err = part.Write(content)
	require.NoError(s.t, err)
	require.NoError(s.t, writer.Close())

	response, err := http.Post(s.base+"/pipelines/upload?name="+name, writer.FormDataContentType(), &form)
	require.NoError(s.t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(s.t, err)
	require.Equal(s.t, http.StatusOK, response.StatusCode, string(body))
	var pipeline struct {
		PipelineID string `json:"pipeline_id"`
	}
	require.NoError(s.t, json.Unmarshal(body, &pipeline))

	var versions struct {
		PipelineVersions []struct {
			PipelineVersionID string `json:"pipeline_version_id"`
		} `json:"pipeline_versions"`
	}
	s.get("/pipelines/"+pipeline.PipelineID+"/versions", &versions)
	require.Len(s.t, versions.PipelineVersions, 1)
	return pipeline.PipelineID, versions.PipelineVersions[0].PipelineVersionID
}

// run is the part of a run the tests read.
type run struct {
	RunID       string `json:"run_id"`
	DisplayName string `json:"display_name"`
	State       string `json:"state"`
	FinishedAt  string `json:"finished_at"`
}

// task is the part of a task the tests read.
type task struct {
	TaskID         string `json:"task_id"`
	Name           string `json:"name"`
	State          string `json:"state"`
	StatusMetadata struct {
		Message string `json:"message"`
	} `json:"status_metadata"`
	Outputs struct {
		Parameters []struct {
			Key   string `json:"parameter_key"`
			Value any    `json:"value"`
		} `json:"parameters"`
		Artifacts []struct {
			Key       string `json:"artifact_key"`
			Artifacts []struct {
				URI string `json:"uri"`
			} `json:"artifacts"`
		} `json:"artifacts"`
	} `json:"outputs"`
}

// outputParameter returns the value of the task's output parameter.
func (t task) outputParameter(test *testing.T, key string) any {
	test.Helper()
	for _, output := range t.Outputs.Parameters {
		if output.Key == key {
			return output.Value
		}
	}
	test.Fatalf("task %s has no output parameter %q", t.Name, key)
	return nil
}

// artifactPath returns where the task's output artifact is stored.
func (t task) artifactPath(test *testing.T, key string) string {
	test.Helper()
	for _, output := range t.Outputs.Artifacts {
		if output.Key == key {
			require.Len(test, output.Artifacts, 1)
			path, isFile := strings.CutPrefix(output.Artifacts[0].URI, "file://")
			require.True(test, isFile, output.Artifacts[0].URI)
			return filepath.FromSlash(path)
		}
	}
	test.Fatalf("task %s has no output artifact %q", t.Name, key)
	return ""
}

// createRun submits a run with the given "name" parameter.
func (s *server) createRun(displayName, pipelineID, versionID, name string) run {
	s.t.Helper()
	var created run
	status, message := s.call(http.MethodPost, "/runs", map[string]any{
		"display_name":               displayName,
		"pipeline_version_reference": map[string]string{"pipeline_id": pipelineID, "pipeline_version_id": versionID},
		"runtime_config":             map[string]any{"parameters": map[string]string{"name": name}},
	}, &created)
	require.Equal(s.t, http.StatusOK, status, message)
	return created
}

// dockerHost returns the daemon for the Docker executor, and none otherwise.
func (s *server) dockerHost() string {
	if s.executor != "docker" {
		return "unix://" + filepath.Join(s.home, "no-docker.sock")
	}
	return dockerHost(s.t)
}

// waitFor polls the run until it reaches one of the states.
func (s *server) waitFor(runID string, states ...string) run {
	s.t.Helper()
	return s.waitWithin(2*time.Minute, runID, states...)
}

// waitWithin is waitFor with a limit chosen by the caller.
func (s *server) waitWithin(limit time.Duration, runID string, states ...string) run {
	s.t.Helper()
	deadline := time.Now().Add(limit)
	for {
		var current run
		s.get("/runs/"+runID, &current)
		for _, state := range states {
			if current.State == state {
				return current
			}
		}
		require.True(s.t, time.Now().Before(deadline), "run %s is %s; waited for %v", runID, current.State, states)
		time.Sleep(300 * time.Millisecond)
	}
}

// tasks returns the run's tasks by name.
func (s *server) tasks(runID string) map[string]task {
	s.t.Helper()
	var listed struct {
		Tasks []task `json:"tasks"`
	}
	s.get("/runs/"+runID+"/tasks?page_size=100", &listed)
	byName := map[string]task{}
	for _, listedTask := range listed.Tasks {
		byName[listedTask.Name] = listedTask
	}
	return byName
}

// attemptContainers lists all KFP runtime containers. Nothing else may use the
// daemon meanwhile.
func attemptContainers(t *testing.T) []string {
	t.Helper()
	command := exec.Command("docker", "ps", "--all", "--quiet", "--filter", "label="+attemptLabel)
	output, err := command.Output()
	require.NoError(t, err)
	return strings.Fields(string(output))
}
