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

// Package coordinator executes pipeline runs on the KFP runtime, handing
// resolved tasks to a workload executor plugin.
//
// It uses the same driver and launcher code as Argo deployments, and replaces
// what Argo Workflows does: ordering, parallelism, conditions and retries.
package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	"github.com/kubeflow/pipelines/backend/src/v2/compiler"
	"github.com/kubeflow/pipelines/backend/src/v2/config"
	"github.com/kubeflow/pipelines/backend/src/v2/driver"
	drivercommon "github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/client-go/kubernetes"
)

// executorLogsKey is the artifact the driver declares for a task's log.
const executorLogsKey = "executor-logs"

// terminatedMessage marks tasks of a stopped run. The UI shows tasks with
// exactly this message as canceled.
const terminatedMessage = "terminated"

// defaultCancelPollInterval is how often a run checks for a stop request.
const defaultCancelPollInterval = time.Second

// RunStore is the coordinator's durable state outside the task and artifact
// APIs.
type RunStore interface {
	// PipelineJob returns the validated job stored when the run was created.
	PipelineJob(ctx context.Context, runID string) (*pipelinespec.PipelineJob, error)
	// SetRunState records the run's state. message explains a failure.
	SetRunState(ctx context.Context, runID string, state apiv2.RuntimeState, message string) error
	// CancelRequested reports whether the user asked to stop the run.
	CancelRequested(ctx context.Context, runID string) (bool, error)
	// ClaimRun records the run's executor once and returns the recorded one.
	ClaimRun(runID, executorType string) (string, error)
	// StartAttempt records an attempt before launch, replacing the task's
	// earlier one. retry is the number of retries used, request what is needed
	// to finish the attempt after a restart, and notBefore a retry's earliest
	// launch time.
	StartAttempt(runID, taskID, attemptID string, retry int, request string, notBefore time.Time) error
	// DecideRetry records that the attempt is over and will be retried, before
	// its resources are released. The attempt keeps its reference until
	// StartAttempt replaces it.
	DecideRetry(taskID, attemptID string, retry int, notBefore time.Time) error
	// SetFirstSubmission records when the first attempt was submitted, unless
	// already recorded. The time limit for retries counts from it.
	SetFirstSubmission(taskID, attemptID string, submittedAt time.Time) error
	// Attempts returns the attempts of the run that are not finished.
	Attempts(runID string) ([]Attempt, error)
	// SetAttemptReference records the executor's handle of the workload.
	SetAttemptReference(taskID, attemptID, reference string) error
	// FinishAttempt removes the attempt once nothing is left to recover.
	FinishAttempt(taskID, attemptID string) error
	// Workspace returns the run's requested provisioner and workspace
	// reference, each "" if absent.
	Workspace(runID string) (provisioner, reference string, err error)
	// SetWorkspaceReference records the reference; "" removes it.
	SetWorkspaceReference(runID, reference string) error
}

// Attempt is the durable record of an attempt in flight.
type Attempt struct {
	TaskID    string
	AttemptID string
	// Retry is the number of retries used when the attempt started.
	Retry int
	// Request is what StartAttempt stored.
	Request string
	// Reference is the executor's handle of the workload, or "".
	Reference string
	// NotBefore is when a retry may be launched; zero means at once.
	NotBefore time.Time
	// RetryDecided is set if the attempt is over and will be retried. Retry and
	// NotBefore are then the retry's.
	RetryDecided bool
	// FirstSubmitted is when the first attempt was submitted, or zero.
	FirstSubmitted time.Time
}

