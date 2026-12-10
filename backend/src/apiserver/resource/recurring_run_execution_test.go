// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	apiserverPlugins "github.com/kubeflow/pipelines/backend/src/apiserver/plugins"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The shared fake overwrites fixed names. Match Kubernetes' atomic name
// uniqueness here so a second submission cannot silently replace a workflow.
type uniqueRecurringWorkflowClient struct {
	util.ExecutionInterface
	mu sync.Mutex
}

func (c *uniqueRecurringWorkflowClient) Create(ctx context.Context, execution util.ExecutionSpec, options metav1.CreateOptions) (util.ExecutionSpec, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if execution.ExecutionName() != "" {
		_, err := c.Get(ctx, execution.ExecutionName(), metav1.GetOptions{})
		if err == nil {
			return nil, apierrors.NewAlreadyExists(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, execution.ExecutionName())
		}
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	return c.ExecutionInterface.Create(ctx, execution, options)
}

func recurringExecutionFixture(run *model.Run) *util.Workflow {
	workflow := util.NewWorkflow(testWorkflow.DeepCopy())
	workflow.SetExecutionNamespace("ns1")
	workflow.SetLabels(util.LabelKeyWorkflowRunId, run.UUID)
	workflow.SetAnnotations(util.AnnotationKeyRunName, run.DisplayName)
	workflow.SetOwnerReferences(&swfapi.ScheduledWorkflow{ObjectMeta: metav1.ObjectMeta{
		Name: "schedule", UID: "schedule-uid",
	}})
	return workflow
}

func TestCreateRunExecutionReusesRecurringWorkflow(t *testing.T) {
	store, manager, _ := initWithExperiment(t)
	defer store.Close()
	manager.execClient = &retryWorkflowExecClient{workflowClient: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution("ns1")}}
	run := &model.Run{UUID: "tick-uuid", DisplayName: "tick", RecurringRunId: "schedule-uid"}
	ctx := context.Background()
	first, created, err := manager.createRunExecution(ctx, run, recurringExecutionFixture(run))
	require.NoError(t, err)
	require.True(t, created)
	second, created, err := manager.createRunExecution(ctx, run, recurringExecutionFixture(run))
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.ExecutionUID(), second.ExecutionUID())
	require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())

	run.UUID = "next-tick-uuid"
	run.DisplayName = "next-tick"
	next, created, err := manager.createRunExecution(ctx, run, recurringExecutionFixture(run))
	require.NoError(t, err)
	require.True(t, created)
	require.NotEqual(t, first.ExecutionName(), next.ExecutionName())
	require.Equal(t, 2, store.ExecClientFake.GetWorkflowCount())
}

func TestCreateRunExecutionPreservesOrdinaryWorkflowNames(t *testing.T) {
	store, manager, _ := initWithExperiment(t)
	defer store.Close()
	run := &model.Run{UUID: "ordinary-run"}
	workflow := recurringExecutionFixture(run)
	workflow.Name = ""
	workflow.GenerateName = "ordinary-"
	created, newExecution, err := manager.createRunExecution(context.Background(), run, workflow)
	require.NoError(t, err)
	require.True(t, newExecution)
	require.Equal(t, "ordinary-0", created.ExecutionName())
}

