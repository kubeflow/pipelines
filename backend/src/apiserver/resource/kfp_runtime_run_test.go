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

package resource

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
)

// useKFPRuntime selects the KFP runtime for one test.
func useKFPRuntime(t *testing.T) {
	t.Helper()
	previousEngine, previousExecutor := viper.Get(common.RuntimeEngine), viper.Get(common.RuntimeExecutor)
	t.Cleanup(func() {
		viper.Set(common.RuntimeEngine, previousEngine)
		viper.Set(common.RuntimeExecutor, previousExecutor)
	})
	viper.Set(common.RuntimeEngine, common.RuntimeEngineKFP)
	viper.Set(common.RuntimeExecutor, "docker")
}

func TestCreateRun_KFPRuntimeStoresPendingRunWithoutWorkflow(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)

	created, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"run [[RunUUID]]"}`},
		},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)

	stored, err := manager.GetRun(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStatePending, stored.State)
	assert.Equal(t, created.UUID, stored.K8SName)
	assert.Equal(t, "ns1", stored.Namespace)
	assert.Zero(t, stored.FinishedAtInSec)
	assert.Equal(t, stored.CreatedAtInSec, stored.ScheduledAtInSec)
	assert.Empty(t, stored.WorkflowRuntimeManifest)

	// The manifest is the validated job, with macros expanded as on Argo.
	job := &pipelinespec.PipelineJob{}
	require.NoError(t, protojson.Unmarshal([]byte(stored.PipelineRuntimeManifest), job))
	assert.Equal(t, "run1", job.GetDisplayName())
	assert.Equal(t, "run "+created.UUID, job.GetRuntimeConfig().GetParameterValues()["text"].GetStringValue())
	assert.NotEmpty(t, job.GetPipelineSpec().GetFields()["root"])

	assert.Zero(t, store.ExecClientFake.GetWorkflowCount(), "no Argo workflow may be submitted")
}

func TestCreateRun_KFPRuntimeIgnoresSuppliedStateHistory(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	created, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
		RunDetails:   model.RunDetails{StateHistory: []*model.RuntimeStatus{{UpdateTimeInSec: 1, State: model.RuntimeStateFailed}}},
	})
	require.NoError(t, err)
	stored, err := manager.GetRun(created.UUID)
	require.NoError(t, err)
	require.Len(t, stored.StateHistory, 1)
	assert.Equal(t, model.RuntimeStatePending, stored.StateHistory[0].State)
}

func TestCreateRun_KFPRuntimeValidatesInputs(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)

	_, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world","undeclared":1}`},
		},
		ExperimentId: experiment.UUID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "undeclared")

	runs, total, _, err := store.RunStore().ListRuns(&model.FilterContext{}, list.EmptyOptions(), false)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, runs)
}

func TestCreateRun_KFPRuntimeRejectsUnsupportedPipelinesAtSubmission(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	// A GPU request must be rejected, not ignored.
	looping := strings.Replace(v2SpecHelloWorld, "image: ", "resources: {accelerator: {type: nvidia.com/gpu, count: 1}}\n        image: ", 1)
	require.NotEqual(t, v2SpecHelloWorld, looping)

	_, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(looping),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: experiment.UUID,
	})
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), err)
	assert.Contains(t, err.Error(), "uses an accelerator")
	// With the task and what it needs: the executor that cannot give it.
	assert.Contains(t, err.Error(), "with the docker executor")

	_, total, _, err := store.RunStore().ListRuns(&model.FilterContext{}, list.EmptyOptions(), false)
	require.NoError(t, err)
	assert.Zero(t, total, "a rejected run is not stored")
}

