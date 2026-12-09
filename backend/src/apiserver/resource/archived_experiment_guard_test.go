// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resource

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	apiserverPlugins "github.com/kubeflow/pipelines/backend/src/apiserver/plugins"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	swfclient "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/typed/scheduledworkflow/v1beta1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func requireFailedPreconditionArchivedExperiment(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), "error: %v", err)
	require.Contains(t, err.Error(), "Unarchive the experiment first")
}

// recordingSwfClient applies patches, like Kubernetes, and counts every
// ScheduledWorkflow write so tests can show a rejected request made none.
type recordingSwfClient struct {
	client.SwfClientInterface
	writes *atomic.Int32
}

func (c recordingSwfClient) ScheduledWorkflow(namespace string) swfclient.ScheduledWorkflowInterface {
	return recordingScheduledWorkflowClient{
		generationScheduledWorkflowClient: generationScheduledWorkflowClient{ScheduledWorkflowInterface: c.SwfClientInterface.ScheduledWorkflow(namespace)},
		writes:                            c.writes,
	}
}

type recordingScheduledWorkflowClient struct {
	generationScheduledWorkflowClient
	writes *atomic.Int32
}

func (c recordingScheduledWorkflowClient) Create(ctx context.Context, workflow *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	c.writes.Add(1)
	return c.generationScheduledWorkflowClient.Create(ctx, workflow)
}

func (c recordingScheduledWorkflowClient) Update(ctx context.Context, workflow *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	c.writes.Add(1)
	return c.generationScheduledWorkflowClient.Update(ctx, workflow)
}

func (c recordingScheduledWorkflowClient) Patch(ctx context.Context, name string, patchType types.PatchType, data []byte, subresources ...string) (*swfapi.ScheduledWorkflow, error) {
	c.writes.Add(1)
	return c.generationScheduledWorkflowClient.Patch(ctx, name, patchType, data, subresources...)
}

func recordScheduledWorkflowWrites(manager *ResourceManager) *atomic.Int32 {
	writes := &atomic.Int32{}
	manager.swfClient = recordingSwfClient{SwfClientInterface: manager.swfClient, writes: writes}
	return writes
}

func requireScheduleEnabled(t *testing.T, manager *ResourceManager, job *model.Job, enabled bool) {
	t.Helper()
	stored, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.Equal(t, enabled, stored.Enabled, "stored recurring run")
	live, err := manager.getScheduledWorkflowClient(job.Namespace).Get(context.Background(), job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, enabled, live.Spec.Enabled, "ScheduledWorkflow")
}

func oneTimeRunRequest(experimentID, displayName string) *model.Run {
	return &model.Run{
		DisplayName:  displayName,
		ExperimentId: experimentID,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
}

func recurringRunRequest(experimentID, displayName string) *model.Job {
	return &model.Job{
		DisplayName:  displayName,
		Enabled:      true,
		ExperimentId: experimentID,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
	}
}

// A scheduled run as the ScheduledWorkflow controller requests it; the
// display name identifies the tick, so a retry repeats it.
func scheduledRunRequest(job *model.Job, displayName string) *model.Run {
	return &model.Run{
		DisplayName:    displayName,
		RecurringRunId: job.UUID,
		ExperimentId:   job.ExperimentId,
		PipelineSpec:   job.PipelineSpec,
	}
}

func TestCreateRun_RejectsArchivedExperiment(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	require.NoError(t, manager.ArchiveExperiment(context.Background(), experiment.UUID))

	_, err := manager.CreateRun(context.Background(), oneTimeRunRequest(experiment.UUID, "run-in-archived-experiment"))

	requireFailedPreconditionArchivedExperiment(t, err)
	require.Zero(t, store.ExecClientFake.GetWorkflowCount())
}

func TestCreateJob_RejectsArchivedExperiment(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	require.NoError(t, manager.ArchiveExperiment(context.Background(), experiment.UUID))
	writes := recordScheduledWorkflowWrites(manager)

	_, err := manager.CreateJob(context.Background(), recurringRunRequest(experiment.UUID, "job-in-archived-experiment"))

	requireFailedPreconditionArchivedExperiment(t, err)
	require.Zero(t, writes.Load(), "no ScheduledWorkflow may be created")
	opts, err := list.NewOptions(&model.Job{}, 10, "", nil)
	require.NoError(t, err)
	jobs, _, _, err := manager.ListJobs(&model.FilterContext{}, opts)
	require.NoError(t, err)
	require.Empty(t, jobs)
}

func TestEnableJob_RejectsArchivedExperiment(t *testing.T) {
	for _, multiUser := range []bool{false, true} {
		t.Run(map[bool]string{false: "single-user", true: "multi-user"}[multiUser], func(t *testing.T) {
			store, manager, job := initWithJob(t)
			defer store.Close()
			writes := recordScheduledWorkflowWrites(manager)
			// Archiving the experiment disables its recurring runs.
			require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))
			requireScheduleEnabled(t, manager, job, false)
			setMultiUserMode(t, multiUser)
			writes.Store(0)

			err := manager.ChangeJobMode(context.Background(), job.UUID, true)

			requireFailedPreconditionArchivedExperiment(t, err)
			require.Zero(t, writes.Load(), "the ScheduledWorkflow must not be changed")
			requireScheduleEnabled(t, manager, job, false)
		})
	}
}

