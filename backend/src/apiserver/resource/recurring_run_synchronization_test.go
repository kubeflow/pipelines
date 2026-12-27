// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0

package resource

import (
	"context"
	"fmt"
	"testing"
	"time"

	swfclient "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/typed/scheduledworkflow/v1beta1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"

	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func onlineAdoptionManager(t *testing.T) (*ResourceManager, *FakeClientManager) {
	t.Helper()
	initEnvVars()
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients := NewFakeClientManagerOrFatal(util.NewFakeTime(time.Unix(100, 0)))
	t.Cleanup(func() { require.NoError(t, clients.Close()) })
	return NewResourceManager(clients, &ResourceManagerOptions{CollectMetrics: false}), clients
}
func onlineLegacyJob(t *testing.T, clients *FakeClientManager, enabled bool) *model.Job {
	t.Helper()
	return onlineNamedLegacyJob(t, clients, enabled, "adopted")
}

func onlineNamedLegacyJob(t *testing.T, clients *FakeClientManager, enabled bool, name string) *model.Job {
	t.Helper()
	swf, err := clients.SwfClient().ScheduledWorkflow("ns1").Create(context.Background(), &swfapi.ScheduledWorkflow{ObjectMeta: metav1.ObjectMeta{GenerateName: name}, Spec: swfapi.ScheduledWorkflowSpec{Enabled: enabled, ServiceAccount: "untrusted"}})
	require.NoError(t, err)
	swf.UID = types.UID(name)
	swf.Status.Trigger.LastIndex = util.Int64Pointer(0)
	last := metav1.NewTime(time.Unix(90, 0))
	swf.Status.Trigger.LastTriggeredTime = &last
	job, err := clients.JobStore().CreateJob(&model.Job{UUID: string(swf.UID), K8SName: swf.Name, Namespace: swf.Namespace, Enabled: enabled, ServiceAccount: "stored", MaxConcurrency: 1, Trigger: model.Trigger{PeriodicSchedule: model.PeriodicSchedule{IntervalSecond: util.Int64Pointer(10)}}})
	require.NoError(t, err)
	return job
}

type adoptionInterruptedCR struct {
	swfclient.ScheduledWorkflowInterface
	failUpdate bool
}

func (c *adoptionInterruptedCR) ScheduledWorkflow(string) swfclient.ScheduledWorkflowInterface {
	return c
}

func (c *adoptionInterruptedCR) Update(ctx context.Context, swf *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	if c.failUpdate {
		return nil, fmt.Errorf("interrupted Kubernetes update")
	}
	return c.ScheduledWorkflowInterface.Update(ctx, swf)
}

func (c *adoptionInterruptedCR) UpdateStatus(ctx context.Context, swf *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	if c.failUpdate {
		return nil, fmt.Errorf("interrupted Kubernetes status update")
	}
	return c.ScheduledWorkflowInterface.UpdateStatus(ctx, swf)
}

func TestAdoptionReadinessCancelsBlockedStateRead(t *testing.T) {
	manager, clients := onlineAdoptionManager(t)
	db := clients.DB()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waitCount := db.Stats().WaitCount
	done := make(chan error, 1)
	go func() { done <- manager.RequireRecurringRunAdoptionReady(ctx, "waiting") }()
	require.Eventually(t, func() bool { return db.Stats().WaitCount > waitCount }, 5*time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.True(t, util.IsUserErrorCodeMatch(err, codes.Canceled), "unexpected readiness error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("readiness still waiting for a database connection after cancellation")
	}
}

func TestOnlineModeFailureRemainsDurablyPending(t *testing.T) {
	manager, clients := onlineAdoptionManager(t)
	job := onlineLegacyJob(t, clients, true)
	ctx := context.Background()
	require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))
	manager.swfClient = &adoptionInterruptedCR{ScheduledWorkflowInterface: clients.SwfClient().ScheduledWorkflow("ns1"), failUpdate: true}
	require.ErrorContains(t, manager.ChangeJobMode(ctx, job.UUID, false), "interrupted")
	current, err := clients.JobStore().GetJob(job.UUID)
	require.NoError(t, err)
	require.False(t, current.Enabled)
	require.ErrorContains(t, manager.RequireRecurringRunAdoptionReady(ctx, job.UUID), "incomplete")
	pending, err := manager.ListPendingRecurringRunSynchronizations(ctx, "", 100)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	manager.swfClient = clients.SwfClient()
	require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))
	require.NoError(t, manager.RequireRecurringRunAdoptionReady(ctx, job.UUID))
	live, err := clients.SwfClient().ScheduledWorkflow("ns1").Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	require.False(t, live.Spec.Enabled)
}

