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

package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// fakeProvisioner records calls to a workspace provisioner.
type fakeProvisioner struct {
	mutex       sync.Mutex
	provisioned []string
	attached    []string
	cleaned     []string
	cleanupErr  error
	// onCleanup, when set, is called as each cleanup begins.
	onCleanup func()
}

func (p *fakeProvisioner) Type() string { return "fake-directory" }

func (p *fakeProvisioner) Provision(_ context.Context, request runtime.WorkspaceRequest) (runtime.WorkspaceReference, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.provisioned = append(p.provisioned, request.RunID)
	return runtime.WorkspaceReference{Provisioner: p.Type(), Version: 1, Data: json.RawMessage(`"` + request.RunID + `"`)}, nil
}

func (p *fakeProvisioner) ResolveAttachment(_ context.Context, reference runtime.WorkspaceReference, target runtime.ExecutionTarget) (runtime.WorkspaceAttachment, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.attached = append(p.attached, target.Executor)
	return runtime.WorkspaceAttachment{Provisioner: p.Type(), Version: 1, Data: reference.Data}, nil
}

func (p *fakeProvisioner) Cleanup(_ context.Context, reference runtime.WorkspaceReference) error {
	if p.onCleanup != nil {
		p.onCleanup()
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.cleanupErr != nil {
		return p.cleanupErr
	}
	p.cleaned = append(p.cleaned, string(reference.Data))
	return nil
}

// workspacePipeline tells its first task where the workspace is; the second
// does not use it.
var workspacePipeline = strings.NewReplacer(
	"    outputDefinitions:\n      parameters:\n        rows: {parameterType: NUMBER_INTEGER}\n  comp-consume:",
	"    inputDefinitions:\n      parameters:\n        location: {parameterType: STRING}\n    outputDefinitions:\n      parameters:\n        rows: {parameterType: NUMBER_INTEGER}\n  comp-consume:",
	"        componentRef: {name: comp-produce}\n",
	"        componentRef: {name: comp-produce}\n        inputs:\n          parameters:\n            location:\n              runtimeValue: {constant: \"{{$.workspace_path}}/data\"}\n",
).Replace(twoStepPipeline)

// newWorkspaceFixture returns a fixture whose run requests a workspace if
// requested.
func newWorkspaceFixture(t *testing.T, requested bool) (*fixture, *fakeProvisioner) {
	t.Helper()
	require.Contains(t, workspacePipeline, "{{$.workspace_path}}/data")
	provisioner := &fakeProvisioner{}
	f := newFixtureForJob(t, jobFromYAML(t, workspacePipeline), func(_ *fakeExecutor, options *Options) {
		options.WorkspaceProvisioners = []runtime.WorkspaceProvisionerPlugin{provisioner}
	})
	if requested {
		f.runs.workspaceProvisioner = provisioner.Type()
	}
	f.executor.behaviors["produce"] = succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})
	f.executor.behaviors["consume"] = succeedWith(nil)
	return f, provisioner
}

// submittedFor returns the request submitted for the task that runs command.
func submittedFor(t *testing.T, f *fixture, command string) runtime.TaskExecutionRequest {
	t.Helper()
	for _, request := range f.executor.submitted {
		if request.Container.GetCommand()[0] == command {
			return request
		}
	}
	t.Fatalf("nothing was submitted for %q", command)
	return runtime.TaskExecutionRequest{}
}

func TestWorkspace_IsProvisionedAttachedWhereUsedAndCleanedUp(t *testing.T) {
	f, provisioner := newWorkspaceFixture(t, true)
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions)

	assert.Equal(t, []string{"run-1"}, provisioner.provisioned)
	produce, consume := submittedFor(t, f, "produce"), submittedFor(t, f, "consume")
	// The path is the same for every executor, which maps it to a mount or
	// directory.
	assert.Equal(t, "/kfp-workspace/data", produce.ExecutorInput.GetInputs().GetParameterValues()["location"].GetStringValue())
	require.NotNil(t, produce.Workspace)
	assert.Equal(t, "fake-directory", produce.Workspace.Provisioner)
	assert.JSONEq(t, `"run-1"`, string(produce.Workspace.Data))
	assert.Equal(t, []string{"fake"}, provisioner.attached)
	assert.Nil(t, consume.Workspace, "only tasks that use the workspace are given it")

	// The run is over: the workspace is gone and nothing refers to it.
	assert.Equal(t, []string{`"run-1"`}, provisioner.cleaned)
	assert.Empty(t, f.runs.workspaceReference)
}