// Options configures a Coordinator.
type Options struct {
	API      kfpapi.API
	Runs     RunStore
	Executor runtime.WorkloadExecutorPlugin
	// WorkspaceProvisioners provide workspaces; the executor must support them
	// too.
	WorkspaceProvisioners []runtime.WorkspaceProvisionerPlugin
	// DefaultPipelineRoot stores the artifacts of runs without their own root.
	DefaultPipelineRoot string
	// CacheDisabled turns task caching off for the deployment.
	CacheDisabled bool
	// CancelPollInterval overrides how often a run checks for a stop request.
	CancelPollInterval time.Duration
	// RetryBackoffScale scales waits before retries, for tests. Zero means
	// unscaled.
	RetryBackoffScale float64
	// ReconcileInterval is the first pause before asking again about a workload
	// of unknown outcome. It doubles up to maxReconcileInterval and defaults to
	// two seconds.
	ReconcileInterval time.Duration
}

// maxReconcileInterval caps ReconcileInterval's doubling.
const maxReconcileInterval = 30 * time.Second

// nextPause returns the pause that follows pause.
func nextPause(pause time.Duration) time.Duration {
	return min(2*pause, maxReconcileInterval)
}

// Coordinator executes runs.
type Coordinator struct {
	options Options
	clients clients
	// slots bounds attempts across all runs to the executor's capacity; nil is
	// unlimited.
	slots chan struct{}
	// held lists attempts that keep their slot because their workload may still
	// run.
	heldMutex sync.Mutex
	held      map[string]bool
}

// holdSlot notes that an attempt keeps the unit of capacity it acquired.
func (c *Coordinator) holdSlot(attemptID string) {
	if c.slots == nil {
		return
	}
	c.heldMutex.Lock()
	defer c.heldMutex.Unlock()
	if c.held == nil {
		c.held = map[string]bool{}
	}
	c.held[attemptID] = true
}

// returnSlot frees the slot an attempt kept, if any, once its workload is gone.
func (c *Coordinator) returnSlot(attemptID string) {
	c.heldMutex.Lock()
	kept := c.held[attemptID]
	delete(c.held, attemptID)
	c.heldMutex.Unlock()
	if kept {
		<-c.slots
	}
}

// New returns a Coordinator.
func New(options Options) (*Coordinator, error) {
	if options.API == nil || options.Runs == nil || options.Executor == nil {
		return nil, errors.New("a coordinator needs an API client, a run store and an executor")
	}
	if options.DefaultPipelineRoot == "" {
		return nil, errors.New("a coordinator needs a default pipeline root; configure where artifacts are stored")
	}
	if err := options.Executor.Capabilities().Validate(); err != nil {
		return nil, fmt.Errorf("executor %q declares inconsistent capabilities: %w", options.Executor.Type(), err)
	}
	capacity := options.Executor.Capacity()
	if err := capacity.Validate(); err != nil {
		return nil, fmt.Errorf("executor %q declares an unusable capacity: %w", options.Executor.Type(), err)
	}
	if options.CancelPollInterval <= 0 {
		options.CancelPollInterval = defaultCancelPollInterval
	}
	if options.ReconcileInterval <= 0 {
		options.ReconcileInterval = 2 * time.Second
	}
	coordinator := &Coordinator{options: options, clients: clients{api: options.API}}
	if capacity.MaxActiveTasks != nil {
		coordinator.slots = make(chan struct{}, *capacity.MaxActiveTasks)
	}
	return coordinator, nil
}

// clients gives the driver and launcher their API client. The Kubernetes client
// is never used.
type clients struct {
	api kfpapi.API
}

func (c clients) K8sClient() kubernetes.Interface { return nil }
func (c clients) KFPAPIClient() kfpapi.API        { return c.api }

// publishedElsewhere is an object store for artifacts the executor already
// published.
type publishedElsewhere struct{}

func (publishedElsewhere) UploadArtifact(context.Context, string, string, string) error { return nil }
func (publishedElsewhere) DownloadArtifact(context.Context, string, string, string) error {
	return nil
}
func (publishedElsewhere) RefreshSession() error { return nil }

// outcome is how a task or DAG ended, as far as scheduling is concerned.
type outcome int

const (
	// succeeded covers a cache hit too: dependents may run.
	succeeded outcome = iota
	// skipped means the task's condition was false or its loop had no items.
	skipped
	// omitted tasks never started, because a dependency did not succeed. They
	// have no record.
	omitted
	// failed fails the enclosing DAG.
	failed
)

