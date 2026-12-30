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
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	recurringRunPipelineVersionAnnotation = "pipelines.kubeflow.org/recurring-run-pipeline-version-id"
	recurringRunRuntimeConfigParameter    = "kfp-recurring-run-runtime-config"
	// The workflow already carries the driver's inputs. Limit the optional
	// recovery copy so large submissions do not double the object size.
	maxRecurringRunSnapshotBytes = 16 * 1024
)

// recurringRunExecutionName names a scheduled run's workflow after its run ID,
// so a retried tick finds the workflow it already created.
func recurringRunExecutionName(runID string) string {
	return "run-" + util.NewDeterministicUUID(runID)
}

// prepareRecurringRunExecution names a scheduled run's workflow and records
// the inputs its recovery needs. Other runs are left unchanged.
func prepareRecurringRunExecution(run *model.Run, execution util.ExecutionSpec) error {
	if run.RecurringRunId == "" {
		return nil
	}
	execution.SetExecutionName(recurringRunExecutionName(run.UUID))
	// The first workflow report can precede the run insert. Record the
	// selected version so recovery never resolves a newer default version.
	execution.SetAnnotations(recurringRunPipelineVersionAnnotation, run.PipelineVersionId)
	if !common.IsMultiUserMode() {
		config, err := json.Marshal(run.RuntimeConfig)
		if err != nil {
			return util.Wrap(err, "Failed to preserve recurring-run runtime config")
		}
		// Arguments avoid the annotation size limit; base64 keeps template
		// substitution from modifying the submitted parameter strings.
		if base64.StdEncoding.EncodedLen(len(config)) <= maxRecurringRunSnapshotBytes {
			execution.SetSpecParameter(recurringRunRuntimeConfigParameter, base64.StdEncoding.EncodeToString(config))
		}
	}
	return nil
}

// createRunExecution uses Kubernetes name uniqueness to arbitrate concurrent
// recurring-run submissions before either request has persisted its run.
// The boolean reports whether this request created the execution.
func (r *ResourceManager) createRunExecution(ctx context.Context, run *model.Run, execution util.ExecutionSpec) (util.ExecutionSpec, bool, error) {
	if err := prepareRecurringRunExecution(run, execution); err != nil {
		return nil, false, err
	}
	client := r.getWorkflowClient(execution.ExecutionNamespace())
	created, err := client.Create(ctx, execution, metav1.CreateOptions{})
	if err == nil {
		return created, true, nil
	}
	if run.RecurringRunId == "" || !apierrors.IsAlreadyExists(err) {
		return nil, false, err
	}
	existing, getErr := client.Get(ctx, execution.ExecutionName(), metav1.GetOptions{})
	if getErr != nil {
		// Keep AlreadyExists in the chain: the Workflow exists, so this is not a rejection.
		return nil, false, fmt.Errorf("failed to retrieve the existing recurring-run workflow: %v: %w", getErr, err)
	}
	if !sameRecurringRunExecution(run, execution, existing) {
		return nil, false, util.NewPermissionDeniedError(
			fmt.Errorf("existing workflow identity does not match recurring run %q", run.RecurringRunId),
			"Cannot reuse the conflicting recurring-run workflow; resolve the conflicting Kubernetes object")
	}
	return existing, false, nil
}

// Older workflows and oversized inputs fall back to the schedule configuration.
func recurringRunRuntimeConfigSnapshot(execution util.ExecutionSpec) (*model.RuntimeConfig, error) {
	for _, parameter := range execution.SpecParameters() {
		if parameter.Name != recurringRunRuntimeConfigParameter {
			continue
		}
		if parameter.Value == nil {
			return nil, util.NewInvalidInputError("Cannot recover recurring-run runtime config from an empty snapshot; recreate the run")
		}
		data, err := base64.StdEncoding.DecodeString(*parameter.Value)
		if err != nil {
			return nil, util.NewInvalidInputErrorWithDetails(err, "Cannot decode recurring-run runtime config snapshot; recreate the run")
		}
		var config *model.RuntimeConfig
		if err := json.Unmarshal(data, &config); err != nil {
			return nil, util.NewInvalidInputErrorWithDetails(err, "Cannot parse recurring-run runtime config snapshot; recreate the run")
		}
		if config == nil {
			return nil, util.NewInvalidInputError("Cannot recover recurring-run runtime config from a null snapshot; recreate the run")
		}
		return config, nil
	}
	return nil, nil
}

func sameRecurringRunExecution(run *model.Run, requested, existing util.ExecutionSpec) bool {
	if existing == nil || existing.ExecutionUID() == "" ||
		existing.ExecutionName() != requested.ExecutionName() ||
		existing.ExecutionNamespace() != requested.ExecutionNamespace() ||
		existing.ServiceAccount() != requested.ServiceAccount() ||
		existing.ScheduledWorkflowUUIDAsStringOrEmpty() != run.RecurringRunId {
		return false
	}
	metadata := existing.ExecutionObjectMeta()
	if metadata.Labels[util.LabelKeyWorkflowRunId] != run.UUID ||
		metadata.Annotations[util.AnnotationKeyRunName] != run.DisplayName {
		return false
	}
	for _, expectedOwner := range requested.ExecutionObjectMeta().OwnerReferences {
		if string(expectedOwner.UID) != run.RecurringRunId {
			continue
		}
		for _, actualOwner := range metadata.OwnerReferences {
			if actualOwner.UID == expectedOwner.UID && actualOwner.Name == expectedOwner.Name &&
				actualOwner.APIVersion == expectedOwner.APIVersion && actualOwner.Kind == expectedOwner.Kind {
				return true
			}
		}
	}
	return false
}