func TestDisableJob_AllowedInArchivedExperiment(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	writes := recordScheduledWorkflowWrites(manager)
	require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))
	writes.Store(0)

	require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, false))
	require.NotZero(t, writes.Load(), "disabling must still reach the ScheduledWorkflow")
	requireScheduleEnabled(t, manager, job, false)
}

func TestCreateRun_ScheduledRetryInArchivedExperimentReturnsExistingRun(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	manager.execClient = &retryWorkflowExecClient{workflowClient: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution("ns1")}}
	first, err := manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))
	require.NoError(t, err)
	require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))

	retried, err := manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))

	require.NoError(t, err)
	require.Equal(t, first.UUID, retried.UUID)
	require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
}

// lostResponseWorkflowClient creates the first workflow but loses the response,
// so the run is not persisted until the persistence agent reports it.
type lostResponseWorkflowClient struct {
	util.ExecutionInterface
	calls atomic.Int32
}

func (c *lostResponseWorkflowClient) Create(ctx context.Context, execution util.ExecutionSpec, options metav1.CreateOptions) (util.ExecutionSpec, error) {
	created, err := c.ExecutionInterface.Create(ctx, execution, options)
	if c.calls.Add(1) == 1 && err == nil {
		return nil, errors.New("workflow creation response was lost")
	}
	return created, err
}

func TestCreateRun_ScheduledRetryInArchivedExperimentReusesUnpersistedWorkflow(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	manager.execClient = &retryWorkflowExecClient{workflowClient: &lostResponseWorkflowClient{
		ExecutionInterface: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution("ns1")},
	}}
	_, err := manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))
	require.ErrorContains(t, err, "workflow creation response was lost")
	require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))

	_, err = manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))

	// The retry reaches the existing workflow and waits for its persistence,
	// as it does outside an archived experiment, instead of being rejected.
	require.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "error: %v", err)
	require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
}

func TestCreateRun_RejectsNewScheduledRunInArchivedExperiment(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	manager.execClient = &retryWorkflowExecClient{workflowClient: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution("ns1")}}
	_, err := manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))
	require.NoError(t, err)
	require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))

	_, err = manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-2"))

	requireFailedPreconditionArchivedExperiment(t, err)
	require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount(), "a new tick must not start a workflow")

	require.NoError(t, manager.UnarchiveExperiment(job.ExperimentId))
	_, err = manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-2"))
	require.NoError(t, err)
	require.Equal(t, 2, store.ExecClientFake.GetWorkflowCount())
}