// run is the execution of one pipeline run.
type run struct {
	coordinator *Coordinator
	// ctx outlives a stop request, so that outcomes can still be recorded.
	ctx context.Context
	// active is canceled when the user stops the run.
	active context.Context
	// stop cancels active.
	stop     context.CancelFunc
	id       string
	plan     *plan
	base     drivercommon.Options
	canceled atomic.Bool
	// workspace is the run's workspace, or nil when its pipeline has none.
	workspace *provisionedWorkspace
	// before is what an earlier execution recorded, or nil.
	before *progress

	mutex sync.Mutex
	// failure is the first failure, reported as the run's.
	failure string
	// unrecorded is set if an outcome could not be recorded. The run is then
	// left unfinished.
	unrecorded error
}

// dag is one execution of a DAG component: the root, a nested DAG or a loop
// iteration.
type dag struct {
	component *pipelinespec.ComponentSpec
	// taskID is the DAG's own task, the parent of the tasks it contains.
	taskID string
	scope  string
	// iteration is the index within the innermost enclosing loop, or -1.
	iteration int
}

// Execute runs a run to completion and records its outcome. It returns an error
// only if the outcome could not be recorded, leaving the run unfinished.
func (c *Coordinator) Execute(ctx context.Context, runID string) error {
	executor, err := c.options.Runs.ClaimRun(runID, c.options.Executor.Type())
	if err != nil {
		return err
	}
	if executor != c.options.Executor.Type() {
		// Leave the run for a worker with its executor. This one cannot find
		// its workloads, and failing it would be final.
		return fmt.Errorf("executor-mismatch: run %s was started with executor %q but this worker is configured with %q; nothing was resubmitted and the run was left as it is. Restore the original executor to continue the run",
			runID, executor, c.options.Executor.Type())
	}
	job, err := c.options.Runs.PipelineJob(ctx, runID)
	if err != nil {
		return err
	}
	// The platform spec was checked at submission; the stored job has none.
	planned, err := newPlan(job, nil, c.options.Executor.Capabilities())
	if err != nil {
		return c.failUnexecutable(ctx, runID, err)
	}
	if err := c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_RUNNING, ""); err != nil {
		return err
	}
	workspace, err := c.provisionWorkspace(ctx, runID)
	if err != nil {
		if errors.As(err, new(workspaceUnavailable)) {
			return c.failUnexecutable(ctx, runID, err)
		}
		// A database error: the run is tried again later.
		return err
	}

	active, stop := context.WithCancel(ctx)
	defer stop()
	execution := &run{coordinator: c, ctx: ctx, active: active, stop: stop, id: runID, plan: planned, workspace: workspace}
	if err := execution.loadProgress(); err != nil {
		return err
	}
	// The run may have been stopped while no worker was executing it.
	if requested, err := c.options.Runs.CancelRequested(ctx, runID); err != nil {
		return err
	} else if requested {
		execution.canceled.Store(true)
		stop()
		if execution.before == nil {
			// Nothing started. Release the workspace before recording the
			// outcome.
			if err := c.ReleaseWorkspace(ctx, runID); err != nil {
				glog.Warningf("The workspace of run %s is kept and its cleanup retried at the next start: %v", runID, err)
			}
			return c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_CANCELED, terminatedMessage)
		}
	}
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		execution.watchForCancel()
	}()
	rootOutcome := execution.executeRoot(job)
	stop()
	<-watched

	if ctx.Err() != nil {
		// The worker is stopping. The run stays as it is for the next start.
		return ctx.Err()
	}
	if execution.unrecorded != nil {
		return execution.unrecorded
	}
	execution.settleLeftAttempts()
	// Delete the workspace first, so that a finished run can be deleted. If
	// that fails, the reference stays and cleanup is retried later.
	if held, err := c.options.Runs.Attempts(runID); err != nil || len(held) > 0 {
		// A remaining attempt's workload may still use the workspace. Both are
		// released when it is settled.
		glog.Warningf("The workspace of run %s is kept while %d of its attempts are not released (%v)", runID, len(held), err)
	} else if err := c.ReleaseWorkspace(ctx, runID); err != nil {
		glog.Warningf("The workspace of run %s is kept and its cleanup retried at the next start: %v", runID, err)
	}
	switch {
	case execution.canceled.Load():
		err = c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_CANCELED, terminatedMessage)
	case rootOutcome == failed:
		err = c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_FAILED, execution.failure)
	default:
		err = c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_SUCCEEDED, "")
	}
	return err
}

