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

// referenceVersion versions the data this executor stores in an
// ExecutionReference.
const referenceVersion = 1

// Options configures an Executor.
type Options struct {
	// Binary is the Docker CLI to invoke. It defaults to "docker".
	Binary string
	// StagingRoot is an absolute host directory for per-attempt files. The
	// Docker daemon must be able to bind-mount it, so the daemon must run on
	// this host.
	StagingRoot string
	// MaxActiveTasks limits concurrent attempts; nil means unlimited.
	MaxActiveTasks *int
	// StopGracePeriod is how long a canceled container may take to exit
	// before it is killed. It defaults to ten seconds.
	StopGracePeriod time.Duration
}

// Executor runs each attempt as a container on the local Docker daemon. The
// component's command runs directly in its image: inputs are staged and
// outputs published by this process, so the image needs no KFP launcher.
type Executor struct {
	engine    *Engine
	staging   *staging.Area
	capacity  runtime.ExecutorCapacity
	stopGrace time.Duration
	shutDown  atomic.Bool

	mutex sync.Mutex
	// mounted holds, per workspace directory, the image of the last workload
	// that had it mounted. See EmptyDirectory.
	mounted map[string]string
}

// emptyingAttempts bounds how many local images EmptyDirectory tries.
const emptyingAttempts = 10

// EmptyDirectory deletes everything inside a host directory as root, from
// within a container. It is for what containers wrote to a directory they
// shared with this process, such as a workspace: on a Linux host those files
// belong to the container's user, usually root, and this process may not be
// allowed to delete them.
//
// Any image that provides sh and rm does. The image of a workload that had
// the directory mounted is tried first, then other local ones. No image is
// pulled for this.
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

