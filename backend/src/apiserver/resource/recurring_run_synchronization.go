// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0

package resource

import (
	"context"
	"fmt"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/apiserver/template"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
)

// RequireRecurringRunAdoptionReady checks only this record. An incomplete
// historical global receipt must not stall unrelated or newly created schedules.
func (r *ResourceManager) RequireRecurringRunAdoptionReady(ctx context.Context, id string) (operationErr error) {
	defer func() { operationErr = recurringRunOperationError(operationErr, id) }()
	if _, err := r.jobStore.GetRecurringRunStateWithContext(ctx, id); err != nil {
		return err
	}
	db, err := r.recurringRunAdoptionDB(ctx)
	if err != nil {
		return err
	}
	receipt, err := storage.GetLegacyRecurringRunAdoptionForJob(db, id)
	if err != nil {
		return err
	}
	if receipt != nil && !receipt.Ready {
		return util.NewUnavailableServerError(fmt.Errorf("recurring-run adoption is incomplete"), "The schedule is being synchronized; retry shortly")
	}
	return nil
}

func (r *ResourceManager) ListPendingRecurringRunSynchronizations(ctx context.Context, afterID string, limit uint64) ([]storage.RecurringRunMigrationCandidate, error) {
	db, err := r.recurringRunAdoptionDB(ctx)
	if err != nil {
		return nil, err
	}
	return storage.ListPendingLegacyRecurringRunAdoptions(db, afterID, limit)
}

// SynchronizeRecurringRun is called only after the automatic legacy-writer
// handoff fence. Ordinary APIs remain available while individual records retry.
func (r *ResourceManager) SynchronizeRecurringRun(ctx context.Context, id string) (result error) {
	defer func() { result = recurringRunOperationError(result, id) }()
	if !common.IsMultiUserMode() {
		return nil
	}
	syncCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	db, err := r.recurringRunAdoptionDB(syncCtx)
	if err != nil {
		return err
	}
	if _, err := r.jobStore.GetRecurringRunStateWithContext(syncCtx, id); err != nil {
		return err
	}
	// Resolve immutable, reference-backed identity before taking the SQL lock;
	// callback reads no second connection while the transaction owns the job.
	resolved, err := r.jobStore.GetJobWithContext(syncCtx, id)
	if err != nil {
		return err
	}
	names := &swfapi.ScheduledWorkflow{Spec: swfapi.ScheduledWorkflowSpec{PipelineId: resolved.PipelineId, PipelineVersionId: resolved.PipelineVersionId}}
	namesErr := r.setScheduledWorkflowPipelineNames(syncCtx, names)
	if namesErr != nil {
		glog.Warningf("Could not resolve all pipeline names on ScheduledWorkflow %s/%s: %v", resolved.Namespace, resolved.K8SName, namesErr)
	}
	return storage.SynchronizeLegacyRecurringRunAdoptionAtGeneration(db, id, func(raw *model.Job, state *model.RecurringRunState) (int64, error) {
		job := *raw
		if job.Namespace == "" {
			job.Namespace = resolved.Namespace
		}
		if job.ExperimentId == "" {
			job.ExperimentId = resolved.ExperimentId
		}
		if job.PipelineId == "" {
			job.PipelineId = resolved.PipelineId
		}
		if job.PipelineVersionId == "" {
			job.PipelineVersionId = resolved.PipelineVersionId
		}
		canonical, err := template.NewGenericScheduledWorkflow(&job)
		if err != nil {
			return 0, err
		}
		swfClient := r.getScheduledWorkflowClient(job.Namespace)
		var generation int64
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			live, err := swfClient.Get(syncCtx, job.K8SName, metav1.GetOptions{})
			// Revocation succeeds even if its CR has already disappeared.
			// Never recreate it; enabling still requires the original CR.
			if !job.Enabled && apierrors.IsNotFound(err) {
				generation = storage.DeletedScheduledWorkflowGeneration
				return nil
			}
			if err != nil {
				return err
			}
			if live == nil || string(live.UID) != job.UUID || live.Name != job.K8SName || live.Namespace != job.Namespace {
				return recurringRunIdentityError(id)
			}
			original := live
			live = live.DeepCopy()
			live.Spec = canonical.Spec
			live.Spec.PipelineName = names.Spec.PipelineName
			if live.Spec.PipelineName == "" && live.Spec.PipelineId != "" && live.Spec.PipelineId == original.Spec.PipelineId {
				live.Spec.PipelineName = original.Spec.PipelineName
			}
			live.Spec.PipelineVersionName = names.Spec.PipelineVersionName
			if live.Spec.PipelineVersionName == "" && live.Spec.PipelineVersionId != "" && live.Spec.PipelineVersionId == original.Spec.PipelineVersionId {
				live.Spec.PipelineVersionName = original.Spec.PipelineVersionName
			}
			desiredStatus := *original.Status.DeepCopy()
			// A mode reconciliation must not acknowledge an in-flight claim.
			if !state.Pending {
				desiredStatus.Trigger.LastIndex = util.Int64Pointer(state.LastRunIndex)
				desiredStatus.Trigger.LastTriggeredTime = nil
				if state.LastRunIndex > 0 {
					last := metav1.NewTime(time.Unix(state.LastScheduledAtInSec, 0))
					desiredStatus.Trigger.LastTriggeredTime = &last
				}
			}
			specChanged := !equality.Semantic.DeepEqual(original.Spec, live.Spec)
			statusChanged := !equality.Semantic.DeepEqual(original.Status, desiredStatus)
			current := original
			if specChanged {
				updated, err := swfClient.Update(syncCtx, live)
				if err != nil {
					return err
				}
				current = updated
			}
			if statusChanged {
				statusTarget := current.DeepCopy()
				statusTarget.Status.Trigger = *desiredStatus.Trigger.DeepCopy()
				updatedStatus, err := swfClient.UpdateStatus(syncCtx, statusTarget)
				if err != nil {
					return err
				}
				current = updatedStatus
			}
			generation = current.Generation
			return nil
		})
		return generation, err
	})
}

