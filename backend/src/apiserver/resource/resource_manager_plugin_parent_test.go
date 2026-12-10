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
	getFails bool
	// gets lists the workspace header of every runs/get request.
	gets []string
}

func startFakeMLflow(t *testing.T) *fakeMLflow {
	t.Helper()
	fake := &fakeMLflow{runs: map[string]*fakeMLflowRun{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	setupTestSAToken(t, "test-sa-token")
	setupMLflowViperConfig(t, server.URL)
	return fake
}

func (f *fakeMLflow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	case "/api/2.0/mlflow/runs/create":
		id := fmt.Sprintf("parent-%d", len(f.runs)+1)
		f.runs[id] = &fakeMLflowRun{status: "RUNNING", tags: body.Tags}
		reply(map[string]any{"run": map[string]any{"info": map[string]string{"run_id": id}}})
	case "/api/2.0/mlflow/runs/get":
		f.gets = append(f.gets, r.Header.Get("X-MLflow-Workspace"))
		run := f.runs[r.URL.Query().Get("run_id")]
		if f.getFails || run == nil {
			http.Error(w, "unavailable", http.StatusInternalServerError)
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
	assert.Contains(t, string(*row.PluginsOutputString), "parent-1")
	assert.Contains(t, string(*row.PluginsOutputString), "mlflow-exp-1")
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

func TestReportWorkflowResource_AdoptionSurvivesMLflowOutage(t *testing.T) {
	mlflow := startFakeMLflow(t)
	fixture := loseRunRow(t, true)
	mlflow.getFails = true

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