func TestCreateRunExecutionRejectsConflictingWorkflow(t *testing.T) {
	for name, mutate := range map[string]func(*util.Workflow){
		"name":          func(w *util.Workflow) { w.Name = "another-workflow" },
		"namespace":     func(w *util.Workflow) { w.Namespace = "another-namespace" },
		"missing UID":   func(w *util.Workflow) { w.UID = "" },
		"account":       func(w *util.Workflow) { w.Spec.ServiceAccountName = "another-account" },
		"run ID":        func(w *util.Workflow) { w.Labels[util.LabelKeyWorkflowRunId] = "another-run" },
		"run name":      func(w *util.Workflow) { w.Annotations[util.AnnotationKeyRunName] = "another-tick" },
		"owner UID":     func(w *util.Workflow) { w.OwnerReferences[0].UID = "another-schedule-uid" },
		"owner name":    func(w *util.Workflow) { w.OwnerReferences[0].Name = "another-schedule" },
		"owner kind":    func(w *util.Workflow) { w.OwnerReferences[0].Kind = "Pod" },
		"owner version": func(w *util.Workflow) { w.OwnerReferences[0].APIVersion = "v1" },
	} {
		t.Run(name, func(t *testing.T) {
			store, manager, _ := initWithExperiment(t)
			defer store.Close()
			manager.execClient = &retryWorkflowExecClient{workflowClient: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution("ns1")}}
			run := &model.Run{UUID: "tick-uuid", DisplayName: "tick", RecurringRunId: "schedule-uid"}
			first := recurringExecutionFixture(run)
			_, _, err := manager.createRunExecution(context.Background(), run, first)
			require.NoError(t, err)
			mutate(first)
			_, created, err := manager.createRunExecution(context.Background(), run, recurringExecutionFixture(run))
			require.ErrorContains(t, err, "existing workflow identity does not match")
			require.False(t, created)
			require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
		})
	}
}

type existingRecurringWorkflowUnreadableClient struct {
	util.ExecutionInterface
}

func (c *existingRecurringWorkflowUnreadableClient) Create(_ context.Context, execution util.ExecutionSpec, _ metav1.CreateOptions) (util.ExecutionSpec, error) {
	return nil, apierrors.NewAlreadyExists(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, execution.ExecutionName())
}

func (c *existingRecurringWorkflowUnreadableClient) Get(_ context.Context, name string, _ metav1.GetOptions) (util.ExecutionSpec, error) {
	return nil, apierrors.NewForbidden(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, name, errors.New("denied"))
}

func TestCreateRunExecutionExistingWorkflowReadFailureIsNotARejection(t *testing.T) {
	store, manager, _ := initWithExperiment(t)
	defer store.Close()
	manager.execClient = &retryWorkflowExecClient{workflowClient: &existingRecurringWorkflowUnreadableClient{ExecutionInterface: store.ExecClientFake.Execution("ns1")}}
	run := &model.Run{UUID: "tick-uuid", DisplayName: "tick", RecurringRunId: "schedule-uid"}
	_, created, err := manager.createRunExecution(context.Background(), run, recurringExecutionFixture(run))
	require.Error(t, err)
	require.False(t, created)
	require.False(t, isConfirmedCreateRejection(err), "a Workflow with this name exists, so its plugin parents must stay open")
}

func TestCreateRunRecurringTicksReplaceFixedWorkflowName(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	manager.execClient = &retryWorkflowExecClient{workflowClient: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution(job.Namespace)}}
	var names []string
	for _, displayName := range []string{"first-tick", "second-tick"} {
		run, err := manager.CreateRun(context.Background(), &model.Run{
			DisplayName: displayName, RecurringRunId: job.UUID, ExperimentId: job.ExperimentId, PipelineSpec: job.PipelineSpec,
		})
		require.NoError(t, err)
		names = append(names, run.K8SName)
	}
	require.NotEqual(t, names[0], names[1])
	require.Equal(t, 2, store.ExecClientFake.GetWorkflowCount())
}

type fixedRecurringTime struct{ epoch int64 }

func (c fixedRecurringTime) Now() time.Time { return time.Unix(c.epoch, 0) }

type pausedRecurringRunDispatcher struct {
	apiserverPlugins.NoOpDispatcher
	calls           atomic.Int32
	endCalls        atomic.Int32
	outputs         bool
	onlyFirstOutput bool
	firstHook       chan struct{}
	resumeFirst     chan struct{}
}

func (d *pausedRecurringRunDispatcher) PluginsRegistered() bool { return d.outputs }

