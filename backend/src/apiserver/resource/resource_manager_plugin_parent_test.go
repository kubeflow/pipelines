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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	apiserverPlugins "github.com/kubeflow/pipelines/backend/src/apiserver/plugins"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	commonmlflow "github.com/kubeflow/pipelines/backend/src/common/plugins/mlflow"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// lostRowRunStore fails the first CreateRun, as when the database is
// unavailable just after the Workflow was created.
type lostRowRunStore struct {
	storage.RunStoreInterface
	lost *model.Run
}

func (s *lostRowRunStore) CreateRun(run *model.Run) (*model.Run, error) {
	if s.lost == nil {
		s.lost = run
		return nil, util.NewInternalServerError(errors.New("injected"), "failed to store run")
	}
	return s.RunStoreInterface.CreateRun(run)
}

type fakeMLflowRun struct {
	status string
	tags   []commonmlflow.Tag
}

// fakeMLflow keeps the parent runs created through it.
type fakeMLflow struct {
	mu       sync.Mutex
	runs     map[string]*fakeMLflowRun
	updates  int
	requests int
	// getStatus makes runs/get answer with this HTTP status; 0 means success.
	getStatus int
	// getDelay holds every runs/get answer back for this long.
	getDelay time.Duration
	// gets lists the workspace header of every runs/get request.
	gets []string
	url  string
}

// useTimeout sets the MLflow client timeout. A 5xx is retried until it passes,
// so a short one ends the lookup with a deadline while MLflow keeps answering.
func (f *fakeMLflow) useTimeout(t *testing.T, timeout string) {
	t.Helper()
	setupMLflowViperConfigWithTimeout(t, f.url, timeout)
}

