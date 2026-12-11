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

// Package docker runs KFP runtime workloads as containers on a local Docker
// daemon.
package docker

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
)

// Labels locate an attempt's container even when its ID was never recorded.
const (
	labelRunID     = "pipelines.kubeflow.org/run-id"
	labelTaskID    = "pipelines.kubeflow.org/task-id"
	labelAttemptID = "pipelines.kubeflow.org/attempt-id"
)

// Container statuses reported by the Docker daemon.
const (
	statusCreated = "created"
	statusRunning = "running"
	statusExited  = "exited"
)

// Mount binds a host directory or file into the container.
type Mount struct {
	HostPath      string
	ContainerPath string
}

// ContainerSpec is the container to run for one attempt.
type ContainerSpec struct {
	Identity runtime.TaskAttemptIdentity
	Image    string
	// Command is the executable followed by its arguments. It replaces the
	// image's entrypoint and command.
	Command []string
	Env     map[string]string
	Mounts  []Mount
	Limits  Limits
}

// ContainerState is the daemon's view of an attempt's container.
type ContainerState struct {
	ID       string
	Identity runtime.TaskAttemptIdentity
	// Image is the image the container was created from.
	Image    string
	Status   string
	ExitCode int
	// OOMKilled reports that the kernel killed the container for exceeding
	// its memory limit.
	OOMKilled bool
	// Error is the daemon's reason for a container that could not start.
	Error string
}

// Finished reports whether the container ran and stopped.
func (s ContainerState) Finished() bool {
	return s.Status == statusExited || s.Status == "dead"
}

// commandRunner runs the Docker CLI. Canceling ctx stops the CLI process, not
// the container it was observing.
type commandRunner func(ctx context.Context, env []string, stdout, stderr io.Writer, args ...string) error

// Engine manages attempt containers through the Docker CLI.
type Engine struct {
	run commandRunner
	// cpus is the number of CPUs the daemon has as Check learned it, or 0
	// when that is not known.
	cpus atomic.Int64
}

// NewEngine returns an Engine that invokes the given Docker CLI binary.
func NewEngine(binary string) *Engine {
	return &Engine{run: func(ctx context.Context, env []string, stdout, stderr io.Writer, args ...string) error {
		command := exec.CommandContext(ctx, binary, args...)
		command.Env = append(os.Environ(), env...)
		command.Stdout = stdout
		command.Stderr = stderr
		return command.Run()
	}}
}

