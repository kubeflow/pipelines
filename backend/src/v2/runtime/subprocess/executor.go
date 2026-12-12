// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package subprocess runs lightweight Python components as processes on the
// worker's host, without containers.
package subprocess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/staging"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/workspace"
)

// ExecutorType is recorded on runs executed by this plugin.
const ExecutorType = "subprocess"

// referenceVersion versions the data this executor stores in an
// ExecutionReference.
const referenceVersion = 1

// Files in an attempt's directory, beside what staging keeps there.
const (
	environmentDirectory = "venv"
	workDirectory        = "work"
	logFileName          = "log.txt"
	// environmentReadyFileName exists once the virtual environment was
	// created, which tells a failed setup from a failed component.
	environmentReadyFileName = "environment-ready"
	outcomeFileName          = "outcome.json"
)

// launchScript creates the attempt's virtual environment and then becomes the
// component's command, so the attempt is one process group from start to end.
// Its arguments are the interpreter, the environment directory, the ready
// file, and the command.
//
// The environment's packages are also put on PYTHONPATH. A component may run
// its code in an environment of its own that includes "the system's"
// packages, as one compiled with pip_install_in_venv does. In a container
// those are the packages installed for the task. Here the system is the
// interpreter this environment was made from, which has none of them, so
// without this such a component cannot import what it just installed.
const launchScript = `"$1" -m venv "$2" || exit 1
packages=$("$2/bin/python" -c 'import sysconfig; print(sysconfig.get_paths()["purelib"])') || exit 1
PYTHONPATH="$packages${PYTHONPATH:+:$PYTHONPATH}"
export PYTHONPATH
: > "$3" || exit 1
shift 3
exec "$@"`

// Options configures an Executor.
type Options struct {
	// StagingRoot is an absolute host directory for per-attempt files,
	// including each attempt's virtual environment.
	StagingRoot string
	// Python is the interpreter that attempts' virtual environments are
	// created from. It defaults to "python3" on PATH.
	Python string
	// MaxActiveTasks limits concurrent attempts; nil means unlimited.
	MaxActiveTasks *int
	// StopGracePeriod is how long a canceled process may take to exit before
	// it is killed. It defaults to ten seconds.
	StopGracePeriod time.Duration
}

// Executor runs each attempt as a host process in a virtual environment of
// its own, which is where the component's packages are installed. Nothing is
// installed into the worker's environment, and attempts, including retries,
// cannot affect each other's dependencies.
//
// The component's image is not used: only lightweight Python components,
// which carry their code in their command, can run this way.
type Executor struct {
	staging   *staging.Area
	python    string
	capacity  runtime.ExecutorCapacity
	stopGrace time.Duration
	shutDown  atomic.Bool

	mutex sync.Mutex
	// attempts holds the attempts this process submitted, by attempt ID: from
	// when their inputs are staged, which happens without the lock.
	attempts map[string]*attempt
	// interpreter is what the Python interpreter said it is when it was
	// last checked, or "" when it did not say.
	interpreter string
}

// attempt is an attempt submitted to this Executor.
type attempt struct {
	// process is set before launched is closed, and stays the zero value
	// when no process was started.
	process processIdentity
	// launched is closed once Submit is done with the attempt: its process
	// started, or none will.
	launched chan struct{}
	// launching is set once the attempt is staged and its process is being
	// started. canceled is set by a Cancel that came before: the process is
	// then not started. Both are guarded by the Executor's mutex.
	launching, canceled bool
	// done is closed once no process of the attempt runs: its process ended
	// and its outcome is on disk, or none was started.
	done chan struct{}
}

// outcome is how an attempt's process ended.
type outcome struct {
	ExitCode int `json:"exitCode"`
	// Signal names the signal that ended the process, if one did.
	Signal string `json:"signal,omitempty"`
}

var _ runtime.WorkloadExecutorPlugin = (*Executor)(nil)

// NewExecutor validates options and returns an Executor. Call Start before
// submitting work.
func NewExecutor(options Options) (*Executor, error) {
	area, err := staging.New(options.StagingRoot, true)
	if err != nil {
		return nil, err
	}
	capacity := runtime.ExecutorCapacity{MaxActiveTasks: options.MaxActiveTasks}
	if err := capacity.Validate(); err != nil {
		return nil, err
	}
	python := options.Python
	if python == "" {
		python = "python3"
	}
	stopGrace := options.StopGracePeriod
	if stopGrace <= 0 {
		stopGrace = 10 * time.Second
	}
	return &Executor{staging: area, python: python, capacity: capacity, stopGrace: stopGrace, attempts: map[string]*attempt{}}, nil
}