func startFakeMLflow(t *testing.T) *fakeMLflow {
	t.Helper()
	fake := &fakeMLflow{runs: map[string]*fakeMLflowRun{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	fake.url = server.URL
	setupTestSAToken(t, "test-sa-token")
	setupMLflowViperConfig(t, server.URL)
	return fake
}

func (f *fakeMLflow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	delay := f.getDelay
	f.mu.Unlock()
	if r.URL.Path == "/api/2.0/mlflow/runs/get" {
		time.Sleep(delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	var body struct {
		RunID  string             `json:"run_id"`
		Status string             `json:"status"`
		Tags   []commonmlflow.Tag `json:"tags"`
	}
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/api/2.0/mlflow/experiments/get-by-name":
		reply(map[string]any{"experiment": map[string]string{"experiment_id": "mlflow-exp-1", "name": "Default"}})
	case "/api/2.0/mlflow/experiments/get":
		reply(map[string]any{"experiment": map[string]string{"experiment_id": "mlflow-exp-1", "name": "Default"}})
	case "/api/2.0/mlflow/runs/create":
		id := fmt.Sprintf("parent-%d", len(f.runs)+1)
		f.runs[id] = &fakeMLflowRun{status: "RUNNING", tags: body.Tags}
		reply(map[string]any{"run": map[string]any{"info": map[string]string{"run_id": id}}})
	case "/api/2.0/mlflow/runs/get":
		f.gets = append(f.gets, r.Header.Get("X-MLflow-Workspace"))
		run := f.runs[r.URL.Query().Get("run_id")]
		if f.getStatus != 0 {
			http.Error(w, "unavailable", f.getStatus)
			return
		}
		if run == nil {
			http.Error(w, "unknown run", http.StatusInternalServerError)
			return
		}
		reply(map[string]any{"run": map[string]any{
			"info": map[string]string{"run_id": r.URL.Query().Get("run_id"), "experiment_id": "mlflow-exp-1", "status": run.status},
			"data": map[string]any{"tags": run.tags},
		}})
	case "/api/2.0/mlflow/runs/search":
		reply(map[string]any{"runs": []any{}})
	case "/api/2.0/mlflow/runs/update":
		if run := f.runs[body.RunID]; run != nil {
			run.status = body.Status
			f.updates++
		}
		reply(map[string]any{})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeMLflow) status(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if run := f.runs[id]; run != nil {
		return run.status
	}
	return ""
}

func (f *fakeMLflow) counts() (updates, requests int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.updates, f.requests
}

type lostRunFixture struct {
	store   *FakeClientManager
	manager *ResourceManager
	run     *model.Run
}

// loseRunRow creates a run with an MLflow parent whose row is never stored.
func loseRunRow(t *testing.T, recurring bool) lostRunFixture {
	t.Helper()
	pluginsInput := model.LargeText(`{"mlflow":{"experiment_name":"Default"}}`)
	request := &model.Run{
		DisplayName: "lost-row",
		RunDetails:  model.RunDetails{PluginsInputString: &pluginsInput},
	}
	var fixture lostRunFixture
	if recurring {
		store, manager, job := initWithJob(t)
		fixture = lostRunFixture{store: store, manager: manager}
		request.ExperimentId = job.ExperimentId
		request.RecurringRunId = job.UUID
		request.Namespace = job.Namespace
		request.PipelineSpec = job.PipelineSpec
	} else {
		store, manager, experiment := initWithExperiment(t)
		fixture = lostRunFixture{store: store, manager: manager}
		request.ExperimentId = experiment.UUID
		request.PipelineSpec = model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		}
	}
	t.Cleanup(func() { fixture.store.Close() })
	runStore := &lostRowRunStore{RunStoreInterface: fixture.manager.runStore}
	fixture.manager.runStore = runStore
	_, err := fixture.manager.CreateRun(context.Background(), request)
	require.Error(t, err)
	require.NotNil(t, runStore.lost)
	fixture.run = runStore.lost
	return fixture
}

// report applies mutate to the live Workflow and reports it.
func (f lostRunFixture) report(t *testing.T, mutate func(*util.Workflow)) error {
	t.Helper()
	ctx := context.Background()
	executions := f.store.ExecClient().Execution(f.run.Namespace)
	live, err := executions.Get(ctx, f.run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	workflow := live.(*util.Workflow)
	workflow.Status.Phase = v1alpha1.WorkflowSucceeded
	if mutate != nil {
		mutate(workflow)
	}
	_, err = executions.Update(ctx, workflow, v1.UpdateOptions{})
	require.NoError(t, err)
	_, err = f.manager.ReportWorkflowResource(ctx, workflow)
	return err
}

func requireOrphanRemoved(t *testing.T, fixture lostRunFixture, err error) {
	t.Helper()
	require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "unexpected report result: %v", err)
	require.Equal(t, 0, fixture.store.ExecClientFake.GetWorkflowCount())
}

func TestReportWorkflowResource_OrphanedOneOffWorkflowClosesPluginParent(t *testing.T) {
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, false)
	require.Equal(t, "RUNNING", mlflow.status("parent-1"))

	requireOrphanRemoved(t, fixture, fixture.report(t, nil))

	assert.Equal(t, "FAILED", mlflow.status("parent-1"))
	updates, _ := mlflow.counts()
	assert.Equal(t, 1, updates)
}

func TestReportWorkflowResource_AdoptedRecurringRunClosesPluginParent(t *testing.T) {
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)

	require.NoError(t, fixture.report(t, nil))

	row, err := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, err)
	require.NotNil(t, row.PluginsOutputString)
	outputs, err := apiserverPlugins.DeserializePluginsOutput(row.PluginsOutputString)
	require.NoError(t, err)
	assert.Equal(t, "parent-1", apiserverPlugins.GetStringEntry(outputs["mlflow"], "root_run_id"))
	assert.Equal(t, "mlflow-exp-1", apiserverPlugins.GetStringEntry(outputs["mlflow"], "experiment_id"))
	assert.Equal(t, "Default", apiserverPlugins.GetStringEntry(outputs["mlflow"], "experiment_name"))
	assert.Equal(t, "FINISHED", mlflow.status("parent-1"))
	// The lookup is scoped to the Workflow's namespace.
	assert.Equal(t, []string{fixture.run.Namespace}, mlflow.gets)
}

// The annotation is writable by anyone who can edit the Workflow, so MLflow
// has to confirm that the parent belongs to this run and is still open.
func TestReportWorkflowResource_LeavesUnconfirmedPluginParentAlone(t *testing.T) {
	mutations := map[string]func(*fakeMLflowRun){
		"parent of another run": func(parent *fakeMLflowRun) {
			parent.tags = []commonmlflow.Tag{{Key: "kfp.pipeline_run_id", Value: "another-run"}}
		},
		"parent already finished": func(parent *fakeMLflowRun) { parent.status = "FINISHED" },
	}
	for name, mutate := range mutations {
		for _, recurring := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/recurring=%t", name, recurring), func(t *testing.T) {
				mlflow := startFakeMLflow(t)
				fixture := loseRunRow(t, recurring)
				mutate(mlflow.runs["parent-1"])

				err := fixture.report(t, nil)

				if recurring {
					require.NoError(t, err)
					row, err := fixture.manager.GetRun(fixture.run.UUID)
					require.NoError(t, err)
					assert.Nil(t, row.PluginsOutputString)
				} else {
					requireOrphanRemoved(t, fixture, err)
				}
				updates, _ := mlflow.counts()
				assert.Equal(t, 0, updates)
			})
		}
	}
}