func TestOnlineModeDoesNotAcknowledgePendingTick(t *testing.T) {
	manager, clients := onlineAdoptionManager(t)
	job := onlineLegacyJob(t, clients, true)
	ctx := context.Background()
	require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))
	state, err := clients.JobStore().ClaimRecurringRun(job.UUID, "pending", 0, 100, 100, "")
	require.NoError(t, err)
	require.True(t, state.Pending)
	require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, false))
	live, err := clients.SwfClient().ScheduledWorkflow("ns1").Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	require.EqualValues(t, 0, *live.Status.Trigger.LastIndex)
	require.False(t, live.Spec.Enabled)
	current, err := clients.JobStore().GetRecurringRunState(job.UUID)
	require.NoError(t, err)
	require.Equal(t, state, current)
}

func TestAdoptedHistoricalReplayPreservesIdentityAndDeletion(t *testing.T) {
	manager, clients := onlineAdoptionManager(t)
	job := onlineLegacyJob(t, clients, true)
	db, err := manager.transferDB()
	require.NoError(t, err)
	historical := &model.Run{UUID: "historical-uuid", DisplayName: "compiled-workflow-name", Namespace: job.Namespace, RecurringRunId: job.UUID, RunDetails: model.RunDetails{CreatedAtInSec: 90, ScheduledAtInSec: 80}}
	require.NoError(t, db.Create(historical).Error)
	state := &model.RecurringRunState{JobUUID: job.UUID, RequestKey: "controller-request", LastRunUUID: historical.UUID, LastRunIndex: 3, LastCreatedAtInSec: 90, LastScheduledAtInSec: 80}
	requested := &model.Run{Namespace: job.Namespace, DisplayName: state.RequestKey}
	retained, err := manager.getRetainedRecurringRunTick(requested, job, state)
	require.NoError(t, err)
	require.Equal(t, historical.UUID, retained.replay.UUID)
	require.NoError(t, db.Delete(historical).Error)
	retained, err = manager.getRetainedRecurringRunTick(requested, job, state)
	require.NoError(t, err)
	require.Equal(t, historical.UUID, retained.replay.UUID)
	var count int64
	require.NoError(t, db.Model(&model.Run{}).Where(&model.Run{UUID: historical.UUID}).Count(&count).Error)
	require.Zero(t, count)
}

func TestOnlineModeChangeSupersedesCachedReconciliationFailure(t *testing.T) {
	manager, clients := onlineAdoptionManager(t)
	job := onlineLegacyJob(t, clients, true)
	ctx := context.Background()
	require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))
	a := NewAutomaticRecurringRunSynchronization(manager, func(context.Context) error { return nil })
	manager.options.EnsureRecurringRunModeChanged = a.EnsureAfterModeChange
	manager.swfClient = &adoptionInterruptedCR{ScheduledWorkflowInterface: clients.SwfClient().ScheduledWorkflow("ns1"), failUpdate: true}
	require.ErrorContains(t, manager.ChangeJobMode(ctx, job.UUID, false), "interrupted")
	require.Contains(t, a.retries, job.UUID)
	manager.swfClient = clients.SwfClient()
	require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, true))
	require.NoError(t, manager.RequireRecurringRunAdoptionReady(ctx, job.UUID))
	live, err := clients.SwfClient().ScheduledWorkflow("ns1").Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, live.Spec.Enabled)
	require.NotContains(t, a.retries, job.UUID)
}