// failUnexecutable fails a run that cannot be executed, first releasing what an
// earlier execution left. What cannot be released is settled later.
func (c *Coordinator) failUnexecutable(ctx context.Context, runID string, cause error) error {
	if released, err := c.Settle(ctx, runID); err != nil {
		glog.Warningf("Run %s cannot be executed and is recorded as failed. %d of its attempts were released; what it still holds is kept and its release retried later: %v", runID, released, err)
	}
	return c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_FAILED, cause.Error())
}

// executionEnvironment is the executor's type and any details it reports, for
// the cache fingerprint. The same task may compute different results in a
// container and with the host's Python.
func (c *Coordinator) executionEnvironment() string {
	environment := c.options.Executor.Type()
	if describer, describes := c.options.Executor.(runtime.ExecutionEnvironmentDescriber); describes {
		if more := describer.ExecutionEnvironment(); more != "" {
			environment += "/" + more
		}
	}
	return environment
}

// provisionedWorkspace is a run's workspace and the plugin that provides it.
type provisionedWorkspace struct {
	provisioner runtime.WorkspaceProvisionerPlugin
	reference   runtime.WorkspaceReference
}

// workspaceProvisioner returns the configured provisioner of a type, if the
// executor supports it.
func (c *Coordinator) workspaceProvisioner(provisionerType string) (runtime.WorkspaceProvisionerPlugin, error) {
	supported := false
	for _, candidate := range c.options.Executor.Capabilities().SupportedWorkspaceProvisioners {
		supported = supported || candidate == provisionerType
	}
	if !supported {
		return nil, fmt.Errorf("the %s executor cannot use a %q workspace", c.options.Executor.Type(), provisionerType)
	}
	for _, provisioner := range c.options.WorkspaceProvisioners {
		if provisioner.Type() == provisionerType {
			return provisioner, nil
		}
	}
	return nil, fmt.Errorf("this worker has no %q workspace provisioner configured", provisionerType)
}

// workspaceUnavailable means the workspace cannot be provided. Other errors of
// provisionWorkspace are the database's.
type workspaceUnavailable struct{ error }

func (e workspaceUnavailable) Unwrap() error { return e.error }

// provisionWorkspace returns the run's workspace, creating it if needed, or nil
// if none is requested. The reference is recorded before use, so that it is
// always cleaned up.
func (c *Coordinator) provisionWorkspace(ctx context.Context, runID string) (*provisionedWorkspace, error) {
	provisionerType, _, err := c.options.Runs.Workspace(runID)
	if err != nil {
		return nil, err
	}
	if provisionerType == "" {
		return nil, nil
	}
	provisioner, err := c.workspaceProvisioner(provisionerType)
	if err != nil {
		return nil, workspaceUnavailable{fmt.Errorf("the pipeline requests a workspace, but %w", err)}
	}
	reference, err := provisioner.Provision(ctx, runtime.WorkspaceRequest{RunID: runID})
	if err != nil {
		return nil, workspaceUnavailable{fmt.Errorf("failed to provision the run's workspace: %w", err)}
	}
	encoded, err := json.Marshal(reference)
	if err != nil {
		return nil, workspaceUnavailable{err}
	}
	if err := c.options.Runs.SetWorkspaceReference(runID, string(encoded)); err != nil {
		return nil, err
	}
	return &provisionedWorkspace{provisioner: provisioner, reference: reference}, nil
}