// A status that is not retried keeps the test fast; the retried case is
// covered by TestReportWorkflowResource_MLflowOutageDoesNotHoldReport.
func TestReportWorkflowResource_AdoptionSurvivesMLflowError(t *testing.T) {
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getStatus = http.StatusForbidden

	require.NoError(t, fixture.report(t, nil))

	row, err := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateSucceeded, row.State)
	assert.NotEmpty(t, mlflow.gets)
}

// The persistence agent can give up on a report after the Workflow is deleted,
// and no later report arrives for it.
func TestCloseOrphanPluginParents_IgnoresRequestCancellation(t *testing.T) {
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, false)
	workflow, err := fixture.store.ExecClient().Execution(fixture.run.Namespace).Get(
		context.Background(), fixture.run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	fixture.manager.closeOrphanPluginParents(canceled, fixture.run.UUID, workflow)

	assert.Equal(t, "FAILED", mlflow.status("parent-1"))
}

func TestReportWorkflowResource_AdoptionWithoutPluginParentsSkipsMLflow(t *testing.T) {
	for name, annotation := range map[string]string{"no annotation": "", "no parents": "{}"} {
		t.Run(name, func(t *testing.T) {
			mlflow := startFakeMLflow(t)
			fixture := loseRunRow(t, true)
			_, before := mlflow.counts()

			require.NoError(t, fixture.report(t, func(workflow *util.Workflow) {
				delete(workflow.Annotations, apiserverPlugins.AnnotationKeyPluginParents)
				if annotation != "" {
					workflow.Annotations[apiserverPlugins.AnnotationKeyPluginParents] = annotation
				}
			}))

			_, after := mlflow.counts()
			assert.Equal(t, before, after)
		})
	}
}

// The terminal report gets another chance when MLflow was unavailable while
// the run was adopted.
func TestReportWorkflowResource_TerminalReportRecoversParentMissedDuringAdoption(t *testing.T) {
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getStatus = http.StatusForbidden
	require.NoError(t, fixture.report(t, func(workflow *util.Workflow) {
		workflow.Status.Phase = v1alpha1.WorkflowRunning
	}))
	row, err := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, err)
	require.Nil(t, row.PluginsOutputString)
	mlflow.getStatus = 0

	require.NoError(t, fixture.report(t, nil))

	row, err = fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, err)
	require.NotNil(t, row.PluginsOutputString)
	assert.Equal(t, "FINISHED", mlflow.status("parent-1"))
}

// If MLflow is still unreachable at the terminal report, the report is retried
// like one for a run whose row holds the parent. Labeling it final would leave
// the parent open for good.
func TestReportWorkflowResource_TerminalReportDefersWhileMLflowIsUnavailable(t *testing.T) {
	shortenPluginParentTimeouts(t, 200*time.Millisecond, 5*time.Second)
	mlflow := startFakeMLflow(t)
	mlflow.useTimeout(t, "1s")
	fixture := loseRunRow(t, true)
	mlflow.getStatus = http.StatusServiceUnavailable
	require.NoError(t, fixture.report(t, func(workflow *util.Workflow) {
		workflow.Status.Phase = v1alpha1.WorkflowRunning
	}))

	err := fixture.report(t, nil)

	require.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "unexpected report result: %v", err)
	row, getErr := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, getErr)
	assert.Nil(t, row.PluginsOutputString)
	assert.Equal(t, "RUNNING", mlflow.status("parent-1"))
	live, getErr := fixture.store.ExecClient().Execution(fixture.run.Namespace).Get(
		context.Background(), fixture.run.K8SName, v1.GetOptions{})
	require.NoError(t, getErr)
	assert.False(t, live.PersistedFinalState())

	mlflow.getStatus = 0
	require.NoError(t, fixture.report(t, nil))

	row, getErr = fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, getErr)
	assert.NotNil(t, row.PluginsOutputString)
	assert.Equal(t, "FINISHED", mlflow.status("parent-1"))
}

// A run first seen at its terminal report has no later report to adopt it, so
// an unavailable plugin backend defers the report before any row is stored.
func TestReportWorkflowResource_AdoptionAtTerminalReportDefersWhileMLflowIsUnavailable(t *testing.T) {
	shortenPluginParentTimeouts(t, 200*time.Millisecond, 5*time.Second)
	mlflow := startFakeMLflow(t)
	mlflow.useTimeout(t, "1s")
	fixture := loseRunRow(t, true)
	mlflow.getStatus = http.StatusServiceUnavailable

	err := fixture.report(t, nil)

	require.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "unexpected report result: %v", err)
	_, getErr := fixture.manager.GetRun(fixture.run.UUID)
	require.True(t, util.IsUserErrorCodeMatch(getErr, codes.NotFound), "the run row must not be stored: %v", getErr)
	assert.Equal(t, "RUNNING", mlflow.status("parent-1"))

	mlflow.getStatus = 0
	require.NoError(t, fixture.report(t, nil))

	row, getErr := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, getErr)
	assert.NotNil(t, row.PluginsOutputString)
	assert.Equal(t, "FINISHED", mlflow.status("parent-1"))
}