func (d *pausedRecurringRunDispatcher) OnBeforeRunCreation(_ context.Context, run *apiserverPlugins.PendingRun, execution util.ExecutionSpec) error {
	call := d.calls.Add(1)
	if d.outputs && (!d.onlyFirstOutput || call == 1) {
		output := fmt.Sprintf(`{"test":{"entries":{"id":{"value":"parent-%d"}}}}`, call)
		run.PluginsOutput = &output
		execution.SetAnnotations("test/plugin-parent", fmt.Sprintf("parent-%d", call))
	}
	if call == 1 && d.firstHook != nil {
		close(d.firstHook)
		<-d.resumeFirst
	}
	return nil
}

func (d *pausedRecurringRunDispatcher) OnRunEnd(context.Context, *apiserverPlugins.PersistedRun) bool {
	d.endCalls.Add(1)
	return true
}

func TestCreateRunConcurrentAuthorizedTickCreatesOneWorkflow(t *testing.T) {
	for _, test := range []struct {
		name    string
		version string
		plugins bool
	}{
		{name: "v2", version: "v2"},
		{name: "v2 with plugin output", version: "v2", plugins: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, manager, experiment := initWithExperiment(t)
			defer store.Close()
			for key, value := range map[string]string{common.MultiUserMode: "true"} {
				previous := viper.Get(key)
				viper.Set(key, value)
				t.Cleanup(func() { viper.Set(key, previous) })
			}
			manager.time = fixedRecurringTime{epoch: 200}
			ctx := multiUserContext()
			job := &model.Job{
				DisplayName: "pinned-schedule", Namespace: "ns1", ExperimentId: experiment.UUID,
				Enabled: true, MaxConcurrency: 1,
				Trigger: model.Trigger{PeriodicSchedule: model.PeriodicSchedule{
					PeriodicScheduleStartTimeInSec: util.Int64Pointer(100), IntervalSecond: util.Int64Pointer(10),
				}},
				PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`, PipelineRoot: "schedule-root"}},
			}
			if test.version == "v2" {
				job.PipelineSpec = model.PipelineSpec{
					PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
					RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`, PipelineRoot: "schedule-root"},
				}
			}
			job, err := manager.CreateJob(ctx, job)
			require.NoError(t, err)
			manager.execClient = &retryWorkflowExecClient{workflowClient: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution(job.Namespace)}}
			paused := &pausedRecurringRunDispatcher{firstHook: make(chan struct{}), resumeFirst: make(chan struct{}), outputs: test.plugins}
			manager.pluginDispatcher = paused
			makeRun := func() *model.Run {
				run := &model.Run{DisplayName: "same-tick", RecurringRunId: job.UUID}
				require.NoError(t, manager.PrepareRecurringRun(ctx, run))
				return run
			}
			firstInput, secondInput := makeRun(), makeRun()
			type result struct {
				run *model.Run
				err error
			}
			firstDone := make(chan result, 1)
			go func() {
				run, err := manager.CreateRun(ctx, firstInput)
				firstDone <- result{run, err}
			}()
			select {
			case <-paused.firstHook:
			case first := <-firstDone:
				t.Fatalf("first request did not reach workflow submission: %v", first.err)
			case <-time.After(10 * time.Second):
				t.Fatal("first request did not reach workflow submission")
			}
			second, secondErr := manager.CreateRun(ctx, secondInput)
			close(paused.resumeFirst)
			first := <-firstDone
			require.NoError(t, secondErr)
			require.NoError(t, first.err)
			require.Equal(t, first.run.UUID, second.UUID)
			require.Equal(t, first.run.K8SName, second.K8SName)
			require.Equal(t, int64(110), second.ScheduledAtInSec)
			require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
			if test.plugins {
				require.NotNil(t, second.PluginsOutputString)
				require.Contains(t, string(*second.PluginsOutputString), "parent-2")
				require.Equal(t, second.PluginsOutputString, first.run.PluginsOutputString)
				workflow, err := manager.getWorkflowClient(job.Namespace).Get(ctx, second.K8SName, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, "parent-2", workflow.ExecutionObjectMeta().Annotations["test/plugin-parent"])
				require.Zero(t, paused.endCalls.Load())
			}
			state, err := store.JobStore().GetRecurringRunState(job.UUID)
			require.NoError(t, err)
			require.Equal(t, int64(1), state.LastRunIndex)
			require.False(t, state.Pending)
		})
	}
}

