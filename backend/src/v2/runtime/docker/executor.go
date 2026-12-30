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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/staging"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/workspace"
)

// ExecutorType is recorded on runs executed by this plugin.
const ExecutorType = "docker"

// referenceVersion versions the data in an ExecutionReference.
const referenceVersion = 1

// Options configures an Executor.
type Options struct {
	// StagingRoot is an absolute host directory that the Docker daemon must be
	// able to bind-mount.
	StagingRoot string
	// MaxActiveTasks limits concurrent attempts; nil means unlimited.
	MaxActiveTasks *int
	// StopGracePeriod is how long a canceled container has to exit. Defaults to
	// ten seconds.
	StopGracePeriod time.Duration
}

// Executor runs each attempt as a local Docker container. This process stages
// inputs and publishes outputs, so images need no KFP launcher.
type Executor struct {
	engine    *Engine
	staging   *staging.Area
	capacity  runtime.ExecutorCapacity
	stopGrace time.Duration
	shutDown  atomic.Bool

	mutex sync.Mutex
	// mounted maps workspace directories to an image that had them mounted. See
	// EmptyDirectory.
	mounted map[string]string
}

// emptyingAttempts bounds how many local images EmptyDirectory tries.
const emptyingAttempts = 10

// EmptyDirectory deletes a directory's contents as root, from within a
// container: on Linux, files that containers wrote may not be deletable by this
// process.
//
// It tries the image last used with the directory, then other local ones, and
// never pulls.
func (e *Executor) EmptyDirectory(ctx context.Context, directory string) error {
	e.mutex.Lock()
	preferred := e.mounted[directory]
	e.mutex.Unlock()
	local, err := e.engine.Images(ctx)
	if err != nil {
		return err
	}
	candidates := local
	if preferred != "" {
		candidates = append([]string{preferred}, local...)
	}
	if len(candidates) > emptyingAttempts {
		candidates = candidates[:emptyingAttempts]
	}
	err = errors.New("no image is present locally to run the removal in")
	for _, image := range candidates {
		if err = e.engine.EmptyDirectory(ctx, image, directory); err == nil {
			return nil
		}
	}
	return fmt.Errorf("could not empty %q from a container of any of %d local images: %w", directory, len(candidates), err)
}

var (
	_ runtime.WorkloadExecutorPlugin = (*Executor)(nil)
	_ runtime.LostTaskRecoverer      = (*Executor)(nil)
	_ runtime.WorkloadLocator        = (*Executor)(nil)
)

// NewExecutor returns an Executor. Call Start before submitting work.
func NewExecutor(options Options) (*Executor, error) {
	area, err := staging.New(options.StagingRoot, false)
	if err != nil {
		return nil, err
	}
	capacity := runtime.ExecutorCapacity{MaxActiveTasks: options.MaxActiveTasks}
	if err := capacity.Validate(); err != nil {
		return nil, err
	}
	stopGrace := options.StopGracePeriod
	if stopGrace <= 0 {
		stopGrace = 10 * time.Second
	}
	return &Executor{
		engine:    NewEngine("docker"),
		staging:   area,
		capacity:  capacity,
		stopGrace: stopGrace,
	}, nil
}

func (e *Executor) Type() string { return ExecutorType }

// Capabilities returns what the Docker executor supports.
func Capabilities() runtime.ExecutorCapabilities {
	return runtime.ExecutorCapabilities{
		RecoverLostTasks:       true,
		SupportsContainers:     true,
		SupportsResourceLimits: true,
		// Mounted into the container at the workspace path.
		SupportedWorkspaceProvisioners: []string{workspace.HostDirectoryType},
	}
}

func (e *Executor) Capabilities() runtime.ExecutorCapabilities { return Capabilities() }

func (e *Executor) Capacity() runtime.ExecutorCapacity { return e.capacity }

func (e *Executor) CheckRequirements(ctx context.Context) error {
	return e.engine.Check(ctx)
}

func (e *Executor) Start(ctx context.Context) error {
	if err := e.engine.Check(ctx); err != nil {
		return err
	}
	if err := e.staging.Create(); err != nil {
		return err
	}
	e.shutDown.Store(false)
	return nil
}

func (e *Executor) Shutdown(context.Context) error {
	e.shutDown.Store(true)
	return nil
}

