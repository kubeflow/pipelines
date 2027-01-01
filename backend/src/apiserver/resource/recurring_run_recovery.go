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
	"fmt"
	"strconv"
	"strings"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/template"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

// validateRecurringRunReportID keeps a report from creating a run under the ID
// of a scheduled tick that its recurring run does not hold. In multi-user mode
// name-based run IDs are reserved for ticks claimed through the API, and the
// run ID label of a Workflow is editable by namespace users. Such an ID is
// therefore accepted only for the tick this recurring run claimed last.
//
// Release 2.17 derived the ID of a scheduled run from its recurring run ID and
// the run name, which it recorded on the Workflow. Such an execution can still
// be in flight after an upgrade, so that form is accepted as well. The name is
// editable too, but it only selects an ID under this recurring run's own
// prefix, and names in the tick form stay reserved for claimed ticks.
func (r *ResourceManager) validateRecurringRunReportID(jobID, runID, reportedRunName string) error {
	if !common.IsMultiUserMode() || !util.IsDeterministicUUID(runID) {
		return nil
	}
	if reportedRunName != "" && !strings.HasPrefix(reportedRunName, "tick/") &&
		runID == util.NewDeterministicUUID(jobID+"/"+reportedRunName) {
		return nil
	}
	claim, err := r.jobStore.GetRecurringRunState(jobID)
	if err != nil {
		return err
	}
	if claim.LastRunIndex <= 0 || runID != util.NewDeterministicUUID(jobID+"/tick/"+strconv.FormatInt(claim.LastRunIndex, 10)) {
		r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
		return util.NewInvalidInputError(
			"Failed to report workflow: run ID is not the claimed tick of its recurring run")
	}
	return nil
}

// A report can insert the run before CreateRun does. Preserve the source already
// selected for this execution rather than resolving the schedule's latest again.
func (r *ResourceManager) recurringRunReportPipelineSpec(job *model.Job, execution util.ExecutionSpec, runID string) (model.PipelineSpec, error) {
	source := job.PipelineSpec
	if !common.IsMultiUserMode() {
		if _, apiCreated := execution.ExecutionObjectMeta().Annotations[recurringRunPipelineVersionAnnotation]; apiCreated {
			config, err := recurringRunRuntimeConfigSnapshot(execution)
			if err != nil {
				return model.PipelineSpec{}, err
			}
			if config != nil {
				source.RuntimeConfig = *config
			}
		}
	}
	// Inline schedules already retain their source in the authorized job.
	if source.PipelineId == "" && source.PipelineVersionId == "" {
		return source, nil
	}
	selectedVersion := ""
	if common.IsMultiUserMode() && source.PipelineVersionId == "" {
		claim, err := r.jobStore.GetRecurringRunState(job.UUID)
		if err != nil {
			return source, err
		}
		if claim.LastRunIndex > 0 && runID == util.NewDeterministicUUID(job.UUID+"/tick/"+strconv.FormatInt(claim.LastRunIndex, 10)) {
			selectedVersion = claim.PipelineVersionID
		}
	} else if !common.IsMultiUserMode() {
		selectedVersion = execution.ExecutionObjectMeta().Annotations[recurringRunPipelineVersionAnnotation]
	}
	if selectedVersion != "" {
		if source.PipelineVersionId != "" && source.PipelineVersionId != selectedVersion {
			return source, util.NewInvalidInputError("Cannot recover recurring run %s: selected pipeline version differs from its pinned schedule", runID)
		}
		source.PipelineVersionId = selectedVersion
	}
	if source.PipelineVersionId == "" {
		return source, util.NewFailedPreconditionError(fmt.Errorf("selected pipeline version is missing"),
			"Cannot recover recurring run %s without its exact pipeline version; allow the creating request to persist or restore the selected version metadata", runID)
	}
	if source.PipelineSpecManifest != "" {
		return source, nil
	}
	version, err := r.GetPipelineVersion(source.PipelineVersionId)
	if err != nil {
		return source, util.Wrapf(err, "Failed to restore the selected pipeline source for recurring run %s", runID)
	}
	if source.PipelineId != "" && version.PipelineId != source.PipelineId {
		return source, util.NewInvalidInputError("Cannot recover recurring run %s: selected pipeline version belongs to a different pipeline", runID)
	}
	if version.PipelineSpec == "" {
		return source, util.NewFailedPreconditionError(fmt.Errorf("selected pipeline manifest is missing"),
			"Restore the manifest of pipeline version %s before recovering recurring run %s", version.UUID, runID)
	}
	// CreateRun stores the manifest with the recurring run's enable_caching
	// override applied, so a recovered run must store the same manifest.
	manifest, err := (template.TemplateOptions{StoredSpec: true}).ApplyCachingOverride([]byte(version.PipelineSpec), source.EnableCaching)
	if err != nil {
		return source, util.Wrapf(err, "Failed to restore the selected pipeline source for recurring run %s", runID)
	}
	source.PipelineId = version.PipelineId
	source.PipelineName = version.Name
	source.PipelineSpecManifest = model.LargeText(manifest)
	source.WorkflowSpecManifest = ""
	return source, nil
}