// ReleaseWorkspace cleans up a finished run's workspace, if any. On failure the
// reference is kept, so calling it again retries.
func (c *Coordinator) ReleaseWorkspace(ctx context.Context, runID string) error {
	_, encoded, err := c.options.Runs.Workspace(runID)
	if err != nil || encoded == "" {
		return err
	}
	var reference runtime.WorkspaceReference
	if err := json.Unmarshal([]byte(encoded), &reference); err != nil {
		return fmt.Errorf("the workspace reference of run %s is unreadable: %w", runID, err)
	}
	var provisioner runtime.WorkspaceProvisionerPlugin
	for _, candidate := range c.options.WorkspaceProvisioners {
		if candidate.Type() == reference.Provisioner {
			provisioner = candidate
		}
	}
	if provisioner == nil {
		return fmt.Errorf("this worker has no %q workspace provisioner configured to clean up the workspace of run %s", reference.Provisioner, runID)
	}
	if err := provisioner.Cleanup(ctx, reference); err != nil {
		return err
	}
	return c.options.Runs.SetWorkspaceReference(runID, "")
}

// watchForCancel stops the run's active work once the user asks for it.
func (r *run) watchForCancel() {
	ticker := time.NewTicker(r.coordinator.options.CancelPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.active.Done():
			return
		case <-ticker.C:
		}
		r.stopRequested()
	}
}

// stopRequested is like stopping, but first looks for a stop request that
// watchForCancel has not seen yet. If that fails, watchForCancel looks again.
func (r *run) stopRequested() bool {
	if r.stopping() {
		return true
	}
	requested, err := r.coordinator.options.Runs.CancelRequested(r.ctx, r.id)
	if err != nil {
		glog.Warningf("Could not check whether run %s was stopped: %v", r.id, err)
	} else if requested {
		r.canceled.Store(true)
		r.stop()
	}
	return r.stopping()
}

// fail records a failure of the run and returns the failed outcome.
func (r *run) fail(format string, arguments ...any) outcome {
	message := fmt.Sprintf(format, arguments...)
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.failure == "" {
		r.failure = message
	}
	glog.Infof("Run %s: %s", r.id, message)
	return failed
}

// lost records that an outcome could not be written, so the run stays
// unfinished.
func (r *run) lost(err error) outcome {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.unrecorded == nil {
		r.unrecorded = err
	}
	return failed
}

// leftUnfinished reports whether an outcome could not be recorded.
func (r *run) leftUnfinished() bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.unrecorded != nil
}

// stopping reports whether no new work should start.
func (r *run) stopping() bool {
	return r.active.Err() != nil
}

// freshRun returns the run with its current tasks, from which the driver
// resolves inputs.
func (r *run) freshRun() (*apiv2.Run, error) {
	fullView := apiv2.GetRunRequest_FULL
	fetched, err := r.coordinator.options.API.GetRun(r.ctx, &apiv2.GetRunRequest{RunId: r.id, View: &fullView})
	if err != nil {
		return nil, fmt.Errorf("read run %s: %w", r.id, err)
	}
	return fetched, nil
}

func (r *run) task(taskID string) (*apiv2.PipelineTask, error) {
	fetched, err := r.coordinator.options.API.GetTask(r.ctx, &apiv2.GetTaskRequest{TaskId: taskID, RunId: r.id})
	if err != nil {
		return nil, fmt.Errorf("read task %s of run %s: %w", taskID, r.id, err)
	}
	return fetched, nil
}

// scopePath returns the scope of a task within the DAG at scope.
func (r *run) scopePath(scope, taskName string) (util.ScopePath, error) {
	return util.ScopePathFromStringPathWithNewTaskParsed(r.plan.spec, r.plan.specStruct, scope, taskName)
}

// resourceName returns the job's resource name. It starts with the pipeline's
// name, as an Argo Workflow's does, and is stable for a run.
func resourceName(pipelineName, runID string) string {
	if pipelineName == "" {
		return runID
	}
	return pipelineName + "-" + runID
}