func TestUnarchivedExperimentAllowsNewRunsAndRecurringRuns(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	ctx := context.Background()
	require.NoError(t, manager.ArchiveExperiment(ctx, experiment.UUID))
	require.NoError(t, manager.UnarchiveExperiment(experiment.UUID))

	_, err := manager.CreateRun(ctx, oneTimeRunRequest(experiment.UUID, "run-after-unarchive"))
	require.NoError(t, err)
	_, err = manager.CreateJob(ctx, recurringRunRequest(experiment.UUID, "job-after-unarchive"))
	require.NoError(t, err)
}

func TestEnableJob_AllowedAfterExperimentUnarchived(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()
	recordScheduledWorkflowWrites(manager)
	require.NoError(t, manager.ArchiveExperiment(ctx, job.ExperimentId))
	requireScheduleEnabled(t, manager, job, false)
	require.NoError(t, manager.UnarchiveExperiment(job.ExperimentId))

	require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, true))
	requireScheduleEnabled(t, manager, job, true)
}

func TestCreateRun_RejectsNewScheduledRunWhoseRecurringRunExperimentIsArchived(t *testing.T) {
	for _, name := range []string{"other experiment", "no experiment"} {
		t.Run(name, func(t *testing.T) {
			store, _, job := initWithJob(t)
			defer store.Close()
			store.UpdateUUID(util.NewFakeUUIDGeneratorOrFatal("123e4567-e89b-12d3-a456-426655440099", nil))
			manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
			other, err := manager.CreateExperiment(&model.Experiment{Name: "other", Namespace: "ns1"})
			require.NoError(t, err)
			require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))
			request := scheduledRunRequest(job, "tick-1")
			request.ExperimentId = map[string]string{"other experiment": other.UUID, "no experiment": ""}[name]

			_, err = manager.CreateRun(context.Background(), request)

			requireFailedPreconditionArchivedExperiment(t, err)
			require.Zero(t, store.ExecClientFake.GetWorkflowCount())
		})
	}
}

func TestCreateRun_NewScheduledRunNamedLikeAnotherWorkflowIsRejected(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	dispatcher := &pausedRecurringRunDispatcher{}
	manager.pluginDispatcher = dispatcher
	require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))
	unrelated := util.NewWorkflow(testWorkflow.DeepCopy())
	unrelated.SetExecutionNamespace("ns1")
	unrelated.SetExecutionName(recurringRunExecutionName(util.NewDeterministicUUID(job.UUID + "/tick-1")))
	_, err := store.ExecClientFake.Execution("ns1").Create(context.Background(), unrelated, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))

	requireFailedPreconditionArchivedExperiment(t, err)
	require.Zero(t, dispatcher.calls.Load(), "a rejected request must not reach plugin hooks")
	require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
}

// deletingWorkflowClient deletes a workflow right after the first read finds
// it, as when a user deletes it while a retried tick is being handled.
type deletingWorkflowClient struct {
	util.ExecutionInterface
	deleted atomic.Bool
	creates atomic.Int32
}

func (c *deletingWorkflowClient) Get(ctx context.Context, name string, options metav1.GetOptions) (util.ExecutionSpec, error) {
	execution, err := c.ExecutionInterface.Get(ctx, name, options)
	if err == nil && c.deleted.CompareAndSwap(false, true) {
		if err := c.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			return nil, err
		}
	}
	return execution, err
}

func (c *deletingWorkflowClient) Create(ctx context.Context, execution util.ExecutionSpec, options metav1.CreateOptions) (util.ExecutionSpec, error) {
	c.creates.Add(1)
	return c.ExecutionInterface.Create(ctx, execution, options)
}

func TestCreateRun_ScheduledRetryInArchivedExperimentNeverRecreatesItsWorkflow(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	workflows := &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution("ns1")}
	manager.execClient = &retryWorkflowExecClient{workflowClient: &lostResponseWorkflowClient{ExecutionInterface: workflows}}
	_, err := manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))
	require.ErrorContains(t, err, "workflow creation response was lost")
	require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))
	deleting := &deletingWorkflowClient{ExecutionInterface: workflows}
	manager.execClient = &retryWorkflowExecClient{workflowClient: deleting}

	_, err = manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))

	requireFailedPreconditionArchivedExperiment(t, err)
	require.Zero(t, deleting.creates.Load(), "an archived retry may only reuse its workflow")
	require.Zero(t, store.ExecClientFake.GetWorkflowCount())
}

