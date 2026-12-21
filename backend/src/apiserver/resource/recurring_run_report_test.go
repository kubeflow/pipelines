// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// https://www.apache.org/licenses/LICENSE-2.0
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
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	swfclient "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/typed/scheduledworkflow/v1beta1"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type reportValidationClient struct {
	client.SwfClientInterface
	get func(context.Context, string) (*swfapi.ScheduledWorkflow, error)
}

func (c *reportValidationClient) ScheduledWorkflow(namespace string) swfclient.ScheduledWorkflowInterface {
	return &reportValidationWorkflowClient{ScheduledWorkflowInterface: c.SwfClientInterface.ScheduledWorkflow(namespace), get: c.get}
}

type reportValidationWorkflowClient struct {
	swfclient.ScheduledWorkflowInterface
	get func(context.Context, string) (*swfapi.ScheduledWorkflow, error)
}

func (c *reportValidationWorkflowClient) Get(ctx context.Context, name string, _ metav1.GetOptions) (*swfapi.ScheduledWorkflow, error) {
	return c.get(ctx, name)
}

func TestReportScheduledWorkflowResource_StaleReportPreservesAPIMode(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "disable"
		if enabled {
			name = "enable"
		}
		t.Run(name, func(t *testing.T) {
			store, manager, job := initWithJob(t)
			defer store.Close()
			require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, !enabled))
			swfClient := manager.getScheduledWorkflowClient(job.Namespace)
			old, err := swfClient.Get(context.Background(), job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			stale := old.DeepCopy()
			stale.Generation = 1
			stale.Spec.Enabled = !enabled
			require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, enabled))
			live, err := swfClient.Get(context.Background(), job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			live = live.DeepCopy()
			live.Spec.Enabled = enabled
			live.Generation = 2 // The fake client does not advance CR generations.
			manager.swfClient = &reportValidationClient{SwfClientInterface: manager.swfClient, get: func(ctx context.Context, name string) (*swfapi.ScheduledWorkflow, error) {
				_, bounded := ctx.Deadline()
				require.True(t, bounded, "the live read must not hold a row lock indefinitely")
				require.Equal(t, job.K8SName, name)
				return live.DeepCopy(), nil
			}}
			require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(stale)))
			stored, err := manager.GetJob(job.UUID)
			require.NoError(t, err)
			require.Equal(t, enabled, stored.Enabled, "a stale report must not reverse a completed API change")
		})
	}
}

func TestReportScheduledWorkflowResource_CurrentGenerationAcceptsDirectEdit(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	client := manager.getScheduledWorkflowClient(job.Namespace)
	live, err := client.Get(context.Background(), job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	live = live.DeepCopy()
	live.Generation = 2
	live.Spec.Enabled = false
	_, err = client.Update(context.Background(), live)
	require.NoError(t, err)
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(live.DeepCopy())))
	stored, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.False(t, stored.Enabled, "current direct Kubernetes edits must still sync to the API")
}