// executeRoot starts the pipeline's root DAG and runs it.
func (r *run) executeRoot(job *pipelinespec.PipelineJob) outcome {
	c := r.coordinator
	current, err := r.freshRun()
	if err != nil {
		return r.lost(err)
	}
	if current.GetNamespace() == "" {
		return r.fail("the run has no namespace; set POD_NAMESPACE on the API server")
	}
	// Submission rejects such roots, but this run may predate that, or the root
	// may have changed.
	pipelineRoot := current.GetRuntimeConfig().GetPipelineRoot()
	if pipelineRoot == "" {
		pipelineRoot = c.options.DefaultPipelineRoot
	}
	if err := objectstore.CheckRoot(pipelineRoot); err != nil {
		return r.fail("the run's pipeline root cannot be used: %v", err)
	}
	scope, err := util.ScopePathFromDotNotationParsed(r.plan.spec, r.plan.specStruct, rootScope)
	if err != nil {
		return r.fail("the pipeline has no root DAG: %v", err)
	}
	r.base = drivercommon.Options{
		PipelineName:   r.plan.spec.GetPipelineInfo().GetName(),
		Run:            current,
		RunName:        resourceName(r.plan.spec.GetPipelineInfo().GetName(), r.id),
		RunDisplayName: current.GetDisplayName(),
		Namespace:      current.GetNamespace(),
		IterationIndex: -1,
		CacheDisabled:  c.options.CacheDisabled,
		PodName:        "kfp-runtime",
		PodUID:         r.id,
		// Makes the driver declare the log artifact, which the runtime fills.
		PublishLogs:      "true",
		PluginDispatcher: plugins.NoOpDispatcher{},
		LauncherConfig:   r.launcherConfig,
		// See executionEnvironment.
		ExecutionEnvironment: c.executionEnvironment(),
	}

	options := r.base
	options.Component = r.plan.spec.GetRoot()
	options.ScopePath = scope
	// Tasks resolve pipeline inputs from the job, so unset ones need defaults.
	compiler.FillRootParameterDefaults(job, r.plan.spec)
	options.RuntimeConfig = job.GetRuntimeConfig()
	rootTaskID := ""
	if recorded := r.before.rootTask(); recorded != nil {
		// Continuing: the root task exists. Only a success means every task is
		// over; see resumeTask.
		if result, over := recordedOutcome(recorded); over && result != failed {
			return result
		}
		rootTaskID = recorded.GetTaskId()
	} else {
		root, err := driver.RootDAG(r.ctx, options, c.clients)
		if err != nil {
			return r.fail("failed to start the pipeline: %v", err)
		}
		rootTaskID = root.TaskID
	}
	result := r.executeDAG(dag{component: r.plan.spec.GetRoot(), taskID: rootTaskID, scope: rootScope, iteration: -1})
	r.finishDAGTask(rootTaskID, result)
	return result
}

func (r *run) launcherConfig(context.Context, string) (*config.Config, error) {
	return config.NewLocalConfig(r.coordinator.options.DefaultPipelineRoot), nil
}