func multiUserRecurringRun(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Job, context.Context) {
	t.Helper()
	store, manager, experiment := initWithExperiment(t)
	setMultiUserMode(t, true)
	manager.time = fixedRecurringTime{epoch: 200}
	ctx := multiUserContext()
	job, err := manager.CreateJob(ctx, &model.Job{
		DisplayName: "schedule", Namespace: "ns1", ExperimentId: experiment.UUID,
		Enabled: true, MaxConcurrency: 5,
		Trigger: model.Trigger{PeriodicSchedule: model.PeriodicSchedule{
			PeriodicScheduleStartTimeInSec: util.Int64Pointer(100), IntervalSecond: util.Int64Pointer(10),
		}},
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
	})
	require.NoError(t, err)
	return store, manager, job, ctx
}

// triggerScheduledRun follows BaseRunServer.createRun for a controller request.
func triggerScheduledRun(ctx context.Context, manager *ResourceManager, job *model.Job, displayName string) (*model.Run, error) {
	run := &model.Run{DisplayName: displayName, RecurringRunId: job.UUID}
	if err := manager.PrepareRecurringRun(ctx, run); err != nil {
		return nil, err
	}
	replay, err := manager.GetRecurringRunReplay(ctx, run)
	if err != nil || replay != nil {
		return replay, err
	}
	return manager.CreateRun(ctx, run)
}