func TestReportScheduledWorkflowResource_LiveReadFailsClosed(t *testing.T) {
	for _, scenario := range []string{"unavailable", "deleted", "replaced", "wrong-namespace", "nil"} {
		t.Run(scenario, func(t *testing.T) {
			store, manager, job := initWithJob(t)
			defer store.Close()
			client := manager.getScheduledWorkflowClient(job.Namespace)
			live, err := client.Get(context.Background(), job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			report := live.DeepCopy()
			report.Spec.Enabled = false
			before, err := manager.GetJob(job.UUID)
			require.NoError(t, err)
			if scenario == "deleted" {
				require.NoError(t, client.Delete(context.Background(), job.K8SName, &metav1.DeleteOptions{}))
			} else {
				manager.swfClient = &reportValidationClient{SwfClientInterface: manager.swfClient, get: func(ctx context.Context, _ string) (*swfapi.ScheduledWorkflow, error) {
					_, bounded := ctx.Deadline()
					require.True(t, bounded)
					current := live.DeepCopy()
					switch scenario {
					case "unavailable":
						return nil, errors.New("Kubernetes unavailable")
					case "replaced":
						current.UID = "another-job"
					case "wrong-namespace":
						current.Namespace = "another-namespace"
					case "nil":
						return nil, nil
					}
					return current, nil
				}}
			}
			require.Error(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(report)))
			after, err := manager.GetJob(job.UUID)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// Model the API server's generation changes without relying on informer timing.
type generationSwfClient struct {
	client.SwfClientInterface
	afterPatch func(*swfapi.ScheduledWorkflow)
}

func (c generationSwfClient) ScheduledWorkflow(namespace string) swfclient.ScheduledWorkflowInterface {
	return generationScheduledWorkflowClient{c.SwfClientInterface.ScheduledWorkflow(namespace), c.afterPatch}
}

type generationScheduledWorkflowClient struct {
	swfclient.ScheduledWorkflowInterface
	afterPatch func(*swfapi.ScheduledWorkflow)
}

func (c generationScheduledWorkflowClient) Patch(ctx context.Context, name string, pt types.PatchType, data []byte, subresources ...string) (*swfapi.ScheduledWorkflow, error) {
	current, err := c.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	patched := current.DeepCopy()
	if err := json.Unmarshal(data, patched); err != nil {
		return nil, err
	}
	if patched.Spec.Enabled != current.Spec.Enabled {
		patched.Generation++
	}
	result, err := c.Update(ctx, patched)
	if err == nil && c.afterPatch != nil {
		c.afterPatch(result)
	}
	return result, err
}

func TestChangeJobMode_OutOfOrderPatchCompletions(t *testing.T) {
	clients, manager, job := initWithJob(t)
	defer clients.Close()
	ctx := context.Background()
	workflowClient := manager.getScheduledWorkflowClient(job.Namespace)
	initial, err := workflowClient.Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	initial = initial.DeepCopy()
	initial.Generation = 1
	require.True(t, initial.Spec.Enabled)
	_, err = workflowClient.Update(ctx, initial)
	require.NoError(t, err)

	manager.swfClient = generationSwfClient{
		SwfClientInterface: manager.swfClient,
		afterPatch: func(patched *swfapi.ScheduledWorkflow) {
			if !patched.Spec.Enabled {
				require.EqualValues(t, 2, patched.Generation)
				// Kubernetes has applied Disable, but its response has not
				// reached the manager. Complete Enable and its SQL write first.
				require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, true))
			}
		},
	}
	require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, false))
	live, err := workflowClient.Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	require.EqualValues(t, 3, live.Generation)
	require.True(t, live.Spec.Enabled)
	stored, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.Equal(t, live.Spec.Enabled, stored.Enabled, "the late Disable completion must preserve the newer Enable")
}

func TestReportScheduledWorkflowResource_PreservesNewerMode(t *testing.T) {
	originalMode := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, originalMode) })
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled-%v", enabled), func(t *testing.T) {
			clients, manager, job := initWithJob(t)
			defer clients.Close()
			manager.swfClient = generationSwfClient{SwfClientInterface: manager.swfClient}
			ctx := context.Background()
			swfClient := manager.getScheduledWorkflowClient(job.Namespace)
			current, err := swfClient.Get(ctx, job.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			current = current.DeepCopy()
			current.Generation = 1
			current.Spec.Enabled = !enabled
			_, err = swfClient.Update(ctx, current)
			require.NoError(t, err)
			// Simulate the persistence agent holding an informer snapshot.
			stale := util.NewScheduledWorkflow(current.DeepCopy())
			require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, enabled))
			require.NoError(t, manager.ReportScheduledWorkflowResource(stale))
			stored, err := manager.GetJob(job.UUID)
			require.NoError(t, err)
			require.Equal(t, enabled, stored.Enabled, "an old report must not undo the successful API request")

			// A later direct standalone edit still synchronizes its specification.
			edited := current.DeepCopy()
			edited.Generation = 3
			edited.Spec.Enabled = !enabled
			_, err = swfClient.Update(ctx, edited)
			require.NoError(t, err)
			require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(edited)))
			stored, err = manager.GetJob(job.UUID)
			require.NoError(t, err)
			require.Equal(t, !enabled, stored.Enabled)
		})
	}
}

func TestReportScheduledWorkflowResource_AfterDeletedResourceDisable(t *testing.T) {
	clients, manager, job := initWithJob(t)
	defer clients.Close()
	ctx := context.Background()
	swfClient := manager.getScheduledWorkflowClient(job.Namespace)
	current, err := swfClient.Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	stale := current.DeepCopy()
	stale.Generation = 10
	require.True(t, stale.Spec.Enabled)
	require.NoError(t, swfClient.Delete(ctx, job.K8SName, &metav1.DeleteOptions{}))
	require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, false))
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(stale)))
	stored, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.False(t, stored.Enabled)
}