// output runs a CLI command and returns its trimmed standard output.
func (e *Engine) output(ctx context.Context, env []string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	if err := e.run(ctx, env, &stdout, &stderr, args...); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Check verifies that the Docker CLI is installed and its daemon reachable.
func (e *Engine) Check(ctx context.Context) error {
	if _, err := e.output(ctx, nil, "version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("the Docker daemon is not reachable; install Docker and start the daemon: %w", err)
	}
	// Learned once here, for cpuLimit, rather than for every task.
	output, err := e.output(ctx, nil, "info", "--format", "{{.NCPU}}")
	cpus, parseErr := strconv.Atoi(output)
	if err == nil && (parseErr != nil || cpus <= 0) {
		err = fmt.Errorf("docker info reported %q CPUs", output)
	}
	if err != nil {
		glog.Warningf("The number of CPUs of the Docker daemon is not known, and tasks' CPU limits are passed to it as they are: %v", err)
		cpus = 0
	}
	e.cpus.Store(int64(cpus))
	return nil
}

// cpuLimit returns the --cpus to create a task's container with. Docker
// refuses a limit above the number of CPUs its daemon has, which such a host
// keeps to anyway, as a cluster's node with fewer CPUs than a limit does: the
// limit is lowered to that number.
func (e *Engine) cpuLimit(identity runtime.TaskAttemptIdentity, limit string) string {
	cpus := e.cpus.Load()
	requested, err := strconv.ParseFloat(limit, 64)
	if cpus <= 0 || err != nil || requested <= float64(cpus) {
		return limit
	}
	lowered := strconv.FormatInt(cpus, 10)
	glog.Infof("Attempt %s has a CPU limit of %s, and the Docker daemon has %s CPUs: the container is limited to %s", identity.AttemptID, limit, lowered, lowered)
	return lowered
}

// containerName is derived from the attempt so that creating the same attempt
// twice collides instead of launching a second container.
func containerName(identity runtime.TaskAttemptIdentity) string {
	return "kfp-" + identity.AttemptID
}

// Create creates, without starting, the attempt's container and returns its
// state. If the attempt already has a container, that container's state is
// returned and nothing is created.
func (e *Engine) Create(ctx context.Context, spec ContainerSpec) (ContainerState, error) {
	if err := spec.Identity.Validate(); err != nil {
		return ContainerState{}, err
	}
	if spec.Image == "" || len(spec.Command) == 0 {
		return ContainerState{}, errors.New("a container needs an image and a command; set both")
	}
	if existing, err := e.Find(ctx, spec.Identity); err != nil || existing != nil {
		if err != nil {
			return ContainerState{}, err
		}
		return *existing, nil
	}

	args := []string{
		"create",
		"--name", containerName(spec.Identity),
		"--label", labelRunID + "=" + spec.Identity.RunID,
		"--label", labelTaskID + "=" + spec.Identity.TaskID,
		"--label", labelAttemptID + "=" + spec.Identity.AttemptID,
		"--entrypoint", spec.Command[0],
	}
	// Values travel in a file that only this user can read, not in the CLI's
	// arguments, which other users on the host can read, and not in the
	// CLI's own environment either: a component that sets DOCKER_HOST, HOME
	// or PATH would then change which daemon, configuration and helper
	// programs this one call uses, and no other.
	names := make([]string, 0, len(spec.Env))
	for name := range spec.Env {
		names = append(names, name)
	}
	sort.Strings(names)
	var (
		envFile strings.Builder
		// byName are the variables the file cannot carry. The CLI is given
		// their names and reads their values from its own environment.
		byName []string
	)
	for _, name := range names {
		value := spec.Env[name]
		if name == "" || strings.ContainsAny(name, "=\r\n") {
			return ContainerState{}, fmt.Errorf("%q is not the name of an environment variable", name)
		}
		if strings.ContainsAny(value, "\r\n") || strings.ContainsAny(name, " \t#") {
			// The file has one variable to a line and no way to quote. The
			// one other way that keeps a value out of the arguments is the
			// CLI's own environment, under the variable's own name, which
			// is safe only for a name that means nothing to the CLI.
			if readByTheCLI(name) {
				return ContainerState{}, fmt.Errorf("the value of environment variable %q has more than one line, or its name has a space or '#', and the Docker CLI reads a variable of this name itself, so the value cannot be passed to the container without changing what the CLI does; use a value of one line or another name", name)
			}
			args = append(args, "--env", name)
			byName = append(byName, name+"="+value)
			continue
		}
		envFile.WriteString(name + "=" + value + "\n")
	}
	if envFile.Len() > 0 {
		file, err := os.CreateTemp("", "kfp-env-*")
		if err != nil {
			return ContainerState{}, fmt.Errorf("failed to write the container's environment: %w", err)
		}
		defer os.Remove(file.Name())
		_, err = file.WriteString(envFile.String())
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return ContainerState{}, fmt.Errorf("failed to write the container's environment: %w", err)
		}
		args = append(args, "--env-file", file.Name())
	}
	for _, mount := range spec.Mounts {
		option, err := mountOption("type=bind", "source="+mount.HostPath, "target="+mount.ContainerPath)
		if err != nil {
			return ContainerState{}, err
		}
		args = append(args, "--mount", option)
	}
	if spec.Limits.CPUs != "" {
		args = append(args, "--cpus", e.cpuLimit(spec.Identity, spec.Limits.CPUs))
	}
	if spec.Limits.MemoryBytes > 0 {
		args = append(args, "--memory", strconv.FormatInt(spec.Limits.MemoryBytes, 10))
	}
	args = append(args, spec.Image)
	args = append(args, spec.Command[1:]...)

	if _, err := e.output(ctx, byName, args...); err != nil {
		// A concurrent or earlier create for the same attempt owns the name.
		if existing, findErr := e.Find(ctx, spec.Identity); findErr == nil && existing != nil {
			return *existing, nil
		}
		return ContainerState{}, err
	}
	created, err := e.Find(ctx, spec.Identity)
	if err != nil {
		return ContainerState{}, err
	}
	if created == nil {
		return ContainerState{}, fmt.Errorf("container for attempt %q is missing right after creation; check whether another process removes KFP containers", spec.Identity.AttemptID)
	}
	return *created, nil
}