// referenceData is the executor-owned part of an ExecutionReference.
type referenceData struct {
	ContainerID string `json:"containerId"`
}

func (e *Executor) reference(identity runtime.TaskAttemptIdentity, containerID string) (runtime.ExecutionReference, error) {
	data, err := json.Marshal(referenceData{ContainerID: containerID})
	if err != nil {
		return runtime.ExecutionReference{}, err
	}
	return runtime.ExecutionReference{Executor: ExecutorType, Version: referenceVersion, Identity: identity, Data: data}, nil
}

func (e *Executor) containerID(reference runtime.ExecutionReference) (string, error) {
	if reference.Executor != ExecutorType || reference.Version != referenceVersion {
		return "", fmt.Errorf("execution reference %s/v%d was not issued by %s/v%d; route it to the executor that issued it", reference.Executor, reference.Version, ExecutorType, referenceVersion)
	}
	var data referenceData
	if err := json.Unmarshal(reference.Data, &data); err != nil || data.ContainerID == "" {
		return "", fmt.Errorf("execution reference for attempt %q has no container ID: %v", reference.Identity.AttemptID, err)
	}
	return data.ContainerID, nil
}

// lookupAfterCreate bounds checking for a container after a failed create.
const lookupAfterCreate = 30 * time.Second

// failed wraps err with a terminal failure condition.
func failed(condition runtime.FailureCondition, err error) error {
	return &runtime.ExecutionError{Condition: condition, Err: err}
}

// Submit stages inputs and starts the container, or returns an existing
// container's reference.
func (e *Executor) Submit(ctx context.Context, request runtime.TaskExecutionRequest) (runtime.ExecutionReference, error) {
	if e.shutDown.Load() {
		return runtime.ExecutionReference{}, failed(runtime.RetryableInfrastructureFailure, errors.New("the Docker executor is shut down and accepts no submissions"))
	}
	if err := request.Validate(); err != nil {
		return runtime.ExecutionReference{}, failed(runtime.FatalInfrastructureFailure, err)
	}

	if err := ctx.Err(); err != nil {
		// Given up before it began: nothing was looked at, staged or created.
		return runtime.ExecutionReference{}, failed(runtime.RetryableInfrastructureFailure, fmt.Errorf("the submission was given up before anything was created: %w", err))
	}

	existing, err := e.engine.Find(ctx, request.Identity)
	if err != nil {
		return runtime.ExecutionReference{}, failed(runtime.UncertainSubmission, err)
	}
	if existing == nil {
		spec, err := e.stage(ctx, request)
		if err != nil {
			// Nothing was launched, and no later pass would find these files.
			e.discardStaging(request.Identity)
			return runtime.ExecutionReference{}, err
		}
		if request.Workspace != nil {
			if directory, pathErr := workspace.HostPath(request.Workspace); pathErr == nil {
				e.mutex.Lock()
				if e.mounted == nil {
					e.mounted = map[string]string{}
				}
				e.mounted[directory] = spec.Image
				e.mutex.Unlock()
			}
		}
		created, err := e.engine.Create(ctx, spec)
		if err != nil {
			// A failed or canceled create normally leaves no container. Check
			// even if ctx is over, to tell "not launched" from "unknown".
			lookup, done := context.WithTimeout(context.WithoutCancel(ctx), lookupAfterCreate)
			found, findErr := e.engine.Find(lookup, request.Identity)
			done()
			if findErr != nil || found != nil {
				return runtime.ExecutionReference{}, failed(runtime.UncertainSubmission, err)
			}
			// No container exists: nothing can still use the staged files.
			e.discardStaging(request.Identity)
			return runtime.ExecutionReference{}, failed(runtime.RetryableInfrastructureFailure, err)
		}
		existing = &created
	}
	if err := e.start(ctx, *existing, false); err != nil {
		return runtime.ExecutionReference{}, failed(runtime.UncertainSubmission, err)
	}
	return e.reference(request.Identity, existing.ID)
}