func TestChangeJobMode_RejectsDifferentPatchIdentity(t *testing.T) {
	clients, manager, job := initWithJob(t)
	defer clients.Close()
	current, err := manager.getScheduledWorkflowClient(job.Namespace).Get(context.Background(), job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	// The fake deliberately does not enforce the patch's UID precondition.
	current.UID = "recreated-resource"
	require.Error(t, manager.ChangeJobMode(context.Background(), job.UUID, false))
	stored, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.True(t, stored.Enabled)
}

type emptyPatchSwfClient struct{ client.SwfClientInterface }

func (c emptyPatchSwfClient) ScheduledWorkflow(namespace string) swfclient.ScheduledWorkflowInterface {
	return emptyPatchScheduledWorkflowClient{c.SwfClientInterface.ScheduledWorkflow(namespace)}
}

type emptyPatchScheduledWorkflowClient struct {
	swfclient.ScheduledWorkflowInterface
}

func (c emptyPatchScheduledWorkflowClient) Patch(context.Context, string, types.PatchType, []byte, ...string) (*swfapi.ScheduledWorkflow, error) {
	return nil, nil
}

func TestChangeJobMode_RejectsEmptyPatchResponse(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			clients, manager, job := initWithJob(t)
			defer clients.Close()
			manager.swfClient = emptyPatchSwfClient{manager.swfClient}
			require.ErrorContains(t, manager.ChangeJobMode(context.Background(), job.UUID, enabled), "empty ScheduledWorkflow patch response")
			stored, err := manager.GetJob(job.UUID)
			require.NoError(t, err)
			require.Equal(t, job.Enabled, stored.Enabled)
		})
	}
}

type generationTrackingClient struct {
	client.SwfClientInterface
}

func (c *generationTrackingClient) ScheduledWorkflow(namespace string) swfclient.ScheduledWorkflowInterface {
	return &generationTrackingWorkflowClient{ScheduledWorkflowInterface: c.SwfClientInterface.ScheduledWorkflow(namespace)}
}

type generationTrackingWorkflowClient struct {
	swfclient.ScheduledWorkflowInterface
}

func (c *generationTrackingWorkflowClient) Create(ctx context.Context, swf *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	created, err := c.ScheduledWorkflowInterface.Create(ctx, swf)
	if err != nil {
		return nil, err
	}
	if created.Generation == 0 {
		created.Generation = 1
	}
	_, err = c.ScheduledWorkflowInterface.Update(ctx, created)
	return created, err
}

func (c *generationTrackingWorkflowClient) Update(ctx context.Context, swf *swfapi.ScheduledWorkflow) (*swfapi.ScheduledWorkflow, error) {
	current, err := c.Get(ctx, swf.Name, metav1.GetOptions{})
	if err == nil && current != nil && !equality.Semantic.DeepEqual(current.Spec, swf.Spec) {
		updated := swf.DeepCopy()
		if updated.Generation == 0 {
			updated.Generation = 1
		}
		if updated.Generation <= current.Generation {
			updated.Generation = current.Generation + 1
		}
		return c.ScheduledWorkflowInterface.Update(ctx, updated)
	}
	return c.ScheduledWorkflowInterface.Update(ctx, swf)
}