func (e *Executor) Type() string { return ExecutorType }

// Capabilities returns what the subprocess executor supports: no containers,
// no enforced resource limits, and no recovery of a process whose worker is
// gone. A task uses a host-directory workspace where it is.
func Capabilities() runtime.ExecutorCapabilities {
	return runtime.ExecutorCapabilities{SupportedWorkspaceProvisioners: []string{workspace.HostDirectoryType}}
}

func (e *Executor) Capabilities() runtime.ExecutorCapabilities { return Capabilities() }

func (e *Executor) Capacity() runtime.ExecutorCapacity { return e.capacity }

// CheckRequirements verifies that the interpreter can create a virtual
// environment with pip in it.
func (e *Executor) CheckRequirements(ctx context.Context) error {
	if !processGroupsSupported {
		return errors.New("the subprocess executor is not available on this operating system; use the Docker executor")
	}
	output, err := exec.CommandContext(ctx, e.python, "-c", interpreterCheck).CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(output))
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("the Python interpreter %q cannot create virtual environments, which the subprocess executor needs for every task; install Python with its venv and ensurepip modules (on Debian and Ubuntu: python3-venv), or name another interpreter: %s", e.python, detail)
	}
	// What it says of itself is its last line: an interpreter may print
	// warnings before.
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	interpreter := strings.TrimSpace(lines[len(lines)-1])
	if !interpreterName.MatchString(interpreter) {
		interpreter = ""
	}
	e.mutex.Lock()
	e.interpreter = interpreter
	e.mutex.Unlock()
	return nil
}

// interpreterCheck is what an interpreter is asked before it is used: that
// it can create virtual environments, and which interpreter it is.
const interpreterCheck = "import venv, ensurepip, sys; print(sys.implementation.name, '%d.%d.%d' % sys.version_info[:3])"

// interpreterName is the form of an interpreter's answer, such as
// "cpython 3.11.9".
var interpreterName = regexp.MustCompile(`^[a-z0-9_]+ [0-9]+\.[0-9]+\.[0-9]+$`)

// ExecutionEnvironment names the interpreter that tasks run with, such as
// "cpython 3.11.9". A component runs with it whatever image it declares, so
// what the component computes can differ from one interpreter to the next:
// the runtime keeps a cached result with the interpreter that computed it.
// It is known once the executor has started.
func (e *Executor) ExecutionEnvironment() string {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return e.interpreter
}

var _ runtime.ExecutionEnvironmentDescriber = (*Executor)(nil)

