// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

package resource

import (
	"context"
	"testing"
	"time"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	scheduleutil "github.com/kubeflow/pipelines/backend/src/crd/controller/scheduledworkflow/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type retryCreationClient struct {
	util.ExecutionClient
	clock       *fixedRecurringTime
	reportDelay int64
}

func (client retryCreationClient) Execution(namespace string) util.ExecutionInterface {
	return retryCreationWorkflow{client.ExecutionClient.Execution(namespace), client.clock, client.reportDelay}
}

type retryCreationWorkflow struct {
	util.ExecutionInterface
	clock       *fixedRecurringTime
	reportDelay int64
}

func (client retryCreationWorkflow) Create(ctx context.Context, execution util.ExecutionSpec, options metav1.CreateOptions) (util.ExecutionSpec, error) {
	// Kubernetes replaces creationTimestamp when recreating a deleted Workflow.
	execution.ExecutionObjectMeta().CreationTimestamp = metav1.NewTime(client.clock.Now())
	created, err := client.ExecutionInterface.Create(ctx, execution, options)
	client.clock.epoch += client.reportDelay
	return created, err
}

func TestAdoptionAfterRetryRecreatesLegacyWorkflow(t *testing.T) {
	for _, test := range []struct {
		name           string
		retainWorkflow bool
		disabled       bool
		reportDelay    int64
		mutate         func(*model.Run, *util.Workflow)
		storedHistory  string
		wantError      string
	}{
		{name: "cleaned-up workflow"},
		{name: "retained workflow", retainWorkflow: true},
		{name: "running recorded after creation", reportDelay: 1},
		{name: "disabled schedule", retainWorkflow: true, disabled: true, reportDelay: 1},
		{name: "pending retry claim", mutate: func(run *model.Run, _ *util.Workflow) {
			run.StateHistory = append([]*model.RuntimeStatus{run.StateHistory[0], {UpdateTimeInSec: 190, State: model.RuntimeStatePending}}, run.StateHistory[1:]...)
		}},
		{name: "unexplained timestamp", mutate: func(_ *model.Run, workflow *util.Workflow) {
			workflow.CreationTimestamp = metav1.NewTime(time.Unix(210, 0))
		}, wantError: "persisted recovery index or creation time differs"},
		{name: "namespace conflict", mutate: func(_ *model.Run, workflow *util.Workflow) {
			workflow.Namespace = "another-namespace"
		}, wantError: "persisted execution identity differs"},
		{name: "owner conflict", mutate: func(_ *model.Run, workflow *util.Workflow) {
			workflow.OwnerReferences[0].UID = "another-schedule"
		}, wantError: "persisted execution identity differs"},
		{name: "run identity conflict", mutate: func(_ *model.Run, workflow *util.Workflow) {
			workflow.Labels[util.LabelKeyWorkflowRunId] = "another-run"
		}, wantError: "persisted execution identity differs"},
		{name: "index conflict", mutate: func(_ *model.Run, workflow *util.Workflow) {
			workflow.Labels[util.LabelKeyWorkflowIndex] = "3"
		}, wantError: "persisted recovery index or creation time differs"},
		{name: "scheduled epoch conflict", mutate: func(_ *model.Run, workflow *util.Workflow) {
			workflow.Labels[util.LabelKeyWorkflowEpoch] = "101"
		}, wantError: "persisted execution time differs"},
		{name: "missing retry history", mutate: func(run *model.Run, _ *util.Workflow) {
			run.StateHistory = nil
		}, wantError: "persisted recovery index or creation time differs"},
		{name: "null transition", mutate: func(run *model.Run, _ *util.Workflow) {
			run.StateHistory = append([]*model.RuntimeStatus{nil}, run.StateHistory...)
		}, wantError: "persisted recovery index or creation time differs"},
		{name: "unordered transitions", mutate: func(run *model.Run, _ *util.Workflow) {
			run.StateHistory[0].UpdateTimeInSec = 210
		}, wantError: "persisted recovery index or creation time differs"},
		{name: "future transition", mutate: func(run *model.Run, _ *util.Workflow) {
			run.StateHistory[len(run.StateHistory)-1].UpdateTimeInSec = 230
		}, wantError: "persisted recovery index or creation time differs"},
		{name: "creation before original run", mutate: func(_ *model.Run, workflow *util.Workflow) {
			workflow.CreationTimestamp = metav1.NewTime(time.Unix(99, 0))
		}, wantError: "persisted recovery index or creation time differs"},
		{name: "future creation", mutate: func(_ *model.Run, workflow *util.Workflow) {
			workflow.CreationTimestamp = metav1.NewTime(time.Unix(230, 0))
		}, wantError: "persisted recovery index or creation time differs"},
		{name: "malformed retry history", storedHistory: "[", wantError: "persisted recovery index or creation time differs"},
		{name: "null retry history", storedHistory: "null", wantError: "persisted recovery index or creation time differs"},
	} {
		t.Run(test.name, func(t *testing.T) {
			initEnvVars()
			previousMode := viper.Get(common.MultiUserMode)
			viper.Set(common.MultiUserMode, false)
			t.Cleanup(func() { viper.Set(common.MultiUserMode, previousMode) })
			clock := &fixedRecurringTime{epoch: 90}
			clients := NewFakeClientManagerOrFatal(clock)
			t.Cleanup(func() { require.NoError(t, clients.Close()) })
			manager := NewResourceManager(clients, &ResourceManagerOptions{CollectMetrics: false})
			ctx := context.Background()
			experiment, err := manager.CreateExperiment(&model.Experiment{Name: "retry-adoption", Namespace: "ns1"})
			require.NoError(t, err)
			job, err := manager.CreateJob(ctx, &model.Job{
				DisplayName: "legacy-retry", Enabled: true, ExperimentId: experiment.UUID,
				NoCatchup: true, MaxConcurrency: 1,
				Trigger:      model.Trigger{PeriodicSchedule: model.PeriodicSchedule{IntervalSecond: util.Int64Pointer(60)}},
				PipelineSpec: model.PipelineSpec{WorkflowSpecManifest: model.LargeText(testWorkflowWithoutStatus().ToStringForStore())},
			})
			require.NoError(t, err)
			schedule, err := clients.SwfClient().ScheduledWorkflow(job.Namespace).Get(ctx, job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			schedule.Status.Trigger.LastIndex = util.Int64Pointer(1)
			execution, err := scheduleutil.NewScheduledWorkflow(schedule).NewWorkflow(100, 100)
			require.NoError(t, err)
			workflow := execution.(*util.Workflow)
			workflow.Namespace = job.Namespace
			workflow.CreationTimestamp = metav1.NewTime(time.Unix(100, 0))
			workflow.Status.Phase = workflowapi.WorkflowFailed
			workflow.Status.FinishedAt = metav1.NewTime(time.Unix(110, 0))
			clock.epoch = 110
			syncWorkflowReportWithFakeCluster(t, clients, workflow)
			_, err = manager.ReportWorkflowResource(ctx, workflow)
			require.NoError(t, err)
			runIdentifier := workflow.Labels[util.LabelKeyWorkflowRunId]
			original, err := manager.GetRun(runIdentifier)
			require.NoError(t, err)
			require.EqualValues(t, 100, original.CreatedAtInSec)
			originalWorkflowUID := workflow.UID
			schedule.Status.Trigger.LastIndex = util.Int64Pointer(2)
			lastTriggered := metav1.NewTime(time.Unix(100, 0))
			schedule.Status.Trigger.LastTriggeredTime = &lastTriggered
			_, err = clients.SwfClient().ScheduledWorkflow(job.Namespace).Update(ctx, schedule)
			require.NoError(t, err)

			require.NoError(t, clients.ExecClient().Execution(job.Namespace).Delete(ctx, workflow.Name, metav1.DeleteOptions{}))
			clock.epoch = 200
			manager.execClient = retryCreationClient{clients.ExecClient(), clock, test.reportDelay}
			require.NoError(t, manager.RetryRun(ctx, runIdentifier))
			manager.execClient = clients.ExecClient()
			recreated, err := clients.ExecClient().Execution(job.Namespace).Get(ctx, workflow.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotEqual(t, originalWorkflowUID, recreated.ExecutionObjectMeta().UID)
			require.EqualValues(t, 200, recreated.ExecutionObjectMeta().CreationTimestamp.Unix())
			completed := util.NewWorkflow(recreated.(*util.Workflow).DeepCopy())
			completed.Status.Phase = workflowapi.WorkflowSucceeded
			completed.Status.FinishedAt = metav1.NewTime(time.Unix(220, 0))
			clock.epoch = 220
			syncWorkflowReportWithFakeCluster(t, clients, completed)
			_, err = manager.ReportWorkflowResource(ctx, completed)
			require.NoError(t, err)
			beforeAdoption, err := manager.GetRun(runIdentifier)
			require.NoError(t, err)
			require.Equal(t, model.RuntimeStateSucceeded, beforeAdoption.State)
			require.EqualValues(t, 100, beforeAdoption.CreatedAtInSec)
			require.Equal(t, []*model.RuntimeStatus{
				{UpdateTimeInSec: 110, State: model.RuntimeStateFailed},
				{UpdateTimeInSec: 200 + test.reportDelay, State: model.RuntimeStateRunning},
				{UpdateTimeInSec: 220, State: model.RuntimeStateSucceeded},
			}, beforeAdoption.StateHistory)
			if !test.retainWorkflow {
				require.NoError(t, clients.ExecClient().Execution(job.Namespace).Delete(ctx, workflow.Name, metav1.DeleteOptions{}))
			}
			if test.disabled {
				require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, false))
			}
			if test.mutate != nil {
				test.mutate(beforeAdoption, completed)
				beforeAdoption.WorkflowRuntimeManifest = model.LargeText(completed.ToStringForStore())
				require.NoError(t, clients.RunStore().UpdateRun(beforeAdoption))
			}

			// A pre-2.18 job has no API-owned scheduling state or adoption receipt.
			database, err := clients.TransferDB()
			require.NoError(t, err)
			if test.storedHistory != "" {
				result := database.Table("run_details").Where(map[string]any{"UUID": runIdentifier}).UpdateColumn("StateHistory", test.storedHistory)
				require.NoError(t, result.Error)
				require.EqualValues(t, 1, result.RowsAffected)
			}
			require.NoError(t, database.Delete(&model.RecurringRunState{}, &model.RecurringRunState{JobUUID: job.UUID}).Error)
			require.NoError(t, database.Delete(&model.RecurringRunAdoption{}, &model.RecurringRunAdoption{ID: "legacy-2.18:" + job.UUID}).Error)
			viper.Set(common.MultiUserMode, true)
			err = manager.AdoptLegacyRecurringRun(ctx, job.UUID)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.Error(t, manager.RequireRecurringRunAdoptionReady(ctx, job.UUID))
				return
			}
			require.NoError(t, err)
			require.NoError(t, manager.RequireRecurringRunAdoptionReady(ctx, job.UUID))
			state, err := clients.JobStore().GetRecurringRunState(job.UUID)
			require.NoError(t, err)
			require.EqualValues(t, 2, state.LastRunIndex)
			require.EqualValues(t, 100, state.LastScheduledAtInSec)
			require.EqualValues(t, 100, state.LastCreatedAtInSec)
			require.Equal(t, runIdentifier, state.LastRunUUID)
			require.False(t, state.Pending)
			afterAdoption, err := manager.GetRun(runIdentifier)
			require.NoError(t, err)
			require.Equal(t, beforeAdoption, afterAdoption)
			workflowCount := clients.ExecClientFake.GetWorkflowCount()
			require.NoError(t, manager.AdoptLegacyRecurringRun(ctx, job.UUID))
			require.Equal(t, workflowCount, clients.ExecClientFake.GetWorkflowCount())
			adoptedSchedule, err := clients.SwfClient().ScheduledWorkflow(job.Namespace).Get(ctx, job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, !test.disabled, adoptedSchedule.Spec.Enabled)
			require.True(t, *adoptedSchedule.Spec.NoCatchup)
			require.EqualValues(t, 1, *adoptedSchedule.Spec.MaxConcurrency)
			require.EqualValues(t, 2, *adoptedSchedule.Status.Trigger.LastIndex)
			require.EqualValues(t, 100, adoptedSchedule.Status.Trigger.LastTriggeredTime.Unix())
			next := &model.Run{DisplayName: scheduleutil.NewScheduledWorkflow(adoptedSchedule).NextResourceName(), RecurringRunId: job.UUID}
			err = manager.PrepareRecurringRun(multiUserContext(), next)
			if test.disabled {
				require.ErrorContains(t, err, "disabled")
				require.Equal(t, workflowCount, clients.ExecClientFake.GetWorkflowCount())
				return
			}
			require.NoError(t, err)
			created, err := manager.CreateRun(multiUserContext(), next)
			require.NoError(t, err)
			require.NotEqual(t, runIdentifier, created.UUID)
			require.EqualValues(t, 220, created.ScheduledAtInSec)
			require.Equal(t, workflowCount+1, clients.ExecClientFake.GetWorkflowCount())
			state, err = clients.JobStore().GetRecurringRunState(job.UUID)
			require.NoError(t, err)
			require.EqualValues(t, 3, state.LastRunIndex)
		})
	}
}
