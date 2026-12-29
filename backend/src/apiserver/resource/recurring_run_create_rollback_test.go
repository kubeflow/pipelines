// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"context"
	"errors"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	swfclient "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/typed/scheduledworkflow/v1beta1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type createReceiptWorkflow struct {
	swfclient.ScheduledWorkflowInterface
	deleted *metav1.DeleteOptions
}

func (c *createReceiptWorkflow) ScheduledWorkflow(string) swfclient.ScheduledWorkflowInterface {
	return c
}
func (c *createReceiptWorkflow) Delete(ctx context.Context, name string, options *metav1.DeleteOptions) error {
	c.deleted = options
	return c.ScheduledWorkflowInterface.Delete(ctx, name, options)
}

type lostJobCommitResponse struct{ storage.JobStoreInterface }

func (s lostJobCommitResponse) CreateJob(job *model.Job) (*model.Job, error) {
	if _, err := s.JobStoreInterface.CreateJob(job); err != nil {
		return nil, err
	}
	return nil, errors.New("lost commit response")
}

func TestCreateJobCleansWorkflowOnlyForConfirmedReceiptRollback(t *testing.T) {
	for _, cause := range []string{"receipt rejected", "commit response lost"} {
		t.Run(cause, func(t *testing.T) {
			store, manager, _, version := initWithPipeline(t)
			defer store.Close()
			ctx := context.Background()
			wf := &createReceiptWorkflow{ScheduledWorkflowInterface: store.SwfClient().ScheduledWorkflow("ns1")}
			manager.swfClient = wf
			db, err := manager.recurringRunAdoptionDB(ctx)
			require.NoError(t, err)
			if cause == "receipt rejected" {
				require.NoError(t, db.Exec("CREATE TRIGGER reject_receipt BEFORE INSERT ON recurring_run_adoptions BEGIN SELECT RAISE(ABORT, 'injected receipt failure'); END").Error)
			} else {
				manager.jobStore = lostJobCommitResponse{manager.jobStore}
			}
			job := &model.Job{DisplayName: "j1", Namespace: "ns1", PipelineSpec: model.PipelineSpec{PipelineVersionId: version.UUID, RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}}}
			_, err = manager.CreateJob(ctx, job)
			require.Error(t, err)
			require.NotEmpty(t, job.UUID)
			var count int64
			require.NoError(t, db.Model(&model.Job{}).Where(&model.Job{UUID: job.UUID}).Count(&count).Error)
			if cause == "receipt rejected" {
				require.ErrorIs(t, err, storage.ErrJobCreateRolledBack)
				require.Zero(t, count)
				require.NotNil(t, wf.deleted)
				require.NotNil(t, wf.deleted.Preconditions)
				require.NotNil(t, wf.deleted.Preconditions.UID)
				require.Equal(t, job.UUID, string(*wf.deleted.Preconditions.UID))
				_, err = wf.Get(ctx, job.K8SName, metav1.GetOptions{})
				require.Error(t, err)
			} else {
				require.NotErrorIs(t, err, storage.ErrJobCreateRolledBack)
				require.EqualValues(t, 1, count)
				require.Nil(t, wf.deleted)
				live, err := wf.Get(ctx, job.K8SName, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, job.UUID, string(live.UID))
			}
		})
	}
}