// Pause the creator after Kubernetes accepts its Workflow but before the API
// persists the run. A lost response leaves recovery to the persistence agent.
type pausedRecurringExecutionClient struct {
	util.ExecutionInterface
	calls        atomic.Int32
	created      chan util.ExecutionSpec
	resume       chan struct{}
	loseResponse bool
}

func (c *pausedRecurringExecutionClient) Create(ctx context.Context, execution util.ExecutionSpec, options metav1.CreateOptions) (util.ExecutionSpec, error) {
	call := c.calls.Add(1)
	created, err := c.ExecutionInterface.Create(ctx, execution, options)
	if call == 1 && err == nil {
		c.created <- created
		<-c.resume
		if c.loseResponse {
			return nil, errors.New("workflow creation response was lost")
		}
	}
	return created, err
}

func TestCreateRunExistingExecutionWaitsForCreatorPersistence(t *testing.T) {
	for _, test := range []struct {
		name         string
		plugins      bool
		loseResponse bool
	}{
		{name: "V2 with differing plugin configurations", plugins: true},
		{name: "V2 without plugins"},
		{name: "V2 recovered by the persistence agent", loseResponse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, manager, experiment := initWithExperiment(t)
			defer store.Close()
			for key, value := range map[string]string{common.MultiUserMode: "true"} {
				previous := viper.Get(key)
				viper.Set(key, value)
				t.Cleanup(func() { viper.Set(key, previous) })
			}
			manager.time = fixedRecurringTime{epoch: 200}
			ctx := multiUserContext()
			dispatcher := &pausedRecurringRunDispatcher{outputs: test.plugins, onlyFirstOutput: true}
			manager.pluginDispatcher = dispatcher
			pipeline := model.PipelineSpec{
				PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
				RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`, PipelineRoot: "schedule-root"},
			}
			if test.plugins {
				pipeline = model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`, PipelineRoot: "schedule-root"}}
			}
			job, err := manager.CreateJob(ctx, &model.Job{
				DisplayName: "pending-creator", Namespace: "ns1", ExperimentId: experiment.UUID,
				Enabled: true, MaxConcurrency: 1, PipelineSpec: pipeline,
				Trigger: model.Trigger{PeriodicSchedule: model.PeriodicSchedule{
					PeriodicScheduleStartTimeInSec: util.Int64Pointer(100), IntervalSecond: util.Int64Pointer(10),
				}},
			})
			require.NoError(t, err)
			client := &pausedRecurringExecutionClient{
				ExecutionInterface: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution(job.Namespace)},
				created:            make(chan util.ExecutionSpec, 1), resume: make(chan struct{}), loseResponse: test.loseResponse,
			}
			manager.execClient = &retryWorkflowExecClient{workflowClient: client}
			resumeCreator := sync.OnceFunc(func() { close(client.resume) })
			defer resumeCreator()
			makeRun := func() *model.Run {
				run := &model.Run{DisplayName: "same-tick", RecurringRunId: job.UUID}
				require.NoError(t, manager.PrepareRecurringRun(ctx, run))
				return run
			}
			firstInput, secondInput := makeRun(), makeRun()
			type result struct {
				run *model.Run
				err error
			}
			firstDone := make(chan result, 1)
			go func() {
				run, err := manager.CreateRun(ctx, firstInput)
				firstDone <- result{run, err}
			}()
			var workflow util.ExecutionSpec
			select {
			case workflow = <-client.created:
			case first := <-firstDone:
				t.Fatalf("creator did not submit its Workflow: %v", first.err)
			case <-time.After(10 * time.Second):
				t.Fatal("creator did not submit its Workflow")
			}
			second, err := manager.CreateRun(ctx, secondInput)
			require.Nil(t, second)
			require.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "error: %v", err)
			_, err = manager.GetRun(firstInput.UUID)
			require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "the loser must not insert a run: %v", err)
			require.Zero(t, dispatcher.endCalls.Load(), "the loser must not end the creator's plugin resources")
			pending, err := store.JobStore().GetRecurringRunState(job.UUID)
			require.NoError(t, err)
			require.True(t, pending.Pending)

			resumeCreator()
			first := <-firstDone
			if test.loseResponse {
				require.ErrorContains(t, first.err, "workflow creation response was lost")
				_, err = manager.ReportWorkflowResource(ctx, workflow)
				require.NoError(t, err)
			} else {
				require.NoError(t, first.err)
			}
			retried, err := manager.CreateRun(ctx, makeRun())
			require.NoError(t, err)
			require.Equal(t, firstInput.UUID, retried.UUID)
			require.Equal(t, workflow.ExecutionName(), retried.K8SName)
			require.Equal(t, "same-tick", retried.DisplayName)
			require.Equal(t, int64(110), retried.ScheduledAtInSec)
			require.Equal(t, int64(200), retried.CreatedAtInSec)
			require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
			if test.plugins {
				require.NotNil(t, retried.PluginsOutputString)
				require.Equal(t, first.run.PluginsOutputString, retried.PluginsOutputString)
				require.Contains(t, string(*retried.PluginsOutputString), "parent-1")
				require.Equal(t, "parent-1", workflow.ExecutionObjectMeta().Annotations["test/plugin-parent"])
			}
			state, err := store.JobStore().GetRecurringRunState(job.UUID)
			require.NoError(t, err)
			require.False(t, state.Pending)
			require.Equal(t, int64(1), state.LastRunIndex)
		})
	}
}