func TestOnlineScheduleMutationsWaitForWriterHandoff(t *testing.T) {
	for _, enable := range []bool{false, true} {
		t.Run(fmt.Sprintf("enable=%t", enable), func(t *testing.T) {
			manager, clients := onlineAdoptionManager(t)
			job := onlineLegacyJob(t, clients, !enable)
			ctx := context.Background()
			ready := false
			manager.options.ScheduleWritersReady = func(context.Context) error {
				if !ready {
					return fmt.Errorf("private writer infrastructure detail")
				}
				return nil
			}
			liveBefore, err := clients.SwfClient().ScheduledWorkflow("ns1").Get(ctx, job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			liveBefore = liveBefore.DeepCopy()
			storedBefore, err := clients.JobStore().GetJob(job.UUID)
			require.NoError(t, err)
			db, err := manager.transferDB()
			require.NoError(t, err)
			var statesBefore []model.RecurringRunState
			var receiptsBefore []model.RecurringRunAdoption
			require.NoError(t, db.Find(&statesBefore).Error)
			require.NoError(t, db.Find(&receiptsBefore).Error)
			assertNotApplied := func(err error) {
				t.Helper()
				require.Error(t, err)
				status := util.ToGRPCStatus(err)
				require.Equal(t, codes.Unavailable, status.Code())
				require.Equal(t, err.(*util.UserError).ExternalMessage(), status.Message())
				require.Contains(t, status.Message(), "was not applied")
				require.Contains(t, status.Message(), "handoff")
				require.Contains(t, status.Message(), "after handoff completes")
				require.NotContains(t, status.Message(), "private writer infrastructure detail")
			}
			assertNotApplied(manager.ChangeJobMode(ctx, job.UUID, enable))
			current, err := clients.JobStore().GetJob(job.UUID)
			require.NoError(t, err)
			require.Equal(t, storedBefore, current)
			live, err := clients.SwfClient().ScheduledWorkflow("ns1").Get(ctx, job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, liveBefore, live)
			var states []model.RecurringRunState
			var receipts []model.RecurringRunAdoption
			require.NoError(t, db.Find(&states).Error)
			require.NoError(t, db.Find(&receipts).Error)
			require.Equal(t, statesBefore, states)
			require.Equal(t, receiptsBefore, receipts)
			var before int64
			require.NoError(t, db.Model(&model.Job{}).Count(&before).Error)
			newJob := &model.Job{DisplayName: "new", Namespace: "ns1", Enabled: true, PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{ "text": "world" }`}}}
			_, err = manager.CreateJob(ctx, newJob)
			assertNotApplied(err)
			require.Empty(t, newJob.UUID)
			var after int64
			require.NoError(t, db.Model(&model.Job{}).Count(&after).Error)
			require.Equal(t, before, after)
			require.NoError(t, db.Find(&states).Error)
			require.NoError(t, db.Find(&receipts).Error)
			require.Equal(t, statesBefore, states)
			require.Equal(t, receiptsBefore, receipts)
			_, err = clients.SwfClient().ScheduledWorkflow("ns1").Get(ctx, "job-", metav1.GetOptions{})
			require.Error(t, err)
			ready = true
			require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, enable))
			current, err = clients.JobStore().GetJob(job.UUID)
			require.NoError(t, err)
			require.Equal(t, enable, current.Enabled)
			live, err = clients.SwfClient().ScheduledWorkflow("ns1").Get(ctx, job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, enable, live.Spec.Enabled)
			created, err := manager.CreateJob(ctx, newJob)
			require.NoError(t, err)
			require.NotEmpty(t, created.UUID)
			require.NoError(t, manager.RequireRecurringRunAdoptionReady(ctx, created.UUID))
		})
	}
}

type synchronizationPipelineNames struct {
	t *testing.T
	storage.PipelineStoreInterface
	pipeline    *model.Pipeline
	version     *model.PipelineVersion
	pipelineErr error
	versionErr  error
}

func (p synchronizationPipelineNames) GetPipelineName(ctx context.Context, id string) (string, error) {
	_, ok := ctx.Deadline()
	require.True(p.t, ok, "pipeline name lookup needs the record deadline")
	if p.pipeline == nil {
		return "", p.pipelineErr
	}
	return p.pipeline.Name, p.pipelineErr
}
func (p synchronizationPipelineNames) GetPipelineVersionName(ctx context.Context, id string) (string, error) {
	_, ok := ctx.Deadline()
	require.True(p.t, ok, "version name lookup needs the record deadline")
	if p.version == nil {
		return "", p.versionErr
	}
	return p.version.Name, p.versionErr
}

func TestStartupSynchronizationPreservesPipelineNames(t *testing.T) {
	missing := util.NewResourceNotFoundError("pipeline", "missing")
	for _, tc := range []struct {
		label                     string
		names                     synchronizationPipelineNames
		oldPipelineID             string
		wantPipeline, wantVersion string
	}{
		{"both resolved", synchronizationPipelineNames{pipeline: &model.Pipeline{Name: "pipeline"}, version: &model.PipelineVersion{Name: "version"}}, "p", "pipeline", "version"},
		{"pipeline missing", synchronizationPipelineNames{pipelineErr: missing, version: &model.PipelineVersion{Name: "version"}}, "p", "old pipeline", "version"},
		{"pipeline unavailable", synchronizationPipelineNames{pipelineErr: fmt.Errorf("lookup failed"), version: &model.PipelineVersion{Name: "version"}}, "p", "old pipeline", "version"},
		{"version missing", synchronizationPipelineNames{pipeline: &model.Pipeline{Name: "pipeline"}, versionErr: missing}, "p", "pipeline", "old version"},
		{"different pipeline", synchronizationPipelineNames{pipelineErr: missing, versionErr: missing}, "unrelated", "", "old version"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			manager, clients := onlineAdoptionManager(t)
			job := onlineLegacyJob(t, clients, false)
			db, err := manager.recurringRunAdoptionDB(context.Background())
			require.NoError(t, err)
			require.NoError(t, db.Model(&model.Job{}).Where(&model.Job{UUID: job.UUID}).Updates(map[string]any{"PipelineId": "p", "PipelineVersionId": "v"}).Error)
			wf := clients.SwfClient().ScheduledWorkflow(job.Namespace)
			swf, err := wf.Get(context.Background(), job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			swf.Spec.PipelineId, swf.Spec.PipelineName = tc.oldPipelineID, "old pipeline"
			swf.Spec.PipelineVersionId, swf.Spec.PipelineVersionName = "v", "old version"
			_, err = wf.Update(context.Background(), swf)
			require.NoError(t, err)
			tc.names.t = t
			tc.names.PipelineStoreInterface = manager.pipelineStore
			manager.pipelineStore = tc.names
			_, err = manager.PrepareRecurringRunStartupRepairs(context.Background(), "", 100)
			require.NoError(t, err)
			require.NoError(t, manager.SynchronizeRecurringRun(context.Background(), job.UUID))
			swf, err = wf.Get(context.Background(), job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tc.wantPipeline, swf.Spec.PipelineName)
			require.Equal(t, tc.wantVersion, swf.Spec.PipelineVersionName)
		})
	}
}

type countingStartupClient struct {
	swfclient.ScheduledWorkflowInterface
	reads, writes int
}

func (c *countingStartupClient) ScheduledWorkflow(string) swfclient.ScheduledWorkflowInterface {
	return c
}
func (c *countingStartupClient) Get(ctx context.Context, name string, opts metav1.GetOptions) (*swfapi.ScheduledWorkflow, error) {
	c.reads++
	return c.ScheduledWorkflowInterface.Get(ctx, name, opts)
}
func (c *countingStartupClient) Update(ctx context.Context, workflow *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	c.writes++
	return c.ScheduledWorkflowInterface.Update(ctx, workflow)
}
func (c *countingStartupClient) UpdateStatus(ctx context.Context, workflow *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	c.writes++
	return c.ScheduledWorkflowInterface.UpdateStatus(ctx, workflow)
}

func TestRecurringRunStartupRepairScale(t *testing.T) {
	manager, clients := onlineAdoptionManager(t)
	ctx := context.Background()
	const schedules = 205
	for i := 0; i < schedules; i++ {
		onlineNamedLegacyJob(t, clients, i%2 == 0, fmt.Sprintf("schedule-%04d", i))
	}
	// Bring all fixtures into sync before measuring a routine restart.
	restart := func() {
		worker := NewAutomaticRecurringRunSynchronization(manager, func(context.Context) error { return nil })
		for i := 0; i < 3; i++ {
			require.NoError(t, worker.scan(ctx))
		}
		require.True(t, worker.startupDone)
		require.Empty(t, worker.startupRetries)
		require.Empty(t, worker.retries)
	}
	restart()
	_, err := clients.DB().Exec("CREATE TABLE receipt_changes(ready BOOLEAN)")
	require.NoError(t, err)
	_, err = clients.DB().Exec("CREATE TRIGGER measure_receipts AFTER UPDATE OF Ready ON recurring_run_adoptions BEGIN INSERT INTO receipt_changes VALUES (NEW.Ready); END")
	require.NoError(t, err)
	counter := &countingStartupClient{ScheduledWorkflowInterface: clients.SwfClient().ScheduledWorkflow("ns1")}
	manager.swfClient = counter
	start := time.Now()
	restart()
	elapsed := time.Since(start)
	var writes int
	require.NoError(t, clients.DB().QueryRow("SELECT COUNT(*) FROM receipt_changes").Scan(&writes))
	require.LessOrEqual(t, writes, 2*schedules)
	require.Equal(t, schedules, counter.reads)
	require.Zero(t, counter.writes)
	t.Logf("%d synchronized schedules, 3 pages: %d SQL receipt updates, %d CR reads, %d CR writes, %s excluding ticker waits (SQLite and fake Kubernetes)", schedules, writes, counter.reads, counter.writes, elapsed)
}

type statusSubresourceCountingClient struct {
	swfclient.ScheduledWorkflowInterface
	updates       int
	statusUpdates int
}

func (c *statusSubresourceCountingClient) ScheduledWorkflow(string) swfclient.ScheduledWorkflowInterface {
	return c
}

func (c *statusSubresourceCountingClient) Update(ctx context.Context, workflow *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	c.updates++
	return c.ScheduledWorkflowInterface.Update(ctx, workflow)
}

func (c *statusSubresourceCountingClient) UpdateStatus(ctx context.Context, workflow *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	c.statusUpdates++
	return c.ScheduledWorkflowInterface.UpdateStatus(ctx, workflow)
}

func TestSynchronizeRecurringRun_UpdatesStatusViaSubresource(t *testing.T) {
	t.Run("status only uses UpdateStatus without main Update", func(t *testing.T) {
		manager, clients := onlineAdoptionManager(t)
		job := onlineLegacyJob(t, clients, true)
		ctx := context.Background()
		_, err := manager.PrepareRecurringRunStartupRepairs(ctx, "", 100)
		require.NoError(t, err)
		require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))

		// Reset CR status trigger while keeping Spec canonical, and mark receipt pending.
		wf := clients.SwfClient().ScheduledWorkflow(job.Namespace)
		cr, err := wf.Get(ctx, job.K8SName, metav1.GetOptions{})
		require.NoError(t, err)
		cr = cr.DeepCopy()
		cr.Status.Trigger.LastIndex = util.Int64Pointer(0)
		cr.Status.Trigger.LastTriggeredTime = nil
		_, err = wf.UpdateStatus(ctx, cr)
		require.NoError(t, err)

		db, err := manager.recurringRunAdoptionDB(ctx)
		require.NoError(t, err)
		require.NoError(t, db.Exec(`UPDATE recurring_run_states SET LastRunIndex = 4, LastScheduledAtInSec = 150 WHERE JobUUID = ?`, job.UUID).Error)
		_, err = manager.PrepareRecurringRunStartupRepairs(ctx, "", 100)
		require.NoError(t, err)

		counter := &statusSubresourceCountingClient{ScheduledWorkflowInterface: wf}
		manager.swfClient = counter
		require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))
		require.Zero(t, counter.updates)
		require.Equal(t, 1, counter.statusUpdates)

		updated, err := wf.Get(ctx, job.K8SName, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, updated.Status.Trigger.LastIndex)
		require.EqualValues(t, 4, *updated.Status.Trigger.LastIndex)
		require.NotNil(t, updated.Status.Trigger.LastTriggeredTime)
		require.EqualValues(t, 150, updated.Status.Trigger.LastTriggeredTime.Unix())
	})

	t.Run("spec and status change performs Update followed by UpdateStatus", func(t *testing.T) {
		manager, clients := onlineAdoptionManager(t)
		job := onlineLegacyJob(t, clients, true)
		ctx := context.Background()
		require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))

		wf := clients.SwfClient().ScheduledWorkflow(job.Namespace)
		cr, err := wf.Get(ctx, job.K8SName, metav1.GetOptions{})
		require.NoError(t, err)
		cr = cr.DeepCopy()
		cr.Spec.ServiceAccount = "stale-sa"
		_, err = wf.Update(ctx, cr)
		require.NoError(t, err)
		cr.Status.Trigger.LastIndex = util.Int64Pointer(0)
		cr.Status.Trigger.LastTriggeredTime = nil
		_, err = wf.UpdateStatus(ctx, cr)
		require.NoError(t, err)

		db, err := manager.recurringRunAdoptionDB(ctx)
		require.NoError(t, err)
		require.NoError(t, db.Exec(`UPDATE recurring_run_states SET LastRunIndex = 7, LastScheduledAtInSec = 220 WHERE JobUUID = ?`, job.UUID).Error)
		_, err = manager.PrepareRecurringRunStartupRepairs(ctx, "", 100)
		require.NoError(t, err)

		counter := &statusSubresourceCountingClient{ScheduledWorkflowInterface: wf}
		manager.swfClient = counter
		require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))
		require.Equal(t, 1, counter.updates)
		require.Equal(t, 1, counter.statusUpdates)

		updated, err := wf.Get(ctx, job.K8SName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, job.ServiceAccount, updated.Spec.ServiceAccount)
		require.NotNil(t, updated.Status.Trigger.LastIndex)
		require.EqualValues(t, 7, *updated.Status.Trigger.LastIndex)
		require.NotNil(t, updated.Status.Trigger.LastTriggeredTime)
		require.EqualValues(t, 220, updated.Status.Trigger.LastTriggeredTime.Unix())
	})
}