// executeDAG runs a DAG's tasks as their dependencies allow, and returns once
// none is running or can start.
//
// As on Argo Workflows, a task needs all its dependencies to succeed, and
// nothing new starts after a failure. Exit tasks start once their dependencies
// are over, whatever the outcome.
func (r *run) executeDAG(d dag) outcome {
	tasks := d.component.GetDag().GetTasks()
	type finished struct {
		name   string
		result outcome
	}
	results := make(chan finished, len(tasks))
	done := map[string]outcome{}
	started := map[string]bool{}
	running := 0
	// Failures from an earlier execution also hold back new tasks.
	anyFailed := r.before.failedIn(d, tasks)

	for {
		for name, task := range tasks {
			if started[name] {
				continue
			}
			if _, isDone := done[name]; isDone {
				continue
			}
			if r.before.task(d, name) != nil {
				// Already started by an earlier worker, so keep its outcome or
				// continue it.
				started[name] = true
				running++
				go func() {
					results <- finished{name: name, result: r.executeTask(d, name, task)}
				}()
				continue
			}
			ready, allSucceeded := true, true
			for _, dependency := range dependencies(task) {
				result, finished := done[dependency]
				ready = ready && finished
				allSucceeded = allSucceeded && finished && result == succeeded
			}
			afterCompletion := runsAfterCompletion(task)
			switch {
			case r.stopping():
				// A stopped run starts nothing more, exit handlers included.
				done[name] = omitted
			case r.leftUnfinished():
				// A task whose outcome could not be stored still reads as
				// running, which an exit task would see. Continue the run
				// later.
				done[name] = omitted
			case afterCompletion && ready:
			case afterCompletion:
				continue
			case anyFailed:
				done[name] = omitted
			case !ready:
				continue
			case !allSucceeded:
				done[name] = omitted
			}
			if _, isDone := done[name]; isDone {
				continue
			}
			started[name] = true
			running++
			go func() {
				results <- finished{name: name, result: r.executeTask(d, name, task)}
			}()
		}
		if running == 0 {
			// Omitting a task can make its dependents omittable in turn.
			if len(done) == len(tasks) || !r.settlesMore(tasks, done, started) {
				break
			}
			continue
		}
		completed := <-results
		running--
		done[completed.name] = completed.result
		anyFailed = anyFailed || completed.result == failed
		// Before starting what waited for this task.
		r.stopRequested()
	}
	if anyFailed {
		return failed
	}
	return succeeded
}

// settlesMore reports whether another pass can decide a task. It prevents
// spinning on an invalid DAG.
func (r *run) settlesMore(tasks map[string]*pipelinespec.PipelineTaskSpec, done map[string]outcome, started map[string]bool) bool {
	for name, task := range tasks {
		if _, isDone := done[name]; isDone || started[name] {
			continue
		}
		ready := true
		for _, dependency := range dependencies(task) {
			_, finished := done[dependency]
			ready = ready && finished
		}
		if ready || r.stopping() || r.leftUnfinished() {
			return true
		}
	}
	return false
}

// executeTask runs one task of a DAG according to what its component is.
func (r *run) executeTask(d dag, name string, task *pipelinespec.PipelineTaskSpec) outcome {
	component := r.plan.spec.GetComponents()[task.GetComponentRef().GetName()]
	scope, err := r.scopePath(d.scope, name)
	if err != nil {
		return r.fail("task %q: %v", name, err)
	}
	if recorded := r.before.task(d, name); recorded != nil {
		return r.resumeTask(d, name, task, component, scope, recorded)
	}
	if component.GetDag() != nil {
		return r.executeDAGTask(d, name, task, component, scope)
	}
	executor := r.plan.executorOf(component)
	if executor.GetImporter() != nil {
		return r.executeImporter(d, name, task, component, executor.GetImporter(), scope)
	}
	return r.executeContainer(d, name, task, component, executor.GetContainer(), scope)
}

// driverOptions returns the driver options common to every task of a DAG.
func (r *run) driverOptions(d dag, name string, task *pipelinespec.PipelineTaskSpec, component *pipelinespec.ComponentSpec, scope util.ScopePath) (drivercommon.Options, error) {
	options := r.base
	current, err := r.freshRun()
	if err != nil {
		return options, err
	}
	parent, err := r.task(d.taskID)
	if err != nil {
		return options, err
	}
	options.Run = current
	options.ParentTask = parent
	options.Component = component
	options.Task = task
	options.TaskName = name
	options.ScopePath = scope
	options.IterationIndex = d.iteration
	return options, nil
}