// The workspace's location depends on the executor, so parameters naming it
// must reach it as placeholders.
func TestWorkspace_ArgumentsThatNameItAreLeftForTheExecutor(t *testing.T) {
	pipeline := strings.Replace(workspacePipeline,
		"container: {image: produce, command: [produce]}",
		`container:
        image: produce
        command: [produce]
        args:
        - "{{$.inputs.parameters['location']}}"
        - '{"Concat": ["--in=", "{{$.inputs.parameters[''location'']}}", "/part"]}'
        - "{{$.outputs.parameters['rows'].output_file}}"`, 1)
	require.NotEqual(t, workspacePipeline, pipeline, "the test pipeline was not derived")
	provisioner := &fakeProvisioner{}
	f := newFixtureForJob(t, jobFromYAML(t, pipeline), func(_ *fakeExecutor, options *Options) {
		options.WorkspaceProvisioners = []runtime.WorkspaceProvisionerPlugin{provisioner}
	})
	f.runs.workspaceProvisioner = provisioner.Type()
	f.executor.behaviors["produce"] = succeedWith(map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)})
	f.executor.behaviors["consume"] = succeedWith(nil)

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions)

	produce := submittedFor(t, f, "produce")
	assert.Equal(t, []string{
		"{{$.inputs.parameters['location']}}",
		"--in={{$.inputs.parameters['location']}}/part",
		"{{$.outputs.parameters['rows'].output_file}}",
	}, produce.Container.GetArgs())
	// The input holds the container path, for the executor to translate.
	assert.Equal(t, "/kfp-workspace/data", produce.ExecutorInput.GetInputs().GetParameterValues()["location"].GetStringValue())
}

// The workspace is deleted before the run is recorded as over, because a
// finished run must be deletable.
func TestWorkspace_IsGoneBeforeTheRunIsRecordedAsOver(t *testing.T) {
	f, provisioner := newWorkspaceFixture(t, true)
	var recordedAtCleanup []string
	provisioner.onCleanup = func() { recordedAtCleanup = f.transitions() }

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING"}, recordedAtCleanup, "the run was recorded as over while its workspace still existed")
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.transitions())
}

// Also for a run stopped before its first task.
func TestWorkspace_IsGoneBeforeARunStoppedEarlyIsRecordedAsCanceled(t *testing.T) {
	f, provisioner := newWorkspaceFixture(t, true)
	f.runs.cancelRequested.Store(true)
	var recordedAtCleanup []string
	provisioner.onCleanup = func() { recordedAtCleanup = f.transitions() }

	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	assert.Equal(t, []string{"RUNNING"}, recordedAtCleanup, "the run was recorded as canceled while its workspace still existed")
	transitions := f.transitions()
	require.Len(t, transitions, 2)
	assert.True(t, strings.HasPrefix(transitions[1], "CANCELED"))
	assert.Equal(t, []string{`"run-1"`}, provisioner.cleaned)
	assert.Empty(t, f.executor.submitted)
}

// The workspace is kept while a workload may still use it, until the attempt is
// settled.
func TestWorkspace_IsKeptWhileAWorkloadMayStillRun(t *testing.T) {
	ctx := context.Background()
	f, provisioner := newWorkspaceFixture(t, true)
	// The launch's answer is lost, and the workload cannot be found.
	f.executor.answersLost = map[string]bool{"produce": true}
	f.executor.cannotLocate = true

	done := make(chan error, 1)
	go func() { done <- f.coordinator.Execute(ctx, "run-1") }()

	// The executor is asked repeatedly, and the run has no outcome.
	require.Eventually(t, func() bool {
		f.executor.mutex.Lock()
		defer f.executor.mutex.Unlock()
		return len(f.executor.recovered) >= 3
	}, 10*time.Second, time.Millisecond)
	assert.Equal(t, []string{"RUNNING"}, f.transitions(), "the run was given an outcome while its workload may run")

	// Stopping the run cannot be confirmed either.
	f.runs.cancelRequested.Store(true)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the stopped run did not end")
	}

	transitions := f.transitions()
	require.Len(t, transitions, 2)
	assert.True(t, strings.HasPrefix(transitions[1], "CANCELED"), transitions[1])
	assert.Len(t, f.runs.attempts, 1, "the attempt of a workload that may run is kept")
	assert.Empty(t, provisioner.cleaned, "the workspace was deleted under a workload that may still be running")
	assert.NotEmpty(t, f.runs.workspaceReference)

	// Settling does not delete it either while the workload cannot be found.
	_, err := f.coordinator.Settle(ctx, "run-1")
	require.Error(t, err)
	assert.Empty(t, provisioner.cleaned)

	// Once the backend answers, the workload stops and the workspace goes.
	f.executor.mutex.Lock()
	f.executor.cannotLocate = false
	f.executor.mutex.Unlock()
	released, err := f.coordinator.Settle(ctx, "run-1")
	require.NoError(t, err)
	assert.Equal(t, 1, released)
	assert.Equal(t, []string{`"run-1"`}, provisioner.cleaned)
	assert.Empty(t, f.runs.workspaceReference)
}

