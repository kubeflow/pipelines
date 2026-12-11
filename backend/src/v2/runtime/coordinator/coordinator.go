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

// Package coordinator executes pipeline runs on the KFP-owned runtime
// (KEP-15214). It interprets the pipeline and hands each resolved task to a
// workload executor plugin.
//
// Tasks are resolved by the same driver code and recorded by the same
// launcher code that an Argo Workflows deployment runs in pods, so a task
// looks the same to the API and UI whichever engine ran it. What this
// package adds is what Argo Workflows otherwise provides: the order in which
// tasks run, how many run at once, which run at all, and when to retry.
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

// executorLogsKey is the output artifact the driver declares for a task's
// log. The coordinator fills it; the component never sees it.
const executorLogsKey = "executor-logs"

// terminatedMessage is recorded on the tasks of a run that the user stopped.
// The UI shows a failed task with exactly this message as canceled.
const terminatedMessage = "terminated"

// defaultCancelPollInterval is how often a running run checks whether the
// user asked to stop it.
const defaultCancelPollInterval = time.Second

// RunStore is the durable state the coordinator keeps outside the task and
// artifact APIs.
type RunStore interface {
	// PipelineJob returns the validated job stored when the run was created.
	PipelineJob(ctx context.Context, runID string) (*pipelinespec.PipelineJob, error)
	// SetRunState records a state transition of the run. A final state also
	// records the finish time. message explains a failure to the user.
	SetRunState(ctx context.Context, runID string, state apiv2.RuntimeState, message string) error
	// CancelRequested reports whether the user asked to stop the run.
	CancelRequested(ctx context.Context, runID string) (bool, error)
	// ClaimRun records the run's executor once and returns the recorded one.
	ClaimRun(runID, executorType string) (string, error)
	// StartAttempt records an attempt before its workload is launched, with
	// the number of retries the task has used and what is needed to finish
	// the attempt after a restart. It replaces the task's earlier attempt.
	// notBefore is when a retry may be launched; the zero time means at once.
	StartAttempt(runID, taskID, attemptID string, retry int, request string, notBefore time.Time) error
	// DecideRetry records that the attempt is over and that the task is
	// retried, before anything of the attempt is released: what is left of
	// a workload is the only other record of how it ended. retry is the
	// number of retries the task will then have used, and notBefore when
	// the retry may be launched. The attempt stays the task's, with its
	// reference, until StartAttempt replaces it.
	DecideRetry(taskID, attemptID string, retry int, notBefore time.Time) error
	// SetFirstSubmission records when the task's first attempt was
	// submitted, unless a time is recorded already. The time a retry policy
	// allows for retries is counted from it.
	SetFirstSubmission(taskID, attemptID string, submittedAt time.Time) error
	// Attempts returns the attempts of the run that are not finished.
	Attempts(runID string) ([]Attempt, error)
	// SetAttemptReference records the executor's handle of the workload.
	SetAttemptReference(taskID, attemptID, reference string) error
	// FinishAttempt removes the attempt once nothing is left to recover.
	FinishAttempt(taskID, attemptID string) error
	// Workspace returns the provisioner the run's pipeline requested a
	// workspace from and that provisioner's reference to it, each "" when
	// there is none.
	Workspace(runID string) (provisioner, reference string, err error)
	// SetWorkspaceReference records the reference; "" removes it.
	SetWorkspaceReference(runID, reference string) error
}

// Attempt is the durable record of an attempt in flight.
type Attempt struct {
	TaskID    string
	AttemptID string
	// Retry is the number of retries the task had used when the attempt
	// started.
	Retry int
	// Request is what StartAttempt stored.
	Request string
	// Reference is the executor's handle of the workload, or "" when none
	// was recorded.
	Reference string
	// NotBefore is when a retry may be launched; zero means at once.
	NotBefore time.Time
	// RetryDecided is set for an attempt that is over and is to be retried,
	// as DecideRetry recorded it: Retry and NotBefore are the retry's.
	RetryDecided bool
	// FirstSubmitted is when the task's first attempt was submitted, as
	// SetFirstSubmission recorded it, or zero before that.
	FirstSubmitted time.Time
}