// executeDAGTask runs a nested pipeline, condition, exit handler group or loop.
func (r *run) executeDAGTask(d dag, name string, task *pipelinespec.PipelineTaskSpec, component *pipelinespec.ComponentSpec, scope util.ScopePath) outcome {
	options, err := r.driverOptions(d, name, task, component, scope)
	if err != nil {
		return r.lost(err)
	}
	// The driver resolves inputs, evaluates the condition and creates the task.
	// It records a false condition or an empty loop as skipped.
	execution, err := driver.DAG(r.ctx, options, r.coordinator.clients)
	if err != nil {
		return r.fail("task %q failed: %v", name, err)
	}
	if !execution.WillTrigger() {
		return skipped
	}
	nested := dag{component: component, taskID: execution.TaskID, scope: scope.DotNotation(), iteration: d.iteration}
	if task.GetParameterIterator() == nil {
		result := r.executeDAG(nested)
		r.finishDAGTask(execution.TaskID, result)
		return result
	}

	if execution.IterationCount == nil || *execution.IterationCount == 0 {
		return skipped
	}
	result := r.executeIterations(nested, *execution.IterationCount, int(task.GetIteratorPolicy().GetParallelismLimit()))
	r.finishDAGTask(execution.TaskID, result)
	return result
}

// executeIterations runs a loop body once per item, at most limit at a time if
// positive. No iteration starts after one failed.
func (r *run) executeIterations(body dag, count, limit int) outcome {
	if limit <= 0 || limit > count {
		limit = count
	}
	var (
		group     sync.WaitGroup
		anyFailed atomic.Bool
		admission = make(chan struct{}, limit)
	)
	// Failures recorded earlier also stop new iterations, but ones that had
	// started are always continued: their workloads may be running.
	started, failedBefore := r.before.iterations(body, count)
	if failedBefore {
		anyFailed.Store(true)
	}
	for index := 0; index < count; index++ {
		admission <- struct{}{}
		if !started[index] && (anyFailed.Load() || r.stopping() || r.leftUnfinished()) {
			// Skip this one; later iterations may have started already.
			<-admission
			continue
		}
		iteration := body
		iteration.iteration = index
		group.Add(1)
		go func() {
			defer group.Done()
			defer func() { <-admission }()
			if r.executeDAG(iteration) == failed {
				anyFailed.Store(true)
			}
		}()
	}
	group.Wait()
	if anyFailed.Load() {
		return failed
	}
	return succeeded
}

// finishDAGTask sets a DAG's final state if its tasks did not.
//
// States roll up only once every task has a record, and omitted tasks have
// none.
func (r *run) finishDAGTask(taskID string, result outcome) {
	if r.ctx.Err() != nil {
		// The worker is stopping, not the DAG. The next worker continues it.
		return
	}
	r.mutex.Lock()
	lost := r.unrecorded != nil
	r.mutex.Unlock()
	if lost {
		// A task's outcome could not be recorded, so leave its DAGs for whoever
		// continues the run.
		return
	}
	api := r.coordinator.options.API
	current, err := r.task(taskID)
	if err != nil {
		r.lost(err)
		return
	}
	if current.GetState() != apiv2.PipelineTask_RUNNING {
		return
	}
	current.State = apiv2.PipelineTask_SUCCEEDED
	if result == failed || r.canceled.Load() {
		current.State = apiv2.PipelineTask_FAILED
		if r.canceled.Load() {
			current.StatusMetadata = &apiv2.PipelineTask_StatusMetadata{Message: terminatedMessage}
		}
	}
	current.EndTime = timestamppb.Now()
	if _, err := api.UpdateTask(r.ctx, &apiv2.UpdateTaskRequest{TaskId: taskID, RunId: r.id, Task: current}); err != nil {
		r.lost(fmt.Errorf("record the state of task %s: %w", taskID, err))
		return
	}
	if current.GetParentTaskId() == "" {
		// The root has no parent. Rolling up would recompute its own state, and
		// could turn a failure into a success while a task is still stored as
		// running.
		return
	}
	refreshed, err := r.freshRun()
	if err != nil {
		r.lost(err)
		return
	}
	if err := api.UpdateStatuses(r.ctx, refreshed, r.plan.specStruct, current); err != nil {
		r.lost(fmt.Errorf("roll up the state of task %s: %w", taskID, err))
	}
}