// cliVariables are variables that the Docker CLI, the libraries it is built
// from, or the loader that starts it read, beside those that start with one
// of cliVariablePrefixes.
var cliVariables = map[string]bool{
	"HOME": true, "USERPROFILE": true, "USER": true, "PATH": true, "TMPDIR": true, "TERM": true, "NO_COLOR": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
	"SSH_AUTH_SOCK": true, "KUBECONFIG": true,
	"GODEBUG": true, "GOTRACEBACK": true, "GOMAXPROCS": true, "GOGC": true, "GOMEMLIMIT": true,
}

var cliVariablePrefixes = []string{"DOCKER_", "BUILDKIT_", "COMPOSE_", "XDG_", "SSL_CERT_", "LD_", "DYLD_"}

// readByTheCLI reports whether setting the variable in the Docker CLI's
// environment could change what the CLI does: it is one the CLI is known to
// read, or one this process has, which the CLI inherits for a reason this
// code cannot know.
func readByTheCLI(name string) bool {
	if _, inherited := os.LookupEnv(name); inherited {
		return true
	}
	upper := strings.ToUpper(name)
	if cliVariables[upper] {
		return true
	}
	for _, prefix := range cliVariablePrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// Start starts a container that has never run. It refuses any other status:
// Docker would rerun an exited container, repeating the attempt's
// computation. The status is read here rather than taken from the caller so
// that a stale view cannot authorize a rerun.
func (e *Engine) Start(ctx context.Context, id string) error {
	state, err := e.Inspect(ctx, id)
	if err != nil {
		return err
	}
	if state == nil {
		return fmt.Errorf("container %s does not exist; create it before starting it", id)
	}
	if state.Status != statusCreated {
		return fmt.Errorf("container %s is %s, not %s; it was already started", id, state.Status, statusCreated)
	}
	_, err = e.output(ctx, nil, "start", id)
	return err
}

// Find returns the attempt's container, or nil when it has none.
func (e *Engine) Find(ctx context.Context, identity runtime.TaskAttemptIdentity) (*ContainerState, error) {
	ids, err := e.output(ctx, nil, "ps", "--all", "--quiet", "--no-trunc", "--filter", "label="+labelAttemptID+"="+identity.AttemptID)
	if err != nil {
		return nil, err
	}
	for _, id := range strings.Fields(ids) {
		state, err := e.Inspect(ctx, id)
		if err != nil {
			return nil, err
		}
		if state == nil {
			continue
		}
		if state.Identity != identity {
			return nil, fmt.Errorf("container %s is labeled for %+v but was looked up as %+v; remove the mislabeled container", id, state.Identity, identity)
		}
		return state, nil
	}
	return nil, nil
}

// Inspect returns a container's state, or nil when it does not exist.
func (e *Engine) Inspect(ctx context.Context, id string) (*ContainerState, error) {
	out, err := e.output(ctx, nil, "inspect", "--type", "container", id)
	if err != nil {
		if isNoSuchContainer(err) {
			return nil, nil
		}
		return nil, err
	}
	var inspected []struct {
		ID    string `json:"Id"`
		State struct {
			Status    string
			ExitCode  int
			OOMKilled bool
			Error     string
		}
		Config struct {
			Image  string
			Labels map[string]string
		}
	}
	if err := json.Unmarshal([]byte(out), &inspected); err != nil {
		return nil, fmt.Errorf("parse docker inspect output for %s: %w", id, err)
	}
	if len(inspected) != 1 {
		return nil, fmt.Errorf("docker inspect returned %d containers for %s; expected one", len(inspected), id)
	}
	container := inspected[0]
	return &ContainerState{
		ID: container.ID,
		Identity: runtime.TaskAttemptIdentity{
			RunID:     container.Config.Labels[labelRunID],
			TaskID:    container.Config.Labels[labelTaskID],
			AttemptID: container.Config.Labels[labelAttemptID],
		},
		Image:     container.Config.Image,
		Status:    container.State.Status,
		ExitCode:  container.State.ExitCode,
		OOMKilled: container.State.OOMKilled,
		Error:     container.State.Error,
	}, nil
}

// Wait blocks until the container stops and returns its final state.
// Canceling ctx stops waiting; the container keeps running.
func (e *Engine) Wait(ctx context.Context, id string) (ContainerState, error) {
	if _, err := e.output(ctx, nil, "wait", id); err != nil {
		return ContainerState{}, err
	}
	state, err := e.Inspect(ctx, id)
	if err != nil {
		return ContainerState{}, err
	}
	if state == nil {
		return ContainerState{}, fmt.Errorf("container %s was removed before its result was read", id)
	}
	return *state, nil
}

// Copy copies a file or directory from the container's filesystem to
// destination on the host, which must not exist. It works on a container
// that has exited, and on what the container has in a directory mounted from
// the host. The daemon reads the content, whoever in the container owns it,
// and the copy belongs to this process's user.
//
// A containerPath that is a link is followed, inside the container: the copy
// is the content, not a link that would lead somewhere else on the host.
func (e *Engine) Copy(ctx context.Context, id, containerPath, destination string) error {
	var stderr bytes.Buffer
	if err := e.run(ctx, nil, io.Discard, &stderr, "cp", "--follow-link", id+":"+containerPath, destination); err != nil {
		return fmt.Errorf("failed to copy %q from container %s: %s", containerPath, id, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Logs copies the container's standard output and error to destination. With
// follow it continues until the container stops or ctx is canceled.
func (e *Engine) Logs(ctx context.Context, id string, follow bool, destination io.Writer) error {
	args := []string{"logs"}
	if follow {
		args = append(args, "--follow")
	}
	// The CLI replays the container's stderr on its own stderr, where the
	// daemon's errors also arrive. Keep only the end for the error message:
	// a container can write without bound.
	stderr := &tailBuffer{limit: 2048}
	// The CLI's two streams are copied by separate goroutines.
	destination = &lockedWriter{writer: destination}
	if err := e.run(ctx, nil, destination, io.MultiWriter(destination, stderr), append(args, id)...); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("docker logs: %w: %s", err, strings.TrimSpace(string(stderr.data)))
	}
	return nil
}

// lockedWriter serializes writes from concurrent goroutines.
type lockedWriter struct {
	mutex  sync.Mutex
	writer io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return w.writer.Write(p)
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	limit int
	data  []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	if excess := len(b.data) - b.limit; excess > 0 {
		b.data = b.data[excess:]
	}
	return len(p), nil
}

// Stop asks the container to exit and kills it after grace. It returns once
// the container has stopped, and succeeds if it already had.
func (e *Engine) Stop(ctx context.Context, id string, grace time.Duration) error {
	_, err := e.output(ctx, nil, "stop", "--time", strconv.Itoa(int(grace.Seconds())), id)
	return err
}

// Remove deletes the container and succeeds if it is already gone. A removed
// container's logs and exit status are no longer available.
func (e *Engine) Remove(ctx context.Context, id string) error {
	if _, err := e.output(ctx, nil, "rm", "--force", "--volumes", id); err != nil && !isNoSuchContainer(err) {
		return err
	}
	return nil
}

// EmptyDirectory deletes everything inside a host directory from within a
// container of the given image, which must provide rm. It is for files that
// a container created as a user this process cannot act as, typically root on
// a Linux host.
func (e *Engine) EmptyDirectory(ctx context.Context, image, directory string) error {
	mount, err := mountOption("type=bind", "source="+directory, "target=/staging")
	if err != nil {
		return err
	}
	_, err = e.output(ctx, nil, "run", "--rm", "--network", "none", "--user", "0",
		"--mount", mount,
		"--entrypoint", "sh", image, "-c", "rm -rf /staging/* /staging/.[!.]* /staging/..?*")
	return err
}

// mountOption returns the value of a --mount option made of the given
// key=value fields.
//
// The Docker CLI reads the value as one line of CSV. A path is put into it
// as it is, and paths here come from artifact URIs, which a pipeline
// chooses: a comma in one would end its field and start another, so that
// "a,source=/etc" as part of a path replaced the directory that is mounted.
// Each field is therefore written as CSV, quoted where it has to be. A line
// break cannot be quoted for the CLI and is refused.
func mountOption(fields ...string) (string, error) {
	for _, field := range fields {
		if strings.ContainsAny(field, "\r\n") {
			return "", fmt.Errorf("cannot mount a path that contains a line break: %q", field)
		}
	}
	var line bytes.Buffer
	writer := csv.NewWriter(&line)
	if err := writer.Write(fields); err != nil {
		return "", err
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return "", err
	}
	return strings.TrimRight(line.String(), "\n"), nil
}

// Images returns the IDs of the images that are present locally, without
// repeats, in the order Docker lists them.
func (e *Engine) Images(ctx context.Context) ([]string, error) {
	listed, err := e.output(ctx, nil, "image", "ls", "--format", "{{.ID}}")
	if err != nil {
		return nil, err
	}
	var images []string
	seen := map[string]bool{}
	for _, id := range strings.Fields(listed) {
		if !seen[id] {
			seen[id] = true
			images = append(images, id)
		}
	}
	return images, nil
}

func isNoSuchContainer(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "no such container")
}