// start starts a created container. It returns nil if Docker refused to: that
// is the attempt's result, which Wait reports (see startFailure).
//
// A container is not started twice, except when taken over from another worker.
// A worker that stops during a start can leave "context canceled" as the
// container's error, which looks like a failed start. It is started once more
// unless its image cannot run the command.
func (e *Executor) start(ctx context.Context, container ContainerState, takenOver bool) error {
	if container.Status != statusCreated {
		return nil
	}
	if failure := startFailure(container); failure != nil && (!takenOver || failure.Condition == runtime.UserWorkloadFailure) {
		return nil
	}
	err := e.engine.Start(ctx, container.ID)
	if err == nil {
		return nil
	}
	// The daemon may be unreachable, so check the container's own state.
	if after, inspectErr := e.engine.Inspect(ctx, container.ID); inspectErr == nil && after != nil && startFailure(*after) != nil {
		return nil
	}
	return err
}

// startFailure returns why Docker could not start a container, or nil. Such a
// container stays created with an error and an exit code: 127 for a missing
// command, 126 for a non-executable one.
func startFailure(container ContainerState) *runtime.TaskFailure {
	if container.Status != statusCreated || container.Error == "" {
		return nil
	}
	failure := &runtime.TaskFailure{
		Condition: runtime.RetryableInfrastructureFailure,
		Message:   "the container could not be started: " + container.Error,
	}
	if container.ExitCode == 126 || container.ExitCode == 127 {
		// The image cannot run the command; retrying does not help.
		failure.Condition = runtime.UserWorkloadFailure
	}
	return failure
}

// Wait blocks until the container exits, then publishes its outputs. It can be
// repeated, for example after a restart.
func (e *Executor) Wait(ctx context.Context, reference runtime.ExecutionReference) (runtime.TaskExecutionResult, error) {
	containerID, err := e.containerID(reference)
	if err != nil {
		return runtime.TaskExecutionResult{}, err
	}
	// A container that could not start never exits.
	var state ContainerState
	if unstarted, err := e.engine.Inspect(ctx, containerID); err != nil {
		return runtime.TaskExecutionResult{}, failed(runtime.ObservationError, err)
	} else if unstarted != nil && startFailure(*unstarted) != nil {
		state = *unstarted
	} else if state, err = e.engine.Wait(ctx, containerID); err != nil {
		return runtime.TaskExecutionResult{}, failed(runtime.ObservationError, err)
	}
	if state.Identity != reference.Identity {
		return runtime.TaskExecutionResult{}, failed(runtime.StaleAttemptReport, fmt.Errorf("container %s belongs to attempt %q, not %q", containerID, state.Identity.AttemptID, reference.Identity.AttemptID))
	}
	if failure := startFailure(state); failure != nil {
		return runtime.TaskExecutionResult{Failure: failure}, nil
	}
	if state.ExitCode != 0 {
		message := fmt.Sprintf("the component exited with code %d", state.ExitCode)
		if state.OOMKilled {
			message += " after exceeding its memory limit"
		}
		if state.Error != "" {
			message += ": " + state.Error
		}
		return runtime.TaskExecutionResult{Failure: &runtime.TaskFailure{Condition: runtime.UserWorkloadFailure, Message: message}}, nil
	}
	// Artifacts at custom paths are copied from the container, which is kept
	// until cleanup.
	return e.staging.Collect(ctx, reference.Identity, func(ctx context.Context, containerPath, destination string) error {
		return e.engine.Copy(ctx, containerID, containerPath, destination)
	})
}

// Cancel stops the container. The container, logs and staged files are kept
// until Cleanup.
func (e *Executor) Cancel(ctx context.Context, reference runtime.ExecutionReference) (runtime.CancellationResult, error) {
	containerID, err := e.containerID(reference)
	if err != nil {
		return runtime.CancellationResult{State: runtime.TerminationUnknown}, err
	}
	state, err := e.engine.Inspect(ctx, containerID)
	if err != nil {
		return runtime.CancellationResult{State: runtime.TerminationUnknown}, failed(runtime.ObservationError, err)
	}
	if state == nil || state.Finished() {
		return runtime.CancellationResult{State: runtime.TerminationConfirmed}, nil
	}
	if state.Status == statusCreated {
		// Never started, so remove it to make sure that it never runs.
		if err := e.engine.Remove(ctx, containerID); err != nil {
			return runtime.CancellationResult{State: runtime.TerminationUnknown}, failed(runtime.ObservationError, err)
		}
		return runtime.CancellationResult{State: runtime.TerminationConfirmed, NeverRan: true}, nil
	}
	if err := e.engine.Stop(ctx, containerID, e.stopGrace); err != nil {
		return runtime.CancellationResult{State: runtime.TerminationUnknown}, failed(runtime.ObservationError, err)
	}
	return runtime.CancellationResult{State: runtime.TerminationConfirmed}, nil
}