// Options configures a Coordinator.
type Options struct {
	API      kfpapi.API
	Runs     RunStore
	Executor runtime.WorkloadExecutorPlugin
	// WorkspaceProvisioners provide pipeline run workspaces. A run can only
	// use one that the executor also supports.
	WorkspaceProvisioners []runtime.WorkspaceProvisionerPlugin
	// DefaultPipelineRoot is where runs without their own pipeline root store
	// artifacts.
	DefaultPipelineRoot string
	// CacheDisabled turns task caching off for the deployment.
	CacheDisabled bool
	// CancelPollInterval overrides how often a run checks for a stop request.
	CancelPollInterval time.Duration
	// RetryBackoffScale scales the wait before a retry; tests shorten it.
	// Zero means the pipeline's own durations.
	RetryBackoffScale float64
	// ReconcileInterval is the first pause before asking the executor again
	// about a workload whose outcome it could not tell. It doubles up to
	// maxReconcileInterval. Zero means two seconds.
	ReconcileInterval time.Duration
}

// maxReconcileInterval caps the pause between two checks of a workload whose
// outcome is unknown.
const maxReconcileInterval = 30 * time.Second

// Coordinator executes runs.
type Coordinator struct {
	options Options
	clients clients
	// slots bounds the attempts in flight across all runs to the executor's
	// capacity; nil means unlimited.
	slots chan struct{}
	// held names the attempts that kept their unit of capacity when their
	// task ended, because their workload could not be confirmed stopped.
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

// returnSlot returns the unit of capacity an attempt kept, once, when its
// workload is known to be gone. An attempt that kept none returns none.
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

// clients gives the driver and launcher their API client. There is no cluster:
// both are configured so that they never ask for the Kubernetes client.
type clients struct {
	api kfpapi.API
}

func (c clients) K8sClient() kubernetes.Interface { return nil }
func (c clients) KFPAPIClient() kfpapi.API        { return c.api }

// publishedElsewhere satisfies the launcher's object store for artifacts that
// the executor already published.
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
	// omitted means the task never started because a dependency did not
	// succeed. It has no task record.
	omitted
	// failed fails the enclosing DAG.
	failed
)

// run is the execution of one pipeline run.
type run struct {
	coordinator *Coordinator
	// ctx outlives a stop request, so that outcomes can still be recorded.
	ctx context.Context
	// active is canceled when the user stops the run. Waiting on workloads
	// and starting new work observe it.
	active   context.Context
	id       string
	plan     *plan
	base     drivercommon.Options
	canceled atomic.Bool
	// workspace is the run's workspace, or nil when its pipeline has none.
	workspace *provisionedWorkspace
	// before is what an earlier execution of the run recorded, or nil when
	// this is the run's first.
	before *progress

	mutex sync.Mutex
	// failure is the first failure, reported as the run's.
	failure string
	// unrecorded is set when an outcome could not be recorded. The run is
	// then left unfinished rather than given a state that may be wrong.
	unrecorded error
}

// dag is one execution of a DAG component: the root, a nested pipeline or
// group, or one iteration of a loop.
type dag struct {
	component *pipelinespec.ComponentSpec
	// taskID is the DAG's own task, the parent of the tasks it contains.
	taskID string
	scope  string
	// iteration is the index within the innermost enclosing loop, or -1.
	iteration int
}