// changeAdoptableJobMode authorizes before locking, then verifies the captured
// definition under the same lock used by adoption before changing either store.
func (r *ResourceManager) changeAdoptableJobMode(ctx context.Context, job *model.Job, enabled bool) (operationErr error) {
	defer func() { operationErr = recurringRunOperationError(operationErr, job.UUID) }()
	db, err := r.recurringRunAdoptionDB(ctx)
	if err != nil {
		return err
	}
	var snapshot model.Job
	if err := db.Where(&model.Job{UUID: job.UUID}).Take(&snapshot).Error; err != nil {
		return err
	}
	namespace := job.Namespace
	if namespace == "" {
		namespace = common.GetPodNamespace()
	}
	if enabled {
		swf, err := r.getScheduledWorkflowClient(namespace).Get(ctx, job.K8SName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if swf == nil || string(swf.UID) != job.UUID {
			return recurringRunIdentityError(job.UUID)
		}
		if swf.Spec.Workflow != nil && swf.Spec.Workflow.Spec != nil {
			execution, err := util.ScheduleSpecToExecutionSpec(util.ArgoWorkflow, swf.Spec.Workflow)
			if err != nil {
				return err
			}
			allow, err := r.allowsCompilerPodSpecPatch(job.PipelineSpec)
			if err != nil {
				return err
			}
			if err := r.authorizeExecutionServiceAccounts(ctx, execution, allow, namespace, "enable_recurring_run"); err != nil {
				return err
			}
		}
	}

	if err := storage.SetRecurringRunModeForReconciliation(db, snapshot, enabled, r.time.Now().Unix()); err != nil {
		return err
	}
	if r.options != nil && r.options.EnsureRecurringRunModeChanged != nil {
		return r.options.EnsureRecurringRunModeChanged(ctx, job.UUID)
	}
	return r.SynchronizeRecurringRun(ctx, job.UUID)
}

func (r *ResourceManager) recurringRunAdoptionDB(ctx context.Context) (*gorm.DB, error) {
	db, err := r.transferDB()
	if err != nil {
		return nil, err
	}
	return db.WithContext(ctx), nil
}