// NewExecutor validates options and returns an Executor. Call Start before
// submitting work.
func NewExecutor(options Options) (*Executor, error) {
	area, err := staging.New(options.StagingRoot, false)
	if err != nil {
		return nil, err
	}
	capacity := runtime.ExecutorCapacity{MaxActiveTasks: options.MaxActiveTasks}
	if err := capacity.Validate(); err != nil {
		return nil, err
	}
	binary := options.Binary
	if binary == "" {
		binary = "docker"
	}
	stopGrace := options.StopGracePeriod
	if stopGrace <= 0 {
		stopGrace = 10 * time.Second
	}
	return &Executor{
		engine:    NewEngine(binary),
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

// lookupAfterCreate is how long the daemon is given to say whether a create
// that failed or was given up left a container.
const lookupAfterCreate = 30 * time.Second

// failed wraps err with a terminal failure condition.
func failed(condition runtime.FailureCondition, err error) error {
	return &runtime.ExecutionError{Condition: condition, Err: err}
}

// Submit stages the attempt's inputs and starts its container. Submitting an
// attempt that already has a container returns that container's reference.
func (e *Executor) Submit(ctx context.Context, request runtime.TaskExecutionRequest) (runtime.ExecutionReference, error) {
	if e.shutDown.Load() {
		return runtime.ExecutionReference{}, failed(runtime.RetryableInfrastructureFailure, errors.New("the Docker executor is shut down and accepts no submissions"))
	}
	if err := request.Validate(); err != nil {
		return runtime.ExecutionReference{}, failed(runtime.FatalInfrastructureFailure, err)
	}
	if request.Container == nil {
		return runtime.ExecutionReference{}, failed(runtime.FatalInfrastructureFailure, errors.New("the Docker executor runs container workloads only; use the subprocess executor for process workloads"))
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
			// Nothing was launched, so the failure is a known outcome, and
			// what was staged so far has no attempt to belong to: a retry
			// is a new attempt, and nothing would lead back to these files.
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
			// The daemon reports a failed create, such as an image that
			// cannot be pulled, without leaving a container behind. A
			// create that was given up, because the run was stopped while
			// the image was pulled, leaves none either. Whether one exists
			// is asked in both cases, also when ctx is over by now: the
			// answer is what tells nothing launched from not known.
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
	if err := e.start(ctx, *existing); err != nil {
		return runtime.ExecutionReference{}, failed(runtime.UncertainSubmission, err)
	}
	return e.reference(request.Identity, existing.ID)
}

// start starts a container that was created and not started. It returns nil
// also for a container that Docker refused to start: that is no submission
// of unknown outcome but an attempt that is over, whose result Wait reports,
// see startFailure. Such a container is never started a second time.
func (e *Executor) start(ctx context.Context, container ContainerState) error {
	if container.Status != statusCreated || container.Error != "" {
		return nil
	}
	err := e.engine.Start(ctx, container.ID)
	if err == nil {
		return nil
	}
	// The same call fails when the daemon cannot be reached, which says
	// nothing about the container. Only the container's own state tells the
	// two apart.
	if after, inspectErr := e.engine.Inspect(ctx, container.ID); inspectErr == nil && after != nil && startFailure(*after) != nil {
		return nil
	}
	return err
}

// startFailure returns the failure of a container that Docker could not
// start, or nil for any other container. Docker leaves such a container
// created, with its reason and an exit code: the image does not have the
// command (127), the command is not executable (126), or the container
// could not be set up for another reason.
func startFailure(container ContainerState) *runtime.TaskFailure {
	if container.Status != statusCreated || container.Error == "" {
		return nil
	}
	failure := &runtime.TaskFailure{
		Condition: runtime.RetryableInfrastructureFailure,
		Message:   "the container could not be started: " + container.Error,
	}
	if container.ExitCode == 126 || container.ExitCode == 127 {
		// The component names a command its image cannot run. Starting
		// the same container again gives the same answer.
		failure.Condition = runtime.UserWorkloadFailure
	}
	return failure
}

// Wait blocks until the attempt's container exits, then collects and
// publishes its outputs. It can be repeated for the same reference, for
// example after a restart: collection and publication overwrite in place.
func (e *Executor) Wait(ctx context.Context, reference runtime.ExecutionReference) (runtime.TaskExecutionResult, error) {
	containerID, err := e.containerID(reference)
	if err != nil {
		return runtime.TaskExecutionResult{}, err
	}
	// A container that Docker could not start never exits: waiting for it
	// would not end.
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
	// A component may write an artifact to a path of its own, which is in
	// the container's filesystem. The container is kept until cleanup.
	return e.staging.Collect(ctx, reference.Identity, func(ctx context.Context, containerPath, destination string) error {
		return e.engine.Copy(ctx, containerID, containerPath, destination)
	})
}

// Cancel stops the attempt's container and returns once it has stopped. The
// container, its logs and the staged files are kept until Cleanup.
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
		// Never started: removing it is the only way to guarantee it never
		// runs, and it has produced no logs or outputs to preserve.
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

// Cleanup removes the attempt's container and staged files. Published
// artifacts are not touched.
func (e *Executor) Cleanup(ctx context.Context, reference runtime.ExecutionReference) error {
	containerID, err := e.containerID(reference)
	if err != nil {
		return err
	}
	// Read before the container is removed: its image is the one image known
	// to be present for the fallback below.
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
		// The component ran as another user, usually root, and left
		// directories this process may not modify. Delete their contents as
		// that user, then the rest from here. The container's image is the
		// one known to be present. When the container is already gone, as
		// when an earlier cleanup got that far and no further, another
		// local image does.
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

// discardStaging removes what was staged for an attempt that is known not to
// have been launched. Nothing ran as another user in it, so this process can
// remove it; a failure is only logged, since the submission's own failure is
// what the caller needs.
func (e *Executor) discardStaging(identity runtime.TaskAttemptIdentity) {
	if err := e.staging.Discard(identity); err != nil {
		glog.Warningf("The files staged for attempt %s, which was not launched, could not be removed: %v", identity.AttemptID, err)
	}
}

// Recover locates the attempt by its container labels, so it works even when
// the reference was never recorded.
func (e *Executor) Recover(ctx context.Context, identity runtime.TaskAttemptIdentity, _ *runtime.ExecutionReference) (runtime.RecoveryResult, error) {
	return e.find(ctx, identity, true)
}

// Locate finds the attempt's container like Recover, and leaves one that was
// created and never started as it is. Cancel removes such a container
// without its ever having run.
func (e *Executor) Locate(ctx context.Context, identity runtime.TaskAttemptIdentity, _ *runtime.ExecutionReference) (runtime.RecoveryResult, error) {
	return e.find(ctx, identity, false)
}

func (e *Executor) find(ctx context.Context, identity runtime.TaskAttemptIdentity, start bool) (runtime.RecoveryResult, error) {
	state, err := e.engine.Find(ctx, identity)
	if err != nil {
		return runtime.RecoveryResult{State: runtime.RecoveryUnknown}, failed(runtime.ObservationError, err)
	}
	if state == nil {
		// Only this executor creates the attempt's container, and it does so
		// before starting it, so no container means no workload.
		return runtime.RecoveryResult{State: runtime.RecoveryStopped}, nil
	}
	if start {
		// The submission was interrupted between create and start. Staging
		// completes before create, so the container is ready to run. One
		// that Docker already refused to start is left as it is.
		if err := e.start(ctx, *state); err != nil {
			return runtime.RecoveryResult{State: runtime.RecoveryUnknown}, failed(runtime.UncertainSubmission, err)
		}
	}
	reference, err := e.reference(identity, state.ID)
	if err != nil {
		return runtime.RecoveryResult{State: runtime.RecoveryUnknown}, err
	}
	// A finished container is also reported as running: Wait returns at once
	// and collects its outputs.
	return runtime.RecoveryResult{State: runtime.RecoveryRunning, Reference: &reference}, nil
}