// A workflow that already has the final state label is stored and removed in
// this report, and no later report follows it. Waiting for the plugin backend
// would leave the run row missing and the workflow in the cluster.
func TestReportWorkflowResource_AdoptionOfAWorkflowWithTheFinalLabelIsNotDeferred(t *testing.T) {
	tests := []struct {
		name      string
		getStatus int
	}{
		{name: "while MLflow is unavailable", getStatus: http.StatusServiceUnavailable},
		{name: "while MLflow answers"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shortenPluginParentTimeouts(t, 200*time.Millisecond, 5*time.Second)
			mlflow := startFakeMLflow(t)
			mlflow.useTimeout(t, "1s")
			fixture := loseRunRow(t, true)
			mlflow.getStatus = tt.getStatus

			err := fixture.report(t, func(w *util.Workflow) {
				w.SetLabels(util.LabelKeyWorkflowPersistedFinalState, "true")
			})

			require.NoError(t, err)
			_, getErr := fixture.manager.GetRun(fixture.run.UUID)
			require.NoError(t, getErr, "the run row must be stored")
			assert.Equal(t, 0, fixture.store.ExecClientFake.GetWorkflowCount())
		})
	}
}

// A definitive answer such as 403 will not change on a retry, and a deferred
// terminal report is requeued without limit, so the report goes on.
func TestReportWorkflowResource_TerminalReportDoesNotDeferOnPermanentLookupError(t *testing.T) {
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getStatus = http.StatusForbidden
	require.NoError(t, fixture.report(t, func(workflow *util.Workflow) {
		workflow.Status.Phase = v1alpha1.WorkflowRunning
	}))

	require.NoError(t, fixture.report(t, nil))

	row, err := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, err)
	assert.Nil(t, row.PluginsOutputString)
	assert.Equal(t, "RUNNING", mlflow.status("parent-1"))
	live, err := fixture.store.ExecClient().Execution(fixture.run.Namespace).Get(
		context.Background(), fixture.run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.PersistedFinalState())
}

// A 500 can be the permanent answer for one run, so it is not deferred even
// when the final budget runs out while MLflow keeps answering.
func TestReportWorkflowResource_TerminalReportDoesNotDeferOnInternalServerError(t *testing.T) {
	shortenPluginParentTimeouts(t, 200*time.Millisecond, 500*time.Millisecond)
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getStatus = http.StatusInternalServerError
	require.NoError(t, fixture.report(t, func(workflow *util.Workflow) {
		workflow.Status.Phase = v1alpha1.WorkflowRunning
	}))

	require.NoError(t, fixture.report(t, nil))

	live, err := fixture.store.ExecClient().Execution(fixture.run.Namespace).Get(
		context.Background(), fixture.run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.PersistedFinalState())
}

// The adoption attempt just failed, so the terminal block of the same report
// does not repeat it.
func TestReportWorkflowResource_AdoptionAtTerminalReportLooksUpParentOnce(t *testing.T) {
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getStatus = http.StatusForbidden

	require.NoError(t, fixture.report(t, nil))

	assert.Len(t, mlflow.gets, 1)
}

// No plugin call that a later report can repeat may hold a report for more
// than 10 s.
func TestPluginParentTimeoutIsAtMostTenSeconds(t *testing.T) {
	assert.LessOrEqual(t, pluginParentTimeout, 10*time.Second)
}

func shortenPluginParentTimeouts(t *testing.T, repeatable, final time.Duration) {
	t.Helper()
	previousRepeatable, previousFinal := pluginParentTimeout, pluginParentFinalTimeout
	pluginParentTimeout, pluginParentFinalTimeout = repeatable, final
	t.Cleanup(func() { pluginParentTimeout, pluginParentFinalTimeout = previousRepeatable, previousFinal })
}

// A run adopted from a terminal report has no later report to retry from, so
// its lookup may take the longer budget.
func TestReportWorkflowResource_AdoptionAtTerminalReportWaitsForASlowLookup(t *testing.T) {
	shortenPluginParentTimeouts(t, 200*time.Millisecond, 5*time.Second)
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getDelay = 600 * time.Millisecond

	require.NoError(t, fixture.report(t, nil))

	row, err := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, err)
	require.NotNil(t, row.PluginsOutputString)
	assert.Equal(t, "FINISHED", mlflow.status("parent-1"))
}