func TestCreateRunDoesNotAdoptAnotherOwnersRunAsTick(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	manager.time = fixedRecurringTime{epoch: 200}
	ctx := multiUserContext()
	job, err := manager.CreateJob(ctx, &model.Job{
		DisplayName: "schedule", Namespace: "ns1", ExperimentId: experiment.UUID,
		Enabled: true, MaxConcurrency: 1,
		Trigger: model.Trigger{PeriodicSchedule: model.PeriodicSchedule{
			PeriodicScheduleStartTimeInSec: util.Int64Pointer(100), IntervalSecond: util.Int64Pointer(10),
		}},
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
	})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: &uniqueRecurringWorkflowClient{ExecutionInterface: store.ExecClientFake.Execution(job.Namespace)}}
	// A record that holds the ID of the first tick but is not that tick.
	tickID := util.NewDeterministicUUID(job.UUID + "/tick/1")
	_, err = store.RunStore().CreateRun(&model.Run{
		UUID: tickID, DisplayName: "other", K8SName: "other", Namespace: "another-namespace",
		RunDetails: model.RunDetails{State: model.RuntimeStateSucceeded},
	})
	require.NoError(t, err)
	// The first attempt collides on insert; its retry finds the tick's Workflow.
	for range 2 {
		run := &model.Run{DisplayName: "tick", RecurringRunId: job.UUID}
		require.NoError(t, manager.PrepareRecurringRun(ctx, run))
		created, err := manager.CreateRun(ctx, run)
		require.True(t, util.IsUserErrorCodeMatch(err, codes.AlreadyExists), "another owner's run must not be returned as the tick: %v", err)
		require.Nil(t, created)
		require.Equal(t, tickID, run.UUID)
		require.Equal(t, 1, store.ExecClientFake.GetWorkflowCount())
	}
	other, err := manager.GetRun(tickID)
	require.NoError(t, err)
	require.Equal(t, "another-namespace", other.Namespace)
	require.Empty(t, other.RecurringRunId)
}