func TestWorkspace_IsCleanedUpAfterAFailedRun(t *testing.T) {
	f, provisioner := newWorkspaceFixture(t, true)
	f.executor.behaviors["produce"] = fails("exit 1")
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	require.Len(t, f.runs.transitions, 2)
	assert.True(t, strings.HasPrefix(f.runs.transitions[1], "FAILED"))
	assert.Equal(t, []string{`"run-1"`}, provisioner.cleaned)
	assert.Empty(t, f.runs.workspaceReference)
}

func TestWorkspace_AFailedCleanupKeepsTheReferenceForARetry(t *testing.T) {
	ctx := context.Background()
	f, provisioner := newWorkspaceFixture(t, true)
	provisioner.cleanupErr = errors.New("device busy")

	require.NoError(t, f.coordinator.Execute(ctx, "run-1"))
	// The run's outcome does not depend on the cleanup.
	assert.Equal(t, []string{"RUNNING", "SUCCEEDED"}, f.runs.transitions)
	assert.NotEmpty(t, f.runs.workspaceReference, "what was not cleaned up must stay findable")

	require.ErrorContains(t, f.coordinator.ReleaseWorkspace(ctx, "run-1"), "device busy")
	provisioner.cleanupErr = nil
	require.NoError(t, f.coordinator.ReleaseWorkspace(ctx, "run-1"))
	assert.Equal(t, []string{`"run-1"`}, provisioner.cleaned)
	assert.Empty(t, f.runs.workspaceReference)
	// Releasing again finds nothing to do.
	require.NoError(t, f.coordinator.ReleaseWorkspace(ctx, "run-1"))
	assert.Len(t, provisioner.cleaned, 1)
}

func TestWorkspace_ATaskThatUsesOneFailsWhenThePipelineHasNone(t *testing.T) {
	f, provisioner := newWorkspaceFixture(t, false)
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	require.Len(t, f.runs.transitions, 2)
	assert.Contains(t, f.runs.transitions[1], "FAILED")
	assert.Contains(t, f.runs.transitions[1], "the pipeline does not configure one")
	assert.Empty(t, f.executor.submitted, "the task must not run without the workspace it expects")
	assert.Empty(t, provisioner.provisioned)
	tasks := f.tasks(t)
	assert.Equal(t, apiv2.PipelineTask_FAILED, tasks["produce"].GetState())
}

func TestWorkspace_TheExecutorMustSupportTheProvisioner(t *testing.T) {
	provisioner := &fakeProvisioner{}
	f := newFixtureForJob(t, jobFromYAML(t, workspacePipeline), func(executor *fakeExecutor, options *Options) {
		options.WorkspaceProvisioners = []runtime.WorkspaceProvisionerPlugin{provisioner}
		executor.capabilities = &runtime.ExecutorCapabilities{SupportsContainers: true}
	})
	f.runs.workspaceProvisioner = provisioner.Type()
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))

	require.Len(t, f.runs.transitions, 2)
	assert.Contains(t, f.runs.transitions[1], `FAILED: the pipeline requests a workspace, but the fake executor cannot use a "fake-directory" workspace`)
	assert.Empty(t, provisioner.provisioned)
	assert.Empty(t, f.executor.submitted)

	// A provisioner this worker does not have is reported the same way.
	f = newFixtureForJob(t, jobFromYAML(t, workspacePipeline), nil)
	f.runs.workspaceProvisioner = "fake-directory"
	require.NoError(t, f.coordinator.Execute(context.Background(), "run-1"))
	assert.Contains(t, f.runs.transitions[1], `this worker has no "fake-directory" workspace provisioner configured`)
}

func TestValidate_AcceptsAWorkspaceTheExecutorCanUse(t *testing.T) {
	platform := func(config *pipelinespec.PipelineConfig) *pipelinespec.PlatformSpec {
		return &pipelinespec.PlatformSpec{Platforms: map[string]*pipelinespec.SinglePlatformSpec{"kubernetes": {PipelineConfig: config}}}
	}
	workspace := &pipelinespec.WorkspaceConfig{Size: "1Gi"}
	job := jobFromYAML(t, workspacePipeline)

	require.NoError(t, Validate(job, platform(&pipelinespec.PipelineConfig{Workspace: workspace}), fullCapabilities))

	err := Validate(job, platform(&pipelinespec.PipelineConfig{Workspace: workspace}), runtime.ExecutorCapabilities{SupportsContainers: true})
	require.ErrorContains(t, err, `task "(pipeline)" uses a workspace`)

	// Settings of the Argo Workflow object have no equivalent here.
	err = Validate(job, platform(&pipelinespec.PipelineConfig{Workspace: workspace, ResourceTtlOnCompletion: 60}), fullCapabilities)
	require.ErrorContains(t, err, "pipeline-level settings of the Argo Workflow")
}