// In multi-user mode archiving disables the recurring run, and requests from a
// disabled recurring run are refused, retries included (#14363). The error then
// asks to unarchive the experiment, since enabling the recurring run is refused.
func TestMultiUserScheduledRunsOfArchivedRecurringRunAreRefused(t *testing.T) {
	for _, tick := range []string{"tick-1", "tick-2"} {
		t.Run(map[string]string{"tick-1": "retry", "tick-2": "new tick"}[tick], func(t *testing.T) {
			store, manager, job, ctx := multiUserRecurringRun(t)
			defer store.Close()
			manager.execClient = &retryWorkflowExecClient{workflowClient: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution("ns1")}}
			_, err := triggerScheduledRun(ctx, manager, job, "tick-1")
			require.NoError(t, err)
			require.NoError(t, manager.ArchiveExperiment(ctx, job.ExperimentId))
			before, err := store.JobStore().GetRecurringRunState(job.UUID)
			require.NoError(t, err)

			_, err = triggerScheduledRun(ctx, manager, job, tick)

			require.Error(t, err)
			require.Contains(t, err.Error(), "Unarchive the experiment first")
			require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
			after, err := store.JobStore().GetRecurringRunState(job.UUID)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// markExperimentArchivedOnly archives the experiment but leaves its recurring
// runs enabled, as a server without this check or an earlier race leaves them.
func markExperimentArchivedOnly(t *testing.T, store *FakeClientManager, experimentID string) {
	t.Helper()
	_, err := store.DB().Exec(`UPDATE experiments SET StorageState = ? WHERE UUID = ?`, string(model.StorageStateArchived), experimentID)
	require.NoError(t, err)
}

func TestMultiUserNewTickOfEnabledRecurringRunInArchivedExperimentIsNotClaimed(t *testing.T) {
	store, manager, job, ctx := multiUserRecurringRun(t)
	defer store.Close()
	markExperimentArchivedOnly(t, store, job.ExperimentId)

	_, err := triggerScheduledRun(ctx, manager, job, "tick-1")

	requireFailedPreconditionArchivedExperiment(t, err)
	require.Zero(t, store.ExecClientFake.GetWorkflowCount())
	state, err := store.JobStore().GetRecurringRunState(job.UUID)
	require.NoError(t, err)
	require.False(t, state.Pending, "a rejected tick must not be claimed")
	require.Zero(t, state.LastRunIndex)

	require.NoError(t, manager.UnarchiveExperiment(job.ExperimentId))
	_, err = triggerScheduledRun(ctx, manager, job, "tick-1")
	require.NoError(t, err)
}

func TestDisableJob_EnabledRecurringRunInArchivedExperiment(t *testing.T) {
	for _, multiUser := range []bool{false, true} {
		t.Run(map[bool]string{false: "single-user", true: "multi-user"}[multiUser], func(t *testing.T) {
			store, manager, job := initWithJob(t)
			defer store.Close()
			recordScheduledWorkflowWrites(manager)
			markExperimentArchivedOnly(t, store, job.ExperimentId)
			setMultiUserMode(t, multiUser)

			require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, false))

			requireScheduleEnabled(t, manager, job, false)
		})
	}
}

type countingPluginDispatcher struct {
	apiserverPlugins.NoOpDispatcher
	calls *atomic.Int32
}

func (d countingPluginDispatcher) OnBeforeRunCreation(context.Context, *apiserverPlugins.PendingRun, util.ExecutionSpec) error {
	d.calls.Add(1)
	return nil
}

func TestCreateRun_RejectedRunDoesNotCallPlugins(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	calls := &atomic.Int32{}
	manager.pluginDispatcher = countingPluginDispatcher{calls: calls}
	require.NoError(t, manager.ArchiveExperiment(context.Background(), experiment.UUID))

	_, err := manager.CreateRun(context.Background(), oneTimeRunRequest(experiment.UUID, "run"))

	requireFailedPreconditionArchivedExperiment(t, err)
	require.Zero(t, calls.Load())
}

// unreadableWorkflowClient fails every workflow read once enabled, as during
// an API server outage, while creation still works.
type unreadableWorkflowClient struct {
	util.ExecutionInterface
	fail atomic.Bool
}

func (c *unreadableWorkflowClient) Get(ctx context.Context, name string, options metav1.GetOptions) (util.ExecutionSpec, error) {
	if c.fail.Load() {
		return nil, apierrors.NewInternalError(errors.New("request timed out"))
	}
	return c.ExecutionInterface.Get(ctx, name, options)
}

func TestCreateRun_NewScheduledRunRejectedWhenWorkflowLookupFails(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	workflows := &unreadableWorkflowClient{ExecutionInterface: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution("ns1")}}
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflows}
	_, err := manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))
	require.NoError(t, err)
	require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))
	workflows.fail.Store(true)

	_, err = manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-2"))

	require.True(t, util.IsUserErrorCodeMatch(err, codes.Internal), "error: %v", err)
	require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
}

// namespacedExecClient keeps a separate workflow client per namespace, so a
// workflow is found only in the namespace it was created in.
type namespacedExecClient struct {
	retryWorkflowExecClient
	store   *FakeClientManager
	clients map[string]util.ExecutionInterface
}

func (c *namespacedExecClient) Execution(namespace string) util.ExecutionInterface {
	if c.clients[namespace] == nil {
		c.clients[namespace] = &lostResponseWorkflowClient{ExecutionInterface: &uniqueRecurringWorkflowClient{ExecutionInterface: c.store.ExecClientFake.Execution(namespace)}}
	}
	return c.clients[namespace]
}

func TestCreateRun_ScheduledRetryLooksUpItsWorkflowInItsNamespace(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	manager.execClient = &namespacedExecClient{store: store, clients: map[string]util.ExecutionInterface{}}
	_, err := manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))
	require.ErrorContains(t, err, "workflow creation response was lost")
	require.NoError(t, manager.ArchiveExperiment(context.Background(), job.ExperimentId))

	_, err = manager.CreateRun(context.Background(), scheduledRunRequest(job, "tick-1"))

	require.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "error: %v", err)
	require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
}

func TestEnableJob_AllowedAfterExperimentDeleted(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, false))
	require.NoError(t, manager.DeleteExperiment(job.ExperimentId))

	require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, true))
}