func (e *Executor) Start(ctx context.Context) error {
	if err := e.CheckRequirements(ctx); err != nil {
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

func failed(condition runtime.FailureCondition, err error) error {
	return &runtime.ExecutionError{Condition: condition, Err: err}
}

func (e *Executor) reference(identity runtime.TaskAttemptIdentity, process processIdentity) (runtime.ExecutionReference, error) {
	data, err := json.Marshal(process)
	if err != nil {
		return runtime.ExecutionReference{}, err
	}
	return runtime.ExecutionReference{Executor: ExecutorType, Version: referenceVersion, Identity: identity, Data: data}, nil
}

func (e *Executor) processOf(reference runtime.ExecutionReference) (processIdentity, error) {
	if reference.Executor != ExecutorType || reference.Version != referenceVersion {
		return processIdentity{}, fmt.Errorf("execution reference %s/v%d was not issued by %s/v%d; route it to the executor that issued it", reference.Executor, reference.Version, ExecutorType, referenceVersion)
	}
	var process processIdentity
	if err := json.Unmarshal(reference.Data, &process); err != nil || process.PID <= 0 {
		return processIdentity{}, fmt.Errorf("execution reference for attempt %q names no process: %v", reference.Identity.AttemptID, err)
	}
	return process, nil
}

func (e *Executor) attemptFile(identity runtime.TaskAttemptIdentity, name string) string {
	return filepath.Join(e.staging.AttemptDirectory(identity), name)
}

func (e *Executor) started(identity runtime.TaskAttemptIdentity) *attempt {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return e.attempts[identity.AttemptID]
}

// Submit stages the attempt's inputs and starts its process. Submitting an
// attempt that this Executor already started, or is starting, returns that
// process's reference.
func (e *Executor) Submit(ctx context.Context, request runtime.TaskExecutionRequest) (runtime.ExecutionReference, error) {
	if e.shutDown.Load() {
		return runtime.ExecutionReference{}, failed(runtime.RetryableInfrastructureFailure, errors.New("the subprocess executor is shut down and accepts no submissions"))
	}
	if err := request.Validate(); err != nil {
		return runtime.ExecutionReference{}, failed(runtime.FatalInfrastructureFailure, err)
	}
	if request.Container == nil {
		return runtime.ExecutionReference{}, failed(runtime.FatalInfrastructureFailure, errors.New("the subprocess executor needs the component's command; the request has none"))
	}
	if !runtime.IsLightweightPythonComponent(request.Container.GetCommand()) {
		return runtime.ExecutionReference{}, failed(runtime.FatalInfrastructureFailure, fmt.Errorf("the subprocess executor runs lightweight Python components only, and this component needs its image %q; use the Docker executor", request.Container.GetImage()))
	}

	// The lock is held to reserve the attempt and not while it is staged,
	// which takes as long as its inputs take to download: other attempts do
	// not wait for that.
	reserved, existing, err := e.reserve(ctx, request.Identity)
	if err != nil {
		return runtime.ExecutionReference{}, err
	}
	if existing != nil {
		return e.reference(request.Identity, existing.process)
	}

	prepared, err := e.staging.Prepare(ctx, request)
	e.mutex.Lock()
	if err == nil && reserved.canceled {
		err = failed(runtime.RetryableInfrastructureFailure, fmt.Errorf("attempt %q was canceled while its inputs were staged, and was not started", request.Identity.AttemptID))
	} else if err == nil && ctx.Err() != nil {
		err = failed(runtime.RetryableInfrastructureFailure, fmt.Errorf("the submission was given up while the attempt's inputs were staged, and nothing was started: %w", ctx.Err()))
	}
	reserved.launching = err == nil
	e.mutex.Unlock()
	if err == nil {
		err = e.launch(request, prepared, reserved)
	}
	if err != nil {
		// No process was started. Left in place, the attempt's directory
		// would make a later submission of the same attempt look like one
		// another worker had started, and nothing would ever remove it. It
		// is removed while the attempt is still reserved, so that no other
		// submission stages into it meanwhile.
		e.discardStaging(request.Identity)
		e.mutex.Lock()
		// A canceled attempt stays, so that a later submission does not
		// start it either.
		if !reserved.canceled {
			delete(e.attempts, request.Identity.AttemptID)
		}
		e.mutex.Unlock()
		close(reserved.launched)
		close(reserved.done)
		return runtime.ExecutionReference{}, err
	}
	close(reserved.launched)
	return e.reference(request.Identity, reserved.process)
}

// reserve records the attempt as being submitted by the caller and returns
// it, or returns the attempt as this Executor started it. A submission of the
// same attempt that is in progress is waited for, so that the attempt has one
// process.
func (e *Executor) reserve(ctx context.Context, identity runtime.TaskAttemptIdentity) (reserved, started *attempt, err error) {
	for {
		e.mutex.Lock()
		existing := e.attempts[identity.AttemptID]
		if existing == nil {
			defer e.mutex.Unlock()
			if _, err := os.Stat(e.staging.AttemptDirectory(identity)); err == nil {
				// Another worker process started this attempt. Whether its
				// process still runs cannot be told from here, and starting
				// another could run the component twice.
				return nil, nil, failed(runtime.UncertainSubmission, fmt.Errorf("attempt %q was started by a worker that is gone; the subprocess executor cannot resume it", identity.AttemptID))
			}
			reserved = &attempt{launched: make(chan struct{}), done: make(chan struct{})}
			e.attempts[identity.AttemptID] = reserved
			return reserved, nil, nil
		}
		e.mutex.Unlock()
		select {
		case <-existing.launched:
		case <-ctx.Done():
			return nil, nil, failed(runtime.UncertainSubmission, fmt.Errorf("the submission was given up while another submission of attempt %q was starting it: %w", identity.AttemptID, ctx.Err()))
		}
		if existing.process.PID != 0 {
			return nil, existing, nil
		}
		e.mutex.Lock()
		canceled := existing.canceled
		e.mutex.Unlock()
		if canceled {
			return nil, nil, failed(runtime.RetryableInfrastructureFailure, fmt.Errorf("attempt %q was canceled before its process was started", identity.AttemptID))
		}
		// That submission failed and left nothing: this one tries.
	}
}

// launch starts the attempt's process and records it in started. Its errors
// carry a terminal failure condition: no process is left behind.
func (e *Executor) launch(request runtime.TaskExecutionRequest, prepared staging.Prepared, started *attempt) error {
	identity := request.Identity
	environment := e.attemptFile(identity, environmentDirectory)
	work := e.attemptFile(identity, workDirectory)
	if err := os.MkdirAll(work, 0o700); err != nil {
		return failed(runtime.RetryableInfrastructureFailure, err)
	}
	if err := os.MkdirAll(e.attemptFile(identity, temporaryDirectory), 0o700); err != nil {
		return failed(runtime.RetryableInfrastructureFailure, err)
	}
	log, err := os.OpenFile(e.attemptFile(identity, logFileName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return failed(runtime.RetryableInfrastructureFailure, err)
	}
	defer log.Close()
	if image := request.Container.GetImage(); image != "" {
		fmt.Fprintf(log, "Warning: the subprocess executor ignores this component's image %q. It runs in a new virtual environment of %s on this machine. Use the Docker executor when the image's Python version or other contents are required.\n", image, e.python)
	}

	arguments := append([]string{"-c", launchScript, "sh", e.python, environment, e.attemptFile(identity, environmentReadyFileName)}, prepared.Command...)
	command := exec.Command("/bin/sh", arguments...)
	command.Dir = work
	command.Stdout, command.Stderr = log, log
	command.Env = processEnvironment(os.Environ(), environment, request)
	process, err := startInOwnGroup(command)
	if err != nil {
		return failed(runtime.RetryableInfrastructureFailure, fmt.Errorf("failed to start the task's process: %w", err))
	}

	started.process = process
	go func() {
		defer close(started.done)
		// The log is a file, not a pipe: Wait does not wait for what the
		// process started and left running with the log open.
		ended := outcomeOf(command.Wait())
		// What is left of the group is ended with its first process, as the
		// other processes of a container are when its main process exits.
		// Its ID is not reused while the group has members. The outcome is
		// written after, so that it says that nothing of the attempt runs.
		if err := endGroup(context.Background(), process, 0, nil); err != nil {
			glog.Warningf("What the process of attempt %s left running could not be ended: %v", identity.AttemptID, err)
		}
		if err := writeFileAtomically(e.attemptFile(identity, outcomeFileName), ended); err != nil {
			// Wait reports an attempt without an outcome as unknown, which
			// is what it now is.
			fmt.Fprintf(os.Stderr, "failed to record the outcome of attempt %s: %v\n", identity.AttemptID, err)
		}
	}()
	return nil
}

// discardStaging removes the directory of an attempt for which no process was
// started.
func (e *Executor) discardStaging(identity runtime.TaskAttemptIdentity) {
	if err := e.staging.Discard(identity); err != nil {
		glog.Warningf("The files staged for attempt %s, which was not launched, could not be removed: %v", identity.AttemptID, err)
	}
}

// temporaryDirectory is where an attempt's process is told to keep its
// temporary files, beside its environment.
const temporaryDirectory = "tmp"

// processEnvironment returns the environment of an attempt's process: the
// worker's own, with the attempt's virtual environment activated and the
// component's variables on top.
func processEnvironment(inherited []string, environment string, request runtime.TaskExecutionRequest) []string {
	variables := map[string]string{}
	var order []string
	set := func(name, value string) {
		if _, known := variables[name]; !known {
			order = append(order, name)
		}
		variables[name] = value
	}
	for _, variable := range inherited {
		name, value, _ := strings.Cut(variable, "=")
		// PYTHONHOME would make the environment's interpreter use another
		// installation's standard library.
		if name != "PYTHONHOME" {
			set(name, value)
		}
	}
	binaries := filepath.Join(environment, "bin")
	set("PATH", binaries+string(os.PathListSeparator)+variables["PATH"])
	set("VIRTUAL_ENV", environment)
	set("PIP_DISABLE_PIP_VERSION_CHECK", "1")
	// Temporary files are kept under the attempt's own directory, so that
	// they go when the attempt is cleaned up. That covers what the component
	// creates through Python, and on Linux the copy of its source that the
	// SDK's launcher makes with mktemp and leaves behind. mktemp on macOS
	// does not look at TMPDIR, so that copy still stays there.
	set("TMPDIR", filepath.Join(filepath.Dir(environment), temporaryDirectory))
	for _, variable := range request.Container.GetEnv() {
		if variable.GetName() == "PATH" {
			// The component's PATH is where its own programs are looked up,
			// after the environment's: python3 and pip must stay the
			// attempt's, or its packages are installed somewhere else.
			set("PATH", binaries+string(os.PathListSeparator)+variable.GetValue())
			continue
		}
		set(variable.GetName(), variable.GetValue())
	}
	result := make([]string, 0, len(order))
	for _, name := range order {
		result = append(result, name+"="+variables[name])
	}
	return result
}

func writeFileAtomically(path string, value any) error {
	content, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", content, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// readOutcome returns how the attempt's process ended, or nil when that was
// not recorded.
func (e *Executor) readOutcome(identity runtime.TaskAttemptIdentity) *outcome {
	content, err := os.ReadFile(e.attemptFile(identity, outcomeFileName))
	if err != nil {
		return nil
	}
	ended := &outcome{}
	if err := json.Unmarshal(content, ended); err != nil {
		return nil
	}
	return ended
}

// Wait blocks until the attempt's process ends, then collects and publishes
// its outputs.
func (e *Executor) Wait(ctx context.Context, reference runtime.ExecutionReference) (runtime.TaskExecutionResult, error) {
	if _, err := e.processOf(reference); err != nil {
		return runtime.TaskExecutionResult{}, err
	}
	identity := reference.Identity
	if started := e.started(identity); started != nil {
		select {
		case <-started.done:
		case <-ctx.Done():
			return runtime.TaskExecutionResult{}, failed(runtime.ObservationError, ctx.Err())
		}
		if started.process.PID == 0 {
			return runtime.TaskExecutionResult{}, failed(runtime.ObservationError, fmt.Errorf("no process was started for attempt %q, so it has no outcome", identity.AttemptID))
		}
	}
	ended := e.readOutcome(identity)
	if ended == nil {
		// The process belonged to a worker that is gone, and a process
		// cannot be waited for by anything but its parent.
		return runtime.TaskExecutionResult{}, failed(runtime.ObservationError, fmt.Errorf("the outcome of attempt %q is unknown: the worker that started its process stopped before the process ended", identity.AttemptID))
	}
	if ended.ExitCode != 0 || ended.Signal != "" {
		if _, err := os.Stat(e.attemptFile(identity, environmentReadyFileName)); err != nil {
			return runtime.TaskExecutionResult{Failure: &runtime.TaskFailure{
				Condition: runtime.RetryableInfrastructureFailure,
				Message:   fmt.Sprintf("failed to create the task's virtual environment with %s; see the task's log", e.python),
			}}, nil
		}
		message := fmt.Sprintf("the component exited with code %d", ended.ExitCode)
		if ended.Signal != "" {
			message = fmt.Sprintf("the component was ended by signal %q", ended.Signal)
		}
		return runtime.TaskExecutionResult{Failure: &runtime.TaskFailure{Condition: runtime.UserWorkloadFailure, Message: message}}, nil
	}
	// The process wrote on this host: there is nothing to fetch.
	return e.staging.Collect(ctx, identity, nil)
}

// Cancel ends the attempt's process and everything it started, and returns
// once they are gone. The log and the staged files are kept until Cleanup.
func (e *Executor) Cancel(ctx context.Context, reference runtime.ExecutionReference) (runtime.CancellationResult, error) {
	process, err := e.processOf(reference)
	if err != nil {
		return runtime.CancellationResult{State: runtime.TerminationUnknown}, err
	}
	e.mutex.Lock()
	started := e.attempts[reference.Identity.AttemptID]
	if started != nil && !started.launching {
		// Its inputs are still being staged, or it was given up. Submit
		// does not start it now.
		started.canceled = true
		e.mutex.Unlock()
		return runtime.CancellationResult{State: runtime.TerminationConfirmed, NeverRan: true}, nil
	}
	e.mutex.Unlock()
	if started != nil {
		// Its process is being started, which does not take long.
		select {
		case <-started.launched:
		case <-ctx.Done():
			return runtime.CancellationResult{State: runtime.TerminationUnknown}, failed(runtime.ObservationError, ctx.Err())
		}
		if started.process.PID == 0 {
			return runtime.CancellationResult{State: runtime.TerminationConfirmed, NeverRan: true}, nil
		}
		process = started.process
		select {
		case <-started.done:
			// It ended by itself, and what it left running was ended with
			// it before done was closed, see launch. A group without
			// members frees its ID for the operating system to reuse, so
			// nothing is signaled.
			return runtime.CancellationResult{State: runtime.TerminationConfirmed}, nil
		default:
		}
	}
	if started == nil {
		if e.readOutcome(reference.Identity) != nil {
			// The outcome is written after the rest of the group was
			// ended, as above.
			return runtime.CancellationResult{State: runtime.TerminationConfirmed}, nil
		}
		// Started by a worker that is gone. Its process group is only
		// signaled when it is certain to be the one recorded.
		switch groupState(process) {
		case groupGone:
			return runtime.CancellationResult{State: runtime.TerminationConfirmed}, nil
		case groupUnverified:
			return runtime.CancellationResult{State: runtime.TerminationUnknown}, failed(runtime.ObservationError, fmt.Errorf("process %d may be attempt %q left by a worker that is gone, or an unrelated process that reused its ID; end it manually if it is the task", process.PID, reference.Identity.AttemptID))
		}
	}

	var ended <-chan struct{}
	if started != nil {
		ended = started.done
	}
	if err := endGroup(ctx, process, e.stopGrace, ended); err != nil {
		return runtime.CancellationResult{State: runtime.TerminationUnknown}, failed(runtime.ObservationError, err)
	}
	return runtime.CancellationResult{State: runtime.TerminationConfirmed}, nil
}

type logSource struct {
	identity runtime.TaskAttemptIdentity
	path     string
	// done is closed when the process ended; nil when that is not known to
	// this Executor, in which case the log is read as it is.
	done <-chan struct{}
}

func (s logSource) Identity() runtime.TaskAttemptIdentity { return s.identity }

func (s logSource) Stream(ctx context.Context, follow bool, destination io.Writer) error {
	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	for {
		// Read whether the process has ended before copying, so that what it
		// wrote last is not missed.
		ended := true
		if follow && s.done != nil {
			select {
			case <-s.done:
			default:
				ended = false
			}
		}
		if _, err := io.Copy(destination, file); err != nil {
			return err
		}
		if ended {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (e *Executor) Logs(_ context.Context, reference runtime.ExecutionReference) (runtime.ExecutionLogSource, error) {
	if _, err := e.processOf(reference); err != nil {
		return nil, err
	}
	source := logSource{identity: reference.Identity, path: e.attemptFile(reference.Identity, logFileName)}
	if started := e.started(reference.Identity); started != nil {
		source.done = started.done
	}
	return source, nil
}

// Cleanup removes the attempt's files, including its virtual environment and
// log. Published artifacts are not touched.
func (e *Executor) Cleanup(_ context.Context, reference runtime.ExecutionReference) error {
	if _, err := e.processOf(reference); err != nil {
		return err
	}
	started := e.started(reference.Identity)
	if started != nil {
		select {
		case <-started.done:
		default:
			// Also while it is staged: Submit removes what it staged if it
			// does not start the attempt.
			return failed(runtime.ExecutionCleanupError, fmt.Errorf("attempt %q is still running or being started; cancel it before cleaning up", reference.Identity.AttemptID))
		}
	}
	directory := e.staging.AttemptDirectory(reference.Identity)
	if err := os.RemoveAll(directory); err != nil {
		return failed(runtime.ExecutionCleanupError, fmt.Errorf("failed to remove the files of attempt %q in %q; delete the directory manually: %w", reference.Identity.AttemptID, directory, err))
	}
	e.mutex.Lock()
	// Not a submission of the attempt that began meanwhile.
	if e.attempts[reference.Identity.AttemptID] == started {
		delete(e.attempts, reference.Identity.AttemptID)
	}
	e.mutex.Unlock()
	return nil
}