func (c *generationTrackingWorkflowClient) Patch(ctx context.Context, name string, pt types.PatchType, data []byte, subresources ...string) (*swfapi.ScheduledWorkflow, error) {
	current, err := c.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	var payload struct {
		Spec struct {
			Enabled *bool `json:"enabled"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(data, &payload); err == nil && payload.Spec.Enabled != nil {
		updated := current.DeepCopy()
		if updated.Spec.Enabled != *payload.Spec.Enabled {
			updated.Spec.Enabled = *payload.Spec.Enabled
			updated.Generation++
		}
		return c.Update(ctx, updated)
	}
	return current, nil
}

func TestChangeJobMode_RapidToggleAndDelayedController(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()

	manager.swfClient = &generationTrackingClient{SwfClientInterface: manager.swfClient}
	swfClient := manager.getScheduledWorkflowClient(job.Namespace)

	// Simulate initial CR generation 1 reconciled by controller.
	cr, err := swfClient.Get(context.Background(), job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	cr = cr.DeepCopy()
	cr.Generation = 1
	cr.Spec.Enabled = true
	_, err = swfClient.Update(context.Background(), cr)
	require.NoError(t, err)
	cr.Status.ObservedGeneration = 1
	cr, err = swfClient.UpdateStatus(context.Background(), cr)
	require.NoError(t, err)
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(cr.DeepCopy())))

	// Rapid toggle: disable (gen=2) then immediately enable (gen=3) before controller runs.
	require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, false))
	require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, true))

	stored, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.True(t, stored.Enabled)
	require.Equal(t, int64(3), stored.DesiredGeneration)
	require.Equal(t, int64(1), stored.ObservedGeneration)

	// Delayed report from generation 1 (still ENABLED) must not satisfy DesiredGeneration=3.
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(cr.DeepCopy())))
	stored, err = manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.Equal(t, int64(1), stored.ObservedGeneration)

	// Unreconciled generation 3 event (Status.ObservedGeneration still 1) must not mark gen 3 observed.
	crGen3Unreconciled := cr.DeepCopy()
	crGen3Unreconciled.Generation = 3
	crGen3Unreconciled.Spec.Enabled = true
	_, err = swfClient.Update(context.Background(), crGen3Unreconciled)
	require.NoError(t, err)
	crGen3Unreconciled.Status.ObservedGeneration = 1
	crGen3Unreconciled, err = swfClient.UpdateStatus(context.Background(), crGen3Unreconciled)
	require.NoError(t, err)
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(crGen3Unreconciled.DeepCopy())))
	stored, err = manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.Equal(t, int64(1), stored.ObservedGeneration)

	// Out-of-order report from intermediate disable (gen=2, ObservedGeneration=2)
	// must neither undo Enabled=true nor mark gen=3 reconciled.
	crGen2OutOfOrder := cr.DeepCopy()
	crGen2OutOfOrder.Generation = 2
	crGen2OutOfOrder.Spec.Enabled = false
	crGen2OutOfOrder.Status.ObservedGeneration = 2
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(crGen2OutOfOrder)))
	stored, err = manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.True(t, stored.Enabled)
	require.Equal(t, int64(3), stored.DesiredGeneration)
	require.Equal(t, int64(1), stored.ObservedGeneration)
	require.NotNil(t, stored.ObservedEnabled)
	require.True(t, *stored.ObservedEnabled)

	// Controller finishes reconciling generation 3 -> ObservedGeneration catches up to DesiredGeneration.
	crGen3Reconciled := crGen3Unreconciled.DeepCopy()
	crGen3Reconciled.Status.ObservedGeneration = 3
	crGen3Reconciled, err = swfClient.UpdateStatus(context.Background(), crGen3Reconciled)
	require.NoError(t, err)
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(crGen3Reconciled.DeepCopy())))
	stored, err = manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.Equal(t, int64(3), stored.ObservedGeneration)
	require.NotNil(t, stored.ObservedEnabled)
	require.True(t, *stored.ObservedEnabled)
}

func TestChangeJobMode_RapidToggleAndDelayedControllerMultiUser(t *testing.T) {
	manager, clients := onlineAdoptionManager(t)
	manager.swfClient = &generationTrackingClient{SwfClientInterface: manager.swfClient}
	job := onlineLegacyJob(t, clients, false)
	ctx := context.Background()
	require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))
	require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, true))

	swfClient := manager.getScheduledWorkflowClient(job.Namespace)
	cr, err := swfClient.Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	cr = cr.DeepCopy()
	cr.Status.ObservedGeneration = cr.Generation
	cr, err = swfClient.UpdateStatus(ctx, cr)
	require.NoError(t, err)
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(cr.DeepCopy())))

	// Rapid toggle in multi-user mode: disable (gen=2) then re-enable (gen=3)
	// before controller reconciles either change.
	require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, false))
	require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, true))

	stored, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.True(t, stored.Enabled)
	require.Equal(t, int64(3), stored.DesiredGeneration)
	require.Equal(t, int64(1), stored.ObservedGeneration)
	require.NotNil(t, stored.ObservedEnabled)
	require.True(t, *stored.ObservedEnabled)

	// Out-of-order delayed gen-1 ENABLED report must leave gen=3 pending.
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(cr.DeepCopy())))
	stored, err = manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.Equal(t, int64(3), stored.DesiredGeneration)
	require.Equal(t, int64(1), stored.ObservedGeneration)

	// Out-of-order gen-2 DISABLED report must advance ObservedGeneration to 2
	// without overwriting DesiredGeneration=3 or Enabled=true.
	crGen2 := cr.DeepCopy()
	crGen2.Generation = 2
	crGen2.Spec.Enabled = false
	crGen2.Status.ObservedGeneration = 2
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(crGen2)))
	stored, err = manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.True(t, stored.Enabled)
	require.Equal(t, int64(3), stored.DesiredGeneration)
	require.Equal(t, int64(2), stored.ObservedGeneration)
	require.NotNil(t, stored.ObservedEnabled)
	require.False(t, *stored.ObservedEnabled)

	// Controller reconciles gen=3 -> DesiredGeneration and ObservedGeneration match.
	crGen3, err := swfClient.Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	crGen3 = crGen3.DeepCopy()
	crGen3.Status.ObservedGeneration = 3
	crGen3, err = swfClient.UpdateStatus(ctx, crGen3)
	require.NoError(t, err)
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(crGen3)))
	stored, err = manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.Equal(t, int64(3), stored.DesiredGeneration)
	require.Equal(t, int64(3), stored.ObservedGeneration)
	require.NotNil(t, stored.ObservedEnabled)
	require.True(t, *stored.ObservedEnabled)
}

func TestChangeJobMode_InterruptedSyncPendingReceiptMultiUser(t *testing.T) {
	manager, clients := onlineAdoptionManager(t)
	manager.swfClient = &generationTrackingClient{SwfClientInterface: manager.swfClient}
	job := onlineLegacyJob(t, clients, false)
	ctx := context.Background()
	require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))
	require.NoError(t, manager.ChangeJobMode(ctx, job.UUID, true))

	swfClient := manager.getScheduledWorkflowClient(job.Namespace)
	cr, err := swfClient.Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	cr = cr.DeepCopy()
	cr.Status.ObservedGeneration = cr.Generation
	cr, err = swfClient.UpdateStatus(ctx, cr)
	require.NoError(t, err)
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(cr.DeepCopy())))

	listOpts, err := list.NewOptions(&model.Job{}, 10, "", nil)
	require.NoError(t, err)
	assertGetAndList := func(wantEnabled bool, wantDesired, wantObserved int64, wantObsEnabled, wantSyncPending bool) {
		t.Helper()
		got, err := manager.GetJob(job.UUID)
		require.NoError(t, err)
		listed, _, _, err := manager.ListJobs(&model.FilterContext{}, listOpts)
		require.NoError(t, err)
		require.Len(t, listed, 1)
		for _, item := range []*model.Job{got, listed[0]} {
			require.Equal(t, wantEnabled, item.Enabled)
			require.Equal(t, wantDesired, item.DesiredGeneration)
			require.Equal(t, wantObserved, item.ObservedGeneration)
			require.NotNil(t, item.ObservedEnabled)
			require.Equal(t, wantObsEnabled, *item.ObservedEnabled)
			require.Equal(t, wantSyncPending, item.ReconciliationSyncPending)
		}
	}

	assertGetAndList(true, 1, 1, true, false)

	// Step 2: Disable reaches Kubernetes at gen=2, but the response is lost before SQL
	// records gen=2. Controller report for gen=2 is delayed.
	manager.options.EnsureRecurringRunModeChanged = func(ctx context.Context, id string) error {
		cur, getErr := swfClient.Get(ctx, job.K8SName, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		cur = cur.DeepCopy()
		cur.Spec.Enabled = false
		if _, updErr := swfClient.Update(ctx, cur); updErr != nil {
			return updErr
		}
		return errors.New("simulated lost response before SQL recorded generation 2")
	}
	require.Error(t, manager.ChangeJobMode(ctx, job.UUID, false))
	assertGetAndList(false, 1, 1, true, true)

	// Step 3: Re-enable commits Enabled=true with Ready=false, and synchronization is
	// interrupted before Kubernetes applies the change.
	manager.options.EnsureRecurringRunModeChanged = func(ctx context.Context, id string) error {
		return errors.New("simulated interrupted sync before Kubernetes update")
	}
	require.Error(t, manager.ChangeJobMode(ctx, job.UUID, true))
	assertGetAndList(true, 1, 1, true, true)

	// Step 4: Delayed gen=2 controller report arrives. Both GET and LIST must remain
	// pending because the synchronization receipt is still outstanding.
	crGen2, err := swfClient.Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	crGen2 = crGen2.DeepCopy()
	crGen2.Status.ObservedGeneration = 2
	crGen2, err = swfClient.UpdateStatus(ctx, crGen2)
	require.NoError(t, err)
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(crGen2)))
	assertGetAndList(true, 1, 2, false, true)

	// Step 5: Synchronization completes (patches Kubernetes to gen=3, records DesiredGeneration=3
	// and clears the pending receipt). Still pending until gen=3 observation arrives.
	manager.options.EnsureRecurringRunModeChanged = nil
	require.NoError(t, manager.SynchronizeRecurringRun(ctx, job.UUID))
	assertGetAndList(true, 3, 2, false, false)

	// Step 6: Controller report for gen=3 arrives -> both GET and LIST can now reconcile.
	crGen3, err := swfClient.Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	crGen3 = crGen3.DeepCopy()
	crGen3.Status.ObservedGeneration = 3
	crGen3, err = swfClient.UpdateStatus(ctx, crGen3)
	require.NoError(t, err)
	require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(crGen3)))
	assertGetAndList(true, 3, 3, true, false)
}

func TestDisableJob_MissingCRAndOneOffRunReconciliation(t *testing.T) {
	t.Run("missing CR on disable reconciles immediately", func(t *testing.T) {
		for _, multiUser := range []bool{false, true} {
			name := "single-user"
			if multiUser {
				name = "multi-user"
			}
			t.Run(name, func(t *testing.T) {
				var (
					store   *FakeClientManager
					manager *ResourceManager
					job     *model.Job
				)
				if multiUser {
					manager, store = onlineAdoptionManager(t)
					job = onlineLegacyJob(t, store, true)
					require.NoError(t, manager.SynchronizeRecurringRun(context.Background(), job.UUID))
					require.True(t, common.IsMultiUserMode())
				} else {
					store, manager, job = initWithJob(t)
					defer store.Close()
					require.False(t, common.IsMultiUserMode())
				}

				require.NoError(t, manager.getScheduledWorkflowClient(job.Namespace).Delete(context.Background(), job.K8SName, &metav1.DeleteOptions{}))
				require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, false))

				stored, err := manager.GetJob(job.UUID)
				require.NoError(t, err)
				require.False(t, stored.Enabled)
				require.Equal(t, storage.DeletedScheduledWorkflowGeneration, stored.DesiredGeneration)
				require.Equal(t, storage.DeletedScheduledWorkflowGeneration, stored.ObservedGeneration)
				require.NotNil(t, stored.ObservedEnabled)
				require.False(t, *stored.ObservedEnabled)
				require.GreaterOrEqual(t, stored.ObservedGeneration, stored.DesiredGeneration)
			})
		}
	})

	t.Run("one-off run report records disabled observation even when Conditions remain RUNNING", func(t *testing.T) {
		store, manager, job := initWithJob(t)
		defer store.Close()
		manager.swfClient = &generationTrackingClient{SwfClientInterface: manager.swfClient}
		swfClient := manager.getScheduledWorkflowClient(job.Namespace)

		cr, err := swfClient.Get(context.Background(), job.K8SName, metav1.GetOptions{})
		require.NoError(t, err)
		cr = cr.DeepCopy()
		cr.Generation = 1
		cr.Spec.Enabled = true
		_, err = swfClient.Update(context.Background(), cr)
		require.NoError(t, err)
		cr.Status.ObservedGeneration = 1
		cr.Status.Conditions = []swfapi.ScheduledWorkflowCondition{{Type: swfapi.ScheduledWorkflowRunning}}
		cr, err = swfClient.UpdateStatus(context.Background(), cr)
		require.NoError(t, err)
		require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(cr.DeepCopy())))

		require.NoError(t, manager.ChangeJobMode(context.Background(), job.UUID, false))

		// Controller reconciles gen 2: Conditions stays Running for one-off run, ObservedGeneration bumps to 2.
		cr, err = swfClient.Get(context.Background(), job.K8SName, metav1.GetOptions{})
		require.NoError(t, err)
		cr = cr.DeepCopy()
		cr.Status.ObservedGeneration = 2
		cr.Status.Conditions = []swfapi.ScheduledWorkflowCondition{{Type: swfapi.ScheduledWorkflowRunning}}
		cr, err = swfClient.UpdateStatus(context.Background(), cr)
		require.NoError(t, err)
		require.NoError(t, manager.ReportScheduledWorkflowResource(util.NewScheduledWorkflow(cr.DeepCopy())))

		stored, err := manager.GetJob(job.UUID)
		require.NoError(t, err)
		require.False(t, stored.Enabled)
		require.Equal(t, "ENABLED", stored.Conditions)
		require.Equal(t, int64(2), stored.DesiredGeneration)
		require.Equal(t, int64(2), stored.ObservedGeneration)
		require.NotNil(t, stored.ObservedEnabled)
		require.False(t, *stored.ObservedEnabled)
	})
}