// An unwritable pipeline root is rejected at submission.
func TestCreateRun_KFPRuntimeRejectsAPipelineRootItCannotWriteTo(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	artifactRoot, err := objectstore.SetLocalRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
	})
	submit := func(pipelineRoot string) error {
		_, err := manager.CreateRun(context.Background(), &model.Run{
			DisplayName: "run1",
			PipelineSpec: model.PipelineSpec{
				PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
				RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`, PipelineRoot: model.LargeText(pipelineRoot)},
			},
			ExperimentId: experiment.UUID,
		})
		return err
	}

	for root, reason := range map[string]string{
		"file://" + filepath.ToSlash(filepath.Join(t.TempDir(), "elsewhere")): "is outside the local artifact root",
		"file://" + filepath.ToSlash(artifactRoot) + "/../elsewhere":          "parent-directory segment",
		"some/directory": "parse bucket config failed",
	} {
		err := submit(root)
		require.Error(t, err, "a run with the pipeline root %q was accepted", root)
		assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), err)
		assert.Contains(t, err.Error(), "pipeline root")
		assert.Contains(t, err.Error(), reason)
	}
	_, total, _, err := store.RunStore().ListRuns(&model.FilterContext{}, list.EmptyOptions(), false)
	require.NoError(t, err)
	assert.Zero(t, total, "a rejected run is not stored")

	// A directory inside the artifact root is fine.
	require.NoError(t, submit("file://"+filepath.ToSlash(artifactRoot)+"/mine"))
}

// Recording tasks needs the run's experiment, so an experiment with unfinished
// runs cannot be deleted.
func TestDeleteExperiment_KFPRuntimeKeepsAnExperimentWhoseRunsAreNotFinished(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	ctx := context.Background()
	created, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)

	for _, state := range []model.RuntimeState{model.RuntimeStatePending, model.RuntimeStateRunning, model.RuntimeStateCancelling} {
		stored, err := store.RunStore().GetRun(created.UUID, false)
		require.NoError(t, err)
		stored.State = state
		require.NoError(t, store.RunStore().UpdateRun(stored))

		err = manager.DeleteExperiment(experiment.UUID)
		require.Error(t, err, "the experiment of a run that is %s was deleted", state)
		assert.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), err)
		assert.Contains(t, err.Error(), "1 of its runs on the KFP runtime is not finished")
		assert.Contains(t, err.Error(), created.UUID)
		_, err = manager.GetExperiment(experiment.UUID)
		require.NoError(t, err, "a refused deletion deletes nothing")
	}

	// Once its runs are over, it goes as before.
	stored, err := store.RunStore().GetRun(created.UUID, false)
	require.NoError(t, err)
	stored.State = model.RuntimeStateSucceeded
	require.NoError(t, store.RunStore().UpdateRun(stored))
	require.NoError(t, manager.DeleteExperiment(experiment.UUID))
	_, err = manager.GetExperiment(experiment.UUID)
	require.Error(t, err)
}

// The same applies when a server on Argo Workflows, sharing the database, is
// asked to delete it. Unfinished Argo runs do not block deletion.
func TestDeleteExperiment_AServerOnArgoKeepsAnExperimentWithUnfinishedKFPRuntimeRuns(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	ctx := context.Background()
	previousEngine, previousExecutor := viper.Get(common.RuntimeEngine), viper.Get(common.RuntimeExecutor)
	t.Cleanup(func() {
		viper.Set(common.RuntimeEngine, previousEngine)
		viper.Set(common.RuntimeExecutor, previousExecutor)
	})

	// Accepted by a server on the KFP runtime, and still pending.
	viper.Set(common.RuntimeEngine, common.RuntimeEngineKFP)
	viper.Set(common.RuntimeExecutor, "docker")
	created, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)

	// The deletion reaches a server on Argo Workflows.
	viper.Set(common.RuntimeEngine, common.RuntimeEngineArgo)
	viper.Set(common.RuntimeExecutor, "")
	require.False(t, common.UsesKFPRuntime())
	err = manager.DeleteExperiment(experiment.UUID)
	require.Error(t, err, "a server on Argo Workflows deleted the experiment of a run the KFP runtime has still to execute")
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), err)
	assert.Contains(t, err.Error(), created.UUID)
	_, err = manager.GetExperiment(experiment.UUID)
	require.NoError(t, err, "a refused deletion deletes nothing")

	// Once the run is over, the same server deletes the experiment.
	stored, err := store.RunStore().GetRun(created.UUID, false)
	require.NoError(t, err)
	stored.State = model.RuntimeStateSucceeded
	require.NoError(t, store.RunStore().UpdateRun(stored))
	require.NoError(t, manager.DeleteExperiment(experiment.UUID))
	_, err = manager.GetExperiment(experiment.UUID)
	require.Error(t, err)
}

// Unfinished Argo runs do not keep their experiment.
func TestDeleteExperiment_AnUnfinishedArgoRunDoesNotKeepItsExperiment(t *testing.T) {
	store, manager, run := initWithOneTimeRunV2(t)
	defer store.Close()
	stored, err := store.RunStore().GetRun(run.UUID, false)
	require.NoError(t, err)
	// Made one that is still executing, whatever the fixture left it as.
	stored.State = model.RuntimeStateRunning
	require.NoError(t, store.RunStore().UpdateRun(stored))

	require.NoError(t, manager.DeleteExperiment(run.ExperimentId))
	_, err = manager.GetExperiment(run.ExperimentId)
	require.Error(t, err)
}

// Archiving disables recurring runs through their ScheduledWorkflows, which the
// KFP runtime cannot reach. It must refuse, not crash or archive.
func TestArchiveExperiment_KFPRuntimeRefusesAnExperimentWithRecurringRuns(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	useKFPRuntime(t)
	// As the server is set up for the KFP runtime.
	manager.swfClient = nil

	err := manager.ArchiveExperiment(context.Background(), job.ExperimentId)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), err)
	assert.Contains(t, err.Error(), "recurring run")
	assert.Contains(t, err.Error(), "Argo Workflows")
	experiment, err := manager.GetExperiment(job.ExperimentId)
	require.NoError(t, err)
	assert.Equal(t, model.StorageStateAvailable, experiment.StorageState, "the experiment was archived with its recurring run still enabled")
	stored, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	assert.True(t, stored.Enabled)
}

// Without recurring runs, archiving works.
func TestArchiveExperiment_KFPRuntimeArchivesAnExperimentWithoutRecurringRuns(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	manager.swfClient = nil

	require.NoError(t, manager.ArchiveExperiment(context.Background(), experiment.UUID))
	archived, err := manager.GetExperiment(experiment.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.StorageStateArchived, archived.StorageState)
}

func TestCreateRun_KFPRuntimeRecordsAWorkspaceRequest(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	ctx := context.Background()

	// Workspace requests are in the platform spec, not the stored job.
	manifest := v2SpecHelloWorld + "\n---\nplatforms:\n  kubernetes:\n    pipelineConfig:\n      workspace:\n        size: 1Gi\n"
	withWorkspace, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:  "with workspace",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(manifest), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)
	provisioner, reference, err := store.RuntimeStore().Workspace(withWorkspace.UUID)
	require.NoError(t, err)
	assert.Equal(t, "host-directory", provisioner)
	assert.Empty(t, reference, "nothing is provisioned before the run executes")

	// The run holds the only reference to its workspace.
	stored, err := store.RunStore().GetRun(withWorkspace.UUID, false)
	require.NoError(t, err)
	stored.State = model.RuntimeStateSucceeded
	require.NoError(t, store.RunStore().UpdateRun(stored))
	require.NoError(t, store.RuntimeStore().SetWorkspaceReference(withWorkspace.UUID, `{"Provisioner":"host-directory"}`))
	err = manager.DeleteRun(ctx, withWorkspace.UUID)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), err)
	assert.Contains(t, err.Error(), "its workspace has not been deleted yet")

	require.NoError(t, store.RuntimeStore().SetWorkspaceReference(withWorkspace.UUID, ""))
	require.NoError(t, manager.DeleteRun(ctx, withWorkspace.UUID))
}

func TestCreateRun_KFPRuntimeRejectsRecurringRuns(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)

	_, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName:    "run1",
		RecurringRunId: "job-1",
		PipelineSpec:   model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld)},
		ExperimentId:   experiment.UUID,
	})
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), err)
}

func TestTerminateRun_KFPRuntimeRecordsTheRequestWithoutAWorkflow(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	created, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)

	require.NoError(t, manager.TerminateRun(context.Background(), created.UUID))

	stored, err := manager.GetRun(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCancelling, stored.State, "the worker carries the request out")
}

// A server cannot stop or delete the other engine's runs.
func TestRuns_AreStoppedAndDeletedOnlyByTheirOwnEngine(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	ctx := context.Background()
	newRun := func(name string) *model.Run {
		created, err := manager.CreateRun(ctx, &model.Run{
			UUID:         util.NewDeterministicUUID(name),
			DisplayName:  name,
			PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
			ExperimentId: experiment.UUID,
		})
		require.NoError(t, err)
		return created
	}
	refused := func(err error, reason string) {
		t.Helper()
		require.Error(t, err)
		assert.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), err)
		assert.Contains(t, err.Error(), reason)
	}

	onArgo := newRun("on argo")
	useKFPRuntime(t)
	onRuntime := newRun("on the runtime")
	owned, err := store.RuntimeStore().Owns(onRuntime.UUID)
	require.NoError(t, err)
	require.True(t, owned, "a run is registered with the runtime when it is created")

	// The runtime's server leaves Argo's run alone.
	refused(manager.TerminateRun(ctx, onArgo.UUID), "created for Argo Workflows")
	refused(manager.DeleteRun(ctx, onArgo.UUID), "created for Argo Workflows")
	stored, err := manager.GetRun(onArgo.UUID)
	require.NoError(t, err)
	assert.NotEqual(t, model.RuntimeStateCancelling, stored.State, "no stop request is recorded for a run this server cannot stop")

	// And after the server was restarted for Argo, it leaves the runtime's.
	viper.Set(common.RuntimeEngine, common.RuntimeEngineArgo)
	viper.Set(common.RuntimeExecutor, "")
	refused(manager.TerminateRun(ctx, onRuntime.UUID), "created on the KFP runtime")
	refused(manager.DeleteRun(ctx, onRuntime.UUID), "created on the KFP runtime")
	stored, err = manager.GetRun(onRuntime.UUID)
	require.NoError(t, err, "the run and its cleanup guards are still there")
	assert.Equal(t, model.RuntimeStatePending, stored.State)

	// Each engine still handles its own.
	require.NoError(t, manager.TerminateRun(ctx, onArgo.UUID))
	viper.Set(common.RuntimeEngine, common.RuntimeEngineKFP)
	viper.Set(common.RuntimeExecutor, "docker")
	require.NoError(t, manager.TerminateRun(ctx, onRuntime.UUID))
}

// A database that never ran the KFP runtime has no tables for it.
func TestArgoServer_WorksWithoutRuntimeTables(t *testing.T) {
	store, _, experiment := initWithExperiment(t)
	defer store.Close()
	for _, table := range []string{"runtime_runs", "runtime_tasks"} {
		_, err := store.DB().Exec("DROP TABLE " + table)
		require.NoError(t, err)
	}
	manager := NewResourceManager(store, &ResourceManagerOptions{})
	ctx := context.Background()
	created, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)

	require.NoError(t, manager.TerminateRun(ctx, created.UUID))
	require.NoError(t, manager.DeleteRun(ctx, created.UUID))
	require.NoError(t, manager.DeleteExperiment(experiment.UUID))
}

func TestDeleteRun_KFPRuntimeWaitsForTheRunToBeSettled(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	ctx := context.Background()
	created, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)

	// Still pending: its workloads could start at any moment.
	err = manager.DeleteRun(ctx, created.UUID)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), err)
	assert.Contains(t, err.Error(), "has not finished")

	// Finished, but one attempt's workload has not been cleaned up yet.
	stored, err := store.RunStore().GetRun(created.UUID, false)
	require.NoError(t, err)
	stored.State = model.RuntimeStateFailed
	require.NoError(t, store.RunStore().UpdateRun(stored))
	runtimeStore := store.RuntimeStore()
	_, err = runtimeStore.ClaimRun(created.UUID, "docker")
	require.NoError(t, err)
	require.NoError(t, runtimeStore.StartAttempt(created.UUID, "task-1", "attempt-1", 0, "{}", time.Time{}))
	err = manager.DeleteRun(ctx, created.UUID)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), err)
	assert.Contains(t, err.Error(), "still have a workload to stop or clean up")
	_, err = manager.GetRun(created.UUID)
	require.NoError(t, err, "a refused deletion deletes nothing")

	require.NoError(t, runtimeStore.FinishAttempt("task-1", "attempt-1"))
	require.NoError(t, manager.DeleteRun(ctx, created.UUID))
	_, err = manager.GetRun(created.UUID)
	require.Error(t, err)
	// The runtime's own record of the run is gone too.
	owned, err := runtimeStore.Owns(created.UUID)
	require.NoError(t, err)
	assert.False(t, owned)
}

// failWrites makes writes to the runs table fail until the returned function is
// called.
func failWrites(t *testing.T, store *FakeClientManager, operation string) func() {
	t.Helper()
	_, err := store.DB().Exec("CREATE TRIGGER fail_run_write BEFORE " + operation + " ON run_details BEGIN SELECT RAISE(ABORT, 'the disk is full'); END")
	require.NoError(t, err)
	return func() {
		_, err := store.DB().Exec("DROP TRIGGER fail_run_write")
		require.NoError(t, err)
	}
}

// A run and its runtime record are written and deleted together. A run without
// one is taken for an Argo run.
func TestKFPRuntimeRun_AndItsRuntimeRecordExistTogetherOrNotAtAll(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	ctx := context.Background()
	run := func() *model.Run {
		return &model.Run{
			DisplayName:  "run1",
			PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
			ExperimentId: experiment.UUID,
		}
	}
	records := func() int {
		var count int
		require.NoError(t, store.DB().QueryRow("SELECT COUNT(*) FROM runtime_runs").Scan(&count))
		return count
	}

	// The run cannot be stored: no record is left behind for it.
	restore := failWrites(t, store, "INSERT")
	_, err := manager.CreateRun(ctx, run())
	require.ErrorContains(t, err, "the disk is full")
	assert.Zero(t, records(), "a runtime record was left for a run that does not exist")
	restore()

	created, err := manager.CreateRun(ctx, run())
	require.NoError(t, err)
	require.Equal(t, 1, records())
	stored, err := store.RunStore().GetRun(created.UUID, false)
	require.NoError(t, err)
	stored.State = model.RuntimeStateFailed
	require.NoError(t, store.RunStore().UpdateRun(stored))

	// The failed deletion keeps the runtime record.
	restore = failWrites(t, store, "DELETE")
	err = manager.DeleteRun(ctx, created.UUID)
	require.ErrorContains(t, err, "the disk is full")
	_, err = manager.GetRun(created.UUID)
	require.NoError(t, err)
	owned, err := store.RuntimeStore().Owns(created.UUID)
	require.NoError(t, err)
	assert.True(t, owned, "the run lost its runtime record and would be taken for one of Argo Workflows")
	restore()

	require.NoError(t, manager.DeleteRun(ctx, created.UUID), "deleting again on the same server works")
	_, err = manager.GetRun(created.UUID)
	require.Error(t, err)
	assert.Zero(t, records())
}

// Another server can enable the KFP runtime on the database while this one runs.
func TestArgoServer_FindsRuntimeTablesCreatedAfterItStarted(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	ctx := context.Background()
	useKFPRuntime(t)
	created, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)
	viper.Set(common.RuntimeEngine, common.RuntimeEngineArgo)
	viper.Set(common.RuntimeExecutor, "")
	rename := func(from, to string) {
		_, err := store.DB().Exec("ALTER TABLE " + from + " RENAME TO " + to)
		require.NoError(t, err)
	}
	rename("runtime_runs", "later_runs")
	rename("runtime_tasks", "later_tasks")
	argo := NewResourceManager(store, &ResourceManagerOptions{})
	rename("later_runs", "runtime_runs")
	rename("later_tasks", "runtime_tasks")

	require.ErrorContains(t, argo.TerminateRun(ctx, created.UUID), "created on the KFP runtime")
	require.ErrorContains(t, argo.DeleteRun(ctx, created.UUID), "created on the KFP runtime")
	require.Error(t, argo.DeleteExperiment(experiment.UUID), "an experiment was deleted under an unfinished run")
	stored, err := argo.GetRun(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStatePending, stored.State)
}