// Report synchronously after Kubernetes accepts the Workflow but before the
// creator can insert the run. This deterministically exercises the losing SQL
// insert rather than relying on controller timing.
type reportingRecurringWorkflowClient struct {
	util.ExecutionInterface
	report func(util.ExecutionSpec)
}

func (c *reportingRecurringWorkflowClient) Create(ctx context.Context, execution util.ExecutionSpec, options metav1.CreateOptions) (util.ExecutionSpec, error) {
	created, err := c.ExecutionInterface.Create(ctx, execution, options)
	if err == nil {
		c.report(created)
	}
	return created, err
}

func TestSingleUserFollowLatestReportBeforeCreatorRetainsVersion(t *testing.T) {
	initEnvVars()
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, false)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	store := NewFakeClientManagerOrFatalV2()
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	ctx := context.Background()
	experiment, err := manager.CreateExperiment(&model.Experiment{Name: "report-first", Namespace: "ns1"})
	require.NoError(t, err)
	pipeline, err := manager.CreatePipeline(createPipeline("report-first", "", "ns1"))
	require.NoError(t, err)
	version, err := manager.CreatePipelineVersion(createPipelineVersion(pipeline.UUID, "selected", "", "", v2SpecHelloWorld, "", "ns1"))
	require.NoError(t, err)
	job, err := manager.CreateJob(ctx, &model.Job{
		DisplayName: "follow-latest", Namespace: "ns1", ExperimentId: experiment.UUID, Enabled: true, MaxConcurrency: 1,
		Trigger:      model.Trigger{PeriodicSchedule: model.PeriodicSchedule{IntervalSecond: util.Int64Pointer(10)}},
		PipelineSpec: model.PipelineSpec{PipelineId: pipeline.UUID, RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
	})
	require.NoError(t, err)
	require.Empty(t, job.PipelineVersionId)
	var reportedRunID string
	manager.execClient = &retryWorkflowExecClient{workflowClient: &reportingRecurringWorkflowClient{
		ExecutionInterface: store.ExecClientFake.Execution(job.Namespace),
		report: func(execution util.ExecutionSpec) {
			reportedRunID = execution.ExecutionObjectMeta().Labels[util.LabelKeyWorkflowRunId]
			// A newer default must not change the version already selected for
			// this Workflow, and report metadata is not authoritative.
			store.UpdateUUID(util.NewFakeUUIDGeneratorOrFatal("123e4567-e89b-12d3-a456-426655440001", nil))
			manager.pipelineStore = store.PipelineStore()
			newer, err := manager.CreatePipelineVersion(createPipelineVersion(pipeline.UUID, "newer", "", "", v2SpecHelloWorld, "", "ns1"))
			require.NoError(t, err)
			require.NotEqual(t, version.UUID, newer.UUID)
			report := util.NewWorkflow(execution.(*util.Workflow).DeepCopy())
			report.SetAnnotations(recurringRunPipelineVersionAnnotation, "untrusted-report-version")
			_, err = manager.ReportWorkflowResource(ctx, report)
			require.NoError(t, err)
			reported, err := store.RunStore().GetRun(reportedRunID, true)
			require.NoError(t, err)
			require.Equal(t, version.UUID, reported.PipelineVersionId)
			require.Equal(t, version.PipelineSpec, reported.PipelineSpecManifest)
		},
	}}
	run := &model.Run{DisplayName: "first-tick", RecurringRunId: job.UUID, Namespace: job.Namespace, ExperimentId: experiment.UUID, PipelineSpec: job.PipelineSpec}
	require.NoError(t, manager.PrepareRecurringRun(ctx, run))
	created, err := manager.CreateRun(ctx, run)
	require.NoError(t, err)
	require.Equal(t, reportedRunID, created.UUID)
	require.Equal(t, version.UUID, created.PipelineVersionId)
	require.Equal(t, pipeline.UUID, created.PipelineId)
	retainedJob, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.Empty(t, retainedJob.PipelineVersionId, "recovering a run must not pin its schedule")
}
