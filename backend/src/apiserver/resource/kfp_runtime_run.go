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
	"fmt"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/template"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/coordinator"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/executors"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/workspace"
	"google.golang.org/protobuf/encoding/protojson"
)

// createKFPRuntimeRun stores a run for the KFP-owned runtime.
// Nothing is submitted here: inserting the pending run is what makes it
// available to a runtime worker, which finds unfinished runs in the database.
func (r *ResourceManager) createKFPRuntimeRun(run *model.Run, tmpl template.Template, options template.RunWorkflowOptions) (*model.Run, error) {
	job, err := tmpl.PipelineJob(run, options)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a run due to invalid pipeline inputs")
	}
	// The worker repeats this check before executing, in case the stored job
	// outlives the server version that accepted it.
	platform := tmpl.PlatformSpec()
	capabilities, err := executors.Capabilities(common.GetRuntimeExecutor())
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create a run")
	}
	if err := coordinator.Validate(job, platform, capabilities); err != nil {
		// The error names the task, what it needs and what to do instead.
		return nil, util.NewInvalidInputErrorWithDetails(err, fmt.Sprintf("Failed to create a run on the KFP runtime with the %s executor", common.GetRuntimeExecutor()))
	}
	// A root of the run's own that nothing can be written under: every task
	// would execute, and then have nowhere to publish its outputs or its
	// log. The server's default root is checked when the worker starts.
	if pipelineRoot := job.GetRuntimeConfig().GetGcsOutputDirectory(); pipelineRoot != "" {
		if err := objectstore.CheckRoot(pipelineRoot); err != nil {
			return nil, util.NewInvalidInputErrorWithDetails(err, "Failed to create a run: its pipeline root cannot be used")
		}
	}
	manifest, err := protojson.Marshal(job)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to serialize the pipeline job of run %s", run.UUID)
	}
	if run.Namespace == "" {
		run.Namespace = common.GetPodNamespace()
	}
	// There is no Kubernetes object to name the run after.
	run.K8SName = run.UUID
	// The worker executes this validated job; an Argo-backed run stores its
	// Workflow in the same column.
	run.PipelineRuntimeManifest = model.LargeText(manifest)
	if run.ScheduledAtInSec == 0 {
		run.ScheduledAtInSec = run.CreatedAtInSec
	}
	run.State = model.RuntimeStatePending
	run.Conditions = string(run.State.ToExecutionPhase())

	// The run is the KFP runtime's from the moment it exists: its runtime
	// record is written with it. Only such a run is picked up by the
	// runtime's worker, and only it is stopped and deleted the runtime's
	// way, whatever the server that handles the request is configured with
	// by then. The record also carries the workspace request, so that no
	// worker executes the run without knowing that its tasks expect one;
	// the stored job does not carry the platform spec.
	workspaceProvisioner := ""
	if platform.GetPlatforms()["kubernetes"].GetPipelineConfig().GetWorkspace() != nil {
		workspaceProvisioner = workspace.HostDirectoryType
	}
	newRun, err := r.runStore.CreateRuntimeRun(run, workspaceProvisioner)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a run")
	}
	if err := r.experimentStore.SetLastRunTimestamp(newRun); err != nil {
		return nil, util.Wrap(err, fmt.Sprintf("Failed to set last run timestamp on experiment %s for run %s", newRun.ExperimentId, newRun.UUID))
	}
	return newRun, nil
}

// runEngine says which engine a run belongs to and whether this server can
// act on it. A run stays with the engine it was created for: a server that
// was since configured for the other one has no means to stop the run's
// workloads or to clean up after them, and must not pretend to.
//
// It returns true for a run of the KFP runtime, false for one of Argo
// Workflows, and an error when this server is configured for the other
// engine.
func (r *ResourceManager) runEngine(run *model.Run, operation string) (bool, error) {
	owned := false
	if r.runtimeStore != nil {
		var err error
		if owned, err = r.runtimeStore.Owns(run.UUID); err != nil {
			return false, util.NewInternalServerError(err, "Failed to %s run %s", operation, run.UUID)
		}
	}
	switch {
	case owned && !common.UsesKFPRuntime():
		return false, util.NewFailedPreconditionError(
			fmt.Errorf("run %s belongs to the KFP runtime", run.UUID),
			"Failed to %s run %s: it was created on the KFP runtime, and this server runs pipelines on Argo Workflows. Use a server configured with %s=%s", operation, run.UUID, common.RuntimeEngine, common.RuntimeEngineKFP)
	case !owned && common.UsesKFPRuntime():
		return false, util.NewFailedPreconditionError(
			fmt.Errorf("run %s does not belong to the KFP runtime", run.UUID),
			"Failed to %s run %s: it was created for Argo Workflows, and this server runs pipelines on the KFP runtime (%s=%s). Use a server without that setting", operation, run.UUID, common.RuntimeEngine, common.RuntimeEngineKFP)
	}
	return owned, nil
}

// deleteKFPRuntimeRun deletes a run of the KFP runtime, once nothing of it is
// still executing or awaiting cleanup. Deleting earlier would lose the only
// record of a workload that may still be running.
//
// The conditions are checked before the deleting transaction, not in it. For
// a run that has finished they only ever become true: no attempt is added to
// it, and its workspace is only released.
func (r *ResourceManager) deleteKFPRuntimeRun(run *model.Run) error {
	switch run.State {
	case model.RuntimeStateSucceeded, model.RuntimeStateFailed, model.RuntimeStateCanceled, model.RuntimeStateSkipped:
	default:
		return util.NewFailedPreconditionError(
			fmt.Errorf("run %s is %s", run.UUID, run.State),
			"Failed to delete run %s: it has not finished. Terminate it and wait for it to stop, then delete it", run.UUID)
	}
	if r.runtimeStore != nil {
		attempts, err := r.runtimeStore.ListAttempts(run.UUID)
		if err != nil {
			return util.NewInternalServerError(err, "Failed to delete run %s", run.UUID)
		}
		if len(attempts) > 0 {
			return util.NewFailedPreconditionError(
				fmt.Errorf("run %s has %d attempts awaiting cleanup", run.UUID, len(attempts)),
				"Failed to delete run %s: %d of its tasks still have a workload to stop or clean up. Check that the executor's backend is reachable, restart the server to retry the cleanup, then delete the run", run.UUID, len(attempts))
		}
		_, workspaceReference, err := r.runtimeStore.Workspace(run.UUID)
		if err != nil {
			return util.NewInternalServerError(err, "Failed to delete run %s", run.UUID)
		}
		if workspaceReference != "" {
			return util.NewFailedPreconditionError(
				fmt.Errorf("run %s has a workspace awaiting cleanup", run.UUID),
				"Failed to delete run %s: its workspace has not been deleted yet. Restart the server to retry the cleanup, then delete the run", run.UUID)
		}
	}
	// The run and its runtime record go together or not at all.
	if err := r.runStore.DeleteRuntimeRun(run.UUID); err != nil {
		return util.Wrapf(err, "Failed to delete a run %v", run.UUID)
	}
	return nil
}