type logSource struct {
	engine      *Engine
	identity    runtime.TaskAttemptIdentity
	containerID string
}

func (s logSource) Identity() runtime.TaskAttemptIdentity { return s.identity }

func (s logSource) Stream(ctx context.Context, follow bool, destination io.Writer) error {
	return s.engine.Logs(ctx, s.containerID, follow, destination)
}

func (e *Executor) Logs(_ context.Context, reference runtime.ExecutionReference) (runtime.ExecutionLogSource, error) {
	containerID, err := e.containerID(reference)
	if err != nil {
		return nil, err
	}
	return logSource{engine: e.engine, identity: reference.Identity, containerID: containerID}, nil
}

// Cleanup removes the container and staged files, not published artifacts.
func (e *Executor) Cleanup(ctx context.Context, reference runtime.ExecutionReference) error {
	containerID, err := e.containerID(reference)
	if err != nil {
		return err
	}
	// Read before removal: its image is needed for the fallback below.
	state, err := e.engine.Inspect(ctx, containerID)
	if err != nil {
		return failed(runtime.ExecutionCleanupError, err)
	}
	if err := e.engine.Remove(ctx, containerID); err != nil {
		return failed(runtime.ExecutionCleanupError, err)
	}
	directory := e.staging.AttemptDirectory(reference.Identity)
	err = os.RemoveAll(directory)
	if err != nil {
		// The container's user may own directories this process cannot modify,
		// so empty them from a container. Prefer the attempt's image, which is
		// known to be present.
		var emptyErr error
		if state != nil {
			emptyErr = e.engine.EmptyDirectory(ctx, state.Image, directory)
		} else {
			emptyErr = e.EmptyDirectory(ctx, directory)
		}
		if emptyErr != nil {
			return failed(runtime.ExecutionCleanupError, fmt.Errorf("failed to remove staged files in %q (%v) and to remove them from a container; delete the directory manually: %w", directory, err, emptyErr))
		}
		err = os.RemoveAll(directory)
	}
	if err != nil {
		return failed(runtime.ExecutionCleanupError, fmt.Errorf("failed to remove staged files in %q; delete the directory manually: %w", directory, err))
	}
	return nil
}

// discardStaging removes the staged files of an attempt that was never
// launched. Failures are only logged.
func (e *Executor) discardStaging(identity runtime.TaskAttemptIdentity) {
	if err := e.staging.Discard(identity); err != nil {
		glog.Warningf("The files staged for attempt %s, which was not launched, could not be removed: %v", identity.AttemptID, err)
	}
}

// Recover finds the container by its labels, so it needs no reference.
func (e *Executor) Recover(ctx context.Context, identity runtime.TaskAttemptIdentity, _ *runtime.ExecutionReference) (runtime.RecoveryResult, error) {
	return e.find(ctx, identity, true)
}

// Locate is like Recover, but does not start a container that was never
// started.
func (e *Executor) Locate(ctx context.Context, identity runtime.TaskAttemptIdentity, _ *runtime.ExecutionReference) (runtime.RecoveryResult, error) {
	return e.find(ctx, identity, false)
}

func (e *Executor) find(ctx context.Context, identity runtime.TaskAttemptIdentity, start bool) (runtime.RecoveryResult, error) {
	state, err := e.engine.Find(ctx, identity)
	if err != nil {
		return runtime.RecoveryResult{State: runtime.RecoveryUnknown}, failed(runtime.ObservationError, err)
	}
	if state == nil {
		// A container is always created before it starts, so none means no
		// workload.
		return runtime.RecoveryResult{State: runtime.RecoveryStopped}, nil
	}
	if start {
		// Submission was interrupted before or during the start. Staging is
		// complete, so start it.
		if err := e.start(ctx, *state, true); err != nil {
			return runtime.RecoveryResult{State: runtime.RecoveryUnknown}, failed(runtime.UncertainSubmission, err)
		}
	}
	reference, err := e.reference(identity, state.ID)
	if err != nil {
		return runtime.RecoveryResult{State: runtime.RecoveryUnknown}, err
	}
	// Finished containers count as running: Wait returns at once.
	return runtime.RecoveryResult{State: runtime.RecoveryRunning, Reference: &reference}, nil
}