// Execute runs the pipeline of runID to completion and records the outcome on
// the run. A pipeline failure is recorded, not returned: the returned error
// means the run's outcome could not be recorded and it is still unfinished.
func (c *Coordinator) Execute(ctx context.Context, runID string) error {
	executor, err := c.options.Runs.ClaimRun(runID, c.options.Executor.Type())
	if err != nil {
		return err
	}
	if executor != c.options.Executor.Type() {
		// The run's workloads are the other executor's: this one cannot
		// find, wait for or stop them. The run is left as it is, for a
		// worker with that executor to continue. Failing it would be final,
		// and is not this worker's to decide. A worker does not start over
		// such runs in the first place.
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
		// The database could not be read or written. The run stays as it is
		// and is tried again.
		return err
	}

	active, stop := context.WithCancel(ctx)
	defer stop()
	execution := &run{coordinator: c, ctx: ctx, active: active, id: runID, plan: planned, workspace: workspace}
	if err := execution.loadProgress(); err != nil {
		return err
	}
	// A stop request may predate this execution: the run was stopped while
	// no worker was executing it. Nothing new may start then.
	if requested, err := c.options.Runs.CancelRequested(ctx, runID); err != nil {
		return err
	} else if requested {
		execution.canceled.Store(true)
		stop()
		if execution.before == nil {
			// It never started, so there is nothing to stop either. Its
			// workspace, provisioned above, goes before the run is recorded
			// as over, as at the end of every run.
			if err := c.ReleaseWorkspace(ctx, runID); err != nil {
				glog.Warningf("The workspace of run %s is kept and its cleanup retried at the next start: %v", runID, err)
			}
			return c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_CANCELED, terminatedMessage)
		}
	}
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		execution.watchForCancel(stop)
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
	// None of the run's tasks is left to use the workspace. It is deleted
	// before the run is recorded as over, so that a finished run is one that
	// can be deleted, and whoever sees it finished does not find its
	// workspace still there. A failure does not hold the run's outcome back:
	// the reference stays, and the cleanup is retried at the next start.
	if held, err := c.options.Runs.Attempts(runID); err != nil || len(held) > 0 {
		// An attempt that is still recorded may have a workload that still
		// runs, one that could not be confirmed stopped, and that uses the
		// workspace. The workspace stays until the attempts are settled,
		// which is also when it is released.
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

// failUnexecutable records as failed a run that cannot be executed. An
// earlier execution may have left it with workloads that still run, and a
// run that is over must not keep them: what it holds is released first, as
// at the end of every run. What cannot be released is kept for a later
// settlement.
func (c *Coordinator) failUnexecutable(ctx context.Context, runID string, cause error) error {
	if released, err := c.Settle(ctx, runID); err != nil {
		glog.Warningf("Run %s cannot be executed and is recorded as failed. %d of its attempts were released; what it still holds is kept and its release retried later: %v", runID, released, err)
	}
	return c.options.Runs.SetRunState(ctx, runID, apiv2.RuntimeState_FAILED, cause.Error())
}

// executionEnvironment names what the executor runs a task's workload in, for
// the task's cache fingerprint: the executor's type and, for an executor
// that says more, what it says. The subprocess executor runs a component
// with the host's Python in place of its image, so the same task can compute
// one thing there and another in its container, and one thing with one
// version of the interpreter and another with the next.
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

// workspaceProvisioner returns the configured provisioner of the given type.
// The executor must support it too: a workspace its tasks cannot reach is of
// no use.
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

// workspaceUnavailable is an error that says the run's workspace cannot be
// provided, so that the run cannot be executed. Any other error of
// provisionWorkspace is the database's.
type workspaceUnavailable struct{ error }

func (e workspaceUnavailable) Unwrap() error { return e.error }

// provisionWorkspace returns the workspace of a run whose pipeline requests
// one, creating it on the run's first execution, or nil. The reference is
// recorded before any task can use the workspace, so that it is cleaned up
// whatever happens to the run.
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

// ReleaseWorkspace cleans up the workspace of a run that is over, if it has
// one. The reference is kept when cleanup fails, so that calling this again
// retries it.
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
func (r *run) watchForCancel(stop context.CancelFunc) {
	ticker := time.NewTicker(r.coordinator.options.CancelPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.active.Done():
			return
		case <-ticker.C:
		}
		requested, err := r.coordinator.options.Runs.CancelRequested(r.ctx, r.id)
		if err != nil {
			glog.Warningf("Could not check whether run %s was stopped: %v", r.id, err)
			continue
		}
		if requested {
			r.canceled.Store(true)
			stop()
			return
		}
	}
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

// lost records that an outcome could not be written to the API. The run is
// then reported as unfinished, not as whatever state it reached.
func (r *run) lost(err error) outcome {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.unrecorded == nil {
		r.unrecorded = err
	}
	return failed
}

// leftUnfinished reports whether an outcome could not be recorded, so that
// the run will be left unfinished whatever else it does.
func (r *run) leftUnfinished() bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.unrecorded != nil
}

// stopping reports whether no new work should start.
func (r *run) stopping() bool {
	return r.active.Err() != nil
}

// freshRun returns the run with its current tasks. The driver resolves a
// task's inputs from the tasks listed on the run, so every driver call needs
// the run as it is at that moment.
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