// A later report can look the parent up again, so the first lookup of a
// running workflow stays short.
func TestReportWorkflowResource_AdoptionOfRunningWorkflowKeepsTheShortBudget(t *testing.T) {
	shortenPluginParentTimeouts(t, 200*time.Millisecond, 5*time.Second)
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getDelay = 2 * time.Second

	started := time.Now()
	require.NoError(t, fixture.report(t, func(workflow *util.Workflow) {
		workflow.Status.Phase = v1alpha1.WorkflowRunning
	}))

	assert.Less(t, time.Since(started), 1500*time.Millisecond)
	row, err := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, err)
	assert.Nil(t, row.PluginsOutputString)
}

// The terminal report is the last chance to find a parent that the adoption
// missed, so it may wait as long as a first terminal report does.
func TestReportWorkflowResource_TerminalReportWaitsForASlowLookup(t *testing.T) {
	shortenPluginParentTimeouts(t, 200*time.Millisecond, 5*time.Second)
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getStatus = http.StatusForbidden
	require.NoError(t, fixture.report(t, func(workflow *util.Workflow) {
		workflow.Status.Phase = v1alpha1.WorkflowRunning
	}))
	mlflow.getStatus = 0
	mlflow.getDelay = 600 * time.Millisecond

	require.NoError(t, fixture.report(t, nil))

	row, err := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, err)
	require.NotNil(t, row.PluginsOutputString)
	assert.Equal(t, "FINISHED", mlflow.status("parent-1"))
}

// A removed orphan is never reported again, so finding its parents may wait
// as long as a first terminal report does.
func TestReportWorkflowResource_OrphanRemovalWaitsForASlowLookup(t *testing.T) {
	shortenPluginParentTimeouts(t, 200*time.Millisecond, 5*time.Second)
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, false)
	mlflow.getDelay = 600 * time.Millisecond

	requireOrphanRemoved(t, fixture, fixture.report(t, nil))

	assert.Equal(t, "FAILED", mlflow.status("parent-1"))
}

// MLflow answering 5xx makes the client retry for about 20 seconds, which must
// not be held against the persistence agent's report.
func TestReportWorkflowResource_MLflowOutageDoesNotHoldReport(t *testing.T) {
	shortenPluginParentTimeouts(t, 300*time.Millisecond, 5*time.Second)
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getStatus = http.StatusServiceUnavailable

	started := time.Now()
	require.NoError(t, fixture.report(t, func(workflow *util.Workflow) {
		workflow.Status.Phase = v1alpha1.WorkflowRunning
	}))

	assert.Less(t, time.Since(started), 5*time.Second)
	assert.NotEmpty(t, mlflow.gets)
	row, err := fixture.manager.GetRun(fixture.run.UUID)
	require.NoError(t, err)
	assert.Nil(t, row.PluginsOutputString)
}

// A one-off run stores its plugin output when it is created, so an annotation
// that someone with edit rights puts on its Workflow must not end any parent.
func TestReportWorkflowResource_TerminalReportIgnoresPluginParentsOfStoredOneOffRun(t *testing.T) {
	mlflow := startFakeMLflow(t)
	store, manager, experiment := initWithExperiment(t)
	t.Cleanup(func() { store.Close() })
	run, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName:  "stored-one-off",
		ExperimentId: experiment.UUID,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	})
	require.NoError(t, err)
	require.NoError(t, manager.runStore.UpdateRunPluginsOutput(run.UUID, nil))
	stored, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	require.Nil(t, stored.PluginsOutputString)
	mlflow.runs["foreign-parent"] = &fakeMLflowRun{
		status: "RUNNING",
		tags:   []commonmlflow.Tag{{Key: "kfp.pipeline_run_id", Value: run.UUID}},
	}
	executions := store.ExecClient().Execution(run.Namespace)
	live, err := executions.Get(context.Background(), run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	workflow := live.(*util.Workflow)
	workflow.Annotations[apiserverPlugins.AnnotationKeyPluginParents] = `{"mlflow":"foreign-parent"}`
	workflow.Status.Phase = v1alpha1.WorkflowSucceeded
	_, err = executions.Update(context.Background(), workflow, v1.UpdateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(context.Background(), workflow)

	require.NoError(t, err)
	assert.Empty(t, mlflow.gets)
	assert.Equal(t, "RUNNING", mlflow.status("foreign-parent"))
}