// resourceName returns what a run is called where a pipeline asks for its
// job's resource name. On Argo Workflows that is the Workflow's name, which
// starts with the pipeline's name, and pipelines rely on that. The run's ID
// follows, so the name is the run's own and the same whenever it is derived.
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
	// Every task would run, and then have nowhere to publish what it
	// produced. The server rejects such a root when the run is submitted;
	// this run was stored before it did, or the root was usable then.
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
		// The runtime retains each task's log itself, in the artifact the
		// driver declares when log publication is on.
		PublishLogs:      "true",
		PluginDispatcher: plugins.NoOpDispatcher{},
		LauncherConfig:   r.launcherConfig,
		// A cached result is reused only where the same task computes the
		// same thing: see executionEnvironment.
		ExecutionEnvironment: c.executionEnvironment(),
	}

	options := r.base
	options.Component = r.plan.spec.GetRoot()
	options.ScopePath = scope
	// As the Argo compiler does: tasks resolve pipeline inputs from the job,
	// so inputs the run left unset need their defaults there.
	compiler.FillRootParameterDefaults(job, r.plan.spec)
	options.RuntimeConfig = job.GetRuntimeConfig()
	rootTaskID := ""
	if recorded := r.before.rootTask(); recorded != nil {
		// The run was started before: its root DAG has its task and its
		// resolved inputs already.
		// Only a success means every task is over: see resumeTask.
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

// executeDAG runs the tasks of a DAG, each as soon as its dependencies allow,
// and returns once none is running and none can start.
//
// As on Argo Workflows, a task starts when all its dependencies succeeded; a
// task whose dependency failed, was skipped or was itself omitted never
// starts. After the first failure no further task starts. A task that is to
// run after its dependencies complete, such as an exit handler, starts once
// they have all finished, whatever their outcomes.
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
	// A failure an earlier execution recorded holds back new tasks from the
	// first pass on, as it did then.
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
				// It had started before the earlier worker stopped. It keeps
				// its outcome, or is continued, whatever happened around it.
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
				// Nor does a run with an outcome that could not be stored:
				// the task it belongs to is still stored as running, which is
				// what an exit handler started now would be told, and would
				// keep. The run is continued later, from that task.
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
	}
	if anyFailed {
		return failed
	}
	return succeeded
}

// settlesMore reports whether another scheduling pass can decide a task that
// is neither done nor started. It guards against spinning on a DAG that
// validation should have rejected.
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

// executeDAGTask runs a task whose component is itself a DAG: a nested
// pipeline, a condition branch, an exit handler group or a loop.
func (r *run) executeDAGTask(d dag, name string, task *pipelinespec.PipelineTaskSpec, component *pipelinespec.ComponentSpec, scope util.ScopePath) outcome {
	options, err := r.driverOptions(d, name, task, component, scope)
	if err != nil {
		return r.lost(err)
	}
	// The driver resolves the DAG's inputs, evaluates its condition and
	// creates its task. A false condition or an empty loop is recorded as
	// skipped by the driver itself.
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

// executeIterations runs a loop body once per item, at most limit at a time
// when limit is positive. After a failed iteration no further one starts.
func (r *run) executeIterations(body dag, count, limit int) outcome {
	if limit <= 0 || limit > count {
		limit = count
	}
	var (
		group     sync.WaitGroup
		anyFailed atomic.Bool
		admission = make(chan struct{}, limit)
	)
	// What an earlier execution of the run recorded decides first. An
	// iteration that failed then stops new ones from the start, as it did
	// then, whichever iteration reports first now. And an iteration that had
	// started is continued whatever happened around it: its workload may be
	// running, and has to be found again.
	started, failedBefore := r.before.iterations(body, count)
	if failedBefore {
		anyFailed.Store(true)
	}
	for index := 0; index < count; index++ {
		admission <- struct{}{}
		if !started[index] && (anyFailed.Load() || r.stopping() || r.leftUnfinished()) {
			// Not started, here or before, and not to be. Later
			// iterations that had started still follow.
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

// finishDAGTask gives a DAG's task its final state when the tasks inside it
// did not.
//
// Each finished task rolls its state up to its parent, but only once every
// task of the parent has a record. A task that was omitted has none, so a DAG
// that contains one would stay running forever.
func (r *run) finishDAGTask(taskID string, result outcome) {
	if r.ctx.Err() != nil {
		// The worker is stopping: the DAG is not over, only this execution
		// of it. The next worker continues it.
		return
	}
	r.mutex.Lock()
	lost := r.unrecorded != nil
	r.mutex.Unlock()
	if lost {
		// The outcome of a task could not be recorded, and the run is left
		// unfinished for that. No DAG is concluded over a task that is
		// still stored as running: whoever continues the run concludes them
		// once that task has its outcome.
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
		// The root has no DAG above it to bring up to date. Rolling up from
		// it works its own state out again from its tasks, and one of them
		// can still be stored as running when the root is recorded as
		// failed, for a task that could not be continued: the root would
		// then be recorded as succeeded.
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
