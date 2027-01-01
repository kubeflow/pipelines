// Copyright 2018 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	api "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestReportWorkflowMigrated(t *testing.T) {
	clientManager, resourceManager, run := initWithOneTimeRun(t)
	defer clientManager.Close()
	reportServer := &ReportServer{
		BaseReportServer: &BaseReportServer{
			resourceManager: resourceManager,
		},
	}

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Workflow",
			APIVersion: "argoproj.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: common.GetPodNamespace(),
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint: "testy",
			Templates: []v1alpha1.Template{{
				Name: "testy",
				Container: &corev1.Container{
					Image:   "docker/whalesay",
					Command: []string{"cowsay"},
					Args:    []string{"hello world"},
				},
			}},
			Arguments: v1alpha1.Arguments{
				Parameters: []v1alpha1.Parameter{
					{Name: "param1"},
				},
			},
		},
	})
	liveWorkflow, err := clientManager.ExecClient().Execution(common.GetPodNamespace()).Get(
		context.Background(), run.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	workflow.UID = liveWorkflow.ExecutionObjectMeta().UID
	_, err = reportServer.ReportWorkflow(context.Background(), &api.ReportWorkflowRequest{
		Workflow: workflow.ToStringForStore(),
	})
	assert.Nil(t, err)
	run, err = resourceManager.GetRun(run.UUID)
	assert.Nil(t, err)
	assert.NotNil(t, run)
}

func TestReportWorkflow_ValidationFailedMigrated(t *testing.T) {
	clientManager, resourceManager, run := initWithOneTimeRun(t)
	defer clientManager.Close()
	reportServer := NewReportServer(resourceManager)

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Workflow",
			APIVersion: "argoproj.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			UID:       types.UID(run.UUID),
		},
	})

	_, err := reportServer.ReportWorkflow(context.Background(), &api.ReportWorkflowRequest{
		Workflow: workflow.ToStringForStore(),
	})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "must have a name")
}

func TestReportWorkflow(t *testing.T) {
	clientManager, resourceManager, run := initWithOneTimeRun(t)
	defer clientManager.Close()
	reportServer := NewReportServer(resourceManager)

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Workflow",
			APIVersion: "argoproj.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: common.GetPodNamespace(),
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint: "testy",
			Templates: []v1alpha1.Template{{
				Name: "testy",
				Container: &corev1.Container{
					Image:   "docker/whalesay",
					Command: []string{"cowsay"},
					Args:    []string{"hello world"},
				},
			}},
			Arguments: v1alpha1.Arguments{
				Parameters: []v1alpha1.Parameter{
					{Name: "param1"},
				},
			},
		},
	})
	liveWorkflow, err := clientManager.ExecClient().Execution(common.GetPodNamespace()).Get(
		context.Background(), run.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	workflow.UID = liveWorkflow.ExecutionObjectMeta().UID
	_, err = reportServer.ReportWorkflow(context.Background(), &api.ReportWorkflowRequest{
		Workflow: workflow.ToStringForStore(),
	})
	assert.Nil(t, err)
	run, err = resourceManager.GetRun(run.UUID)
	assert.Nil(t, err)
	assert.NotNil(t, run)
}

func TestReportWorkflow_ResourceQuantities(t *testing.T) {
	for name, multiUser := range map[string]bool{"single user": false, "authorized multi user": true} {
		t.Run(name, func(t *testing.T) {
			defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
			viper.Set(common.MultiUserMode, multiUser)
			ctx := t.Context()
			if multiUser {
				ctx = userContext()
			}
			clients, manager, run := initWithOneTimeRun(t)
			defer clients.Close()
			server := NewReportServer(manager)
			live, err := clients.ExecClient().Execution(run.Namespace).Get(ctx, run.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			meta, err := json.Marshal(live.ExecutionObjectMeta())
			require.NoError(t, err)
			report := func(cpu string) error {
				manifest := `{"metadata":` + string(meta) + `,"spec":{"templates":[{"container":{
					"resources":{"requests":{"cpu":"` + cpu + `","memory":"1.5Gi"}}
				}}]}}`
				_, err := server.ReportWorkflow(ctx, &api.ReportWorkflowRequest{Workflow: manifest})
				return err
			}
			err = report("invalid")
			require.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), "got %v", err)
			require.NoError(t, report("1e-12"))
		})
	}
}

func TestReportWorkflow_DoesNotPersistTasksFromStalePreTerminationSnapshot(t *testing.T) {
	clientManager, resourceManager, run := initWithOneTimeRun(t)
	defer clientManager.Close()
	reportServer := NewReportServer(resourceManager)
	ctx := context.Background()

	liveWorkflow, err := clientManager.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	liveWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	liveWorkflow.(*util.Workflow).Status.Nodes = map[string]v1alpha1.NodeStatus{
		"node-1": {
			ID:          "node-1",
			DisplayName: "task-1",
			Phase:       v1alpha1.NodeRunning,
		},
	}
	liveWorkflow, err = clientManager.ExecClient().Execution(run.Namespace).Update(
		ctx, liveWorkflow, metav1.UpdateOptions{})
	require.NoError(t, err)

	// Model the recovery window where cancellation committed to SQL but the
	// API server has not yet patched the Workflow.
	require.NoError(t, clientManager.RunStore().TerminateRun(run.UUID))
	_, err = reportServer.ReportWorkflow(ctx, &api.ReportWorkflowRequest{
		Workflow: liveWorkflow.ToStringForStore(),
	})
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))

	persistedRun, err := resourceManager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCancelling, persistedRun.State)

	var taskCount int
	err = clientManager.DB().QueryRow(
		"SELECT COUNT(*) FROM tasks WHERE RunUUID = ?",
		run.UUID,
	).Scan(&taskCount)
	require.NoError(t, err)
	assert.Zero(t, taskCount)
}

func TestReportWorkflow_ValidationFailed(t *testing.T) {
	clientManager, resourceManager, run := initWithOneTimeRun(t)
	defer clientManager.Close()
	reportServer := NewReportServer(resourceManager)

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Workflow",
			APIVersion: "argoproj.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			UID:       types.UID(run.UUID),
		},
	})

	_, err := reportServer.ReportWorkflow(context.Background(), &api.ReportWorkflowRequest{
		Workflow: workflow.ToStringForStore(),
	})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "must have a name")
}

func TestValidateReportWorkflowRequest(t *testing.T) {
	// Name
	workflow := &v1alpha1.Workflow{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Workflow",
			APIVersion: "argoproj.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "MY_NAMESPACE",
			UID:       "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       "SCHEDULE_NAME",
				UID:        types.UID("1"),
			}},
		},
	}
	marshalledWorkflow, _ := json.Marshal(workflow)
	expectedExecSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(string(marshalledWorkflow)))
	generatedWorkflow, err := validateReportWorkflowRequest(string(marshalledWorkflow))
	assert.Nil(t, err)
	assert.Equal(t, &expectedExecSpec, generatedWorkflow)
}

func TestValidateReportWorkflowRequest_UnmarshalError(t *testing.T) {
	_, err := validateReportWorkflowRequest("WRONG WORKFLOW")
	assert.NotNil(t, err)
	assert.Equal(t, err.(*util.UserError).ExternalStatusCode(), codes.InvalidArgument)
	assert.Contains(t, err.Error(), "Could not unmarshal")
}

func TestValidateReportWorkflowRequest_MissingField(t *testing.T) {
	// Name
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Workflow",
			APIVersion: "argoproj.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "MY_NAMESPACE",
			UID:       "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       "SCHEDULE_NAME",
				UID:        types.UID("1"),
			}},
		},
	})
	_, err := validateReportWorkflowRequest(workflow.ToStringForStore())
	assert.NotNil(t, err)
	assert.Contains(t, err.(*util.UserError).ExternalMessage(), "The workflow must have a name")
	assert.Equal(t, err.(*util.UserError).ExternalStatusCode(), codes.InvalidArgument)

	// Namespace
	workflow = util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Workflow",
			APIVersion: "argoproj.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "MY_NAME",
			UID:  "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       "SCHEDULE_NAME",
				UID:        types.UID("1"),
			}},
		},
	})

	_, err = validateReportWorkflowRequest(workflow.ToStringForStore())
	assert.NotNil(t, err)
	assert.Contains(t, err.(*util.UserError).ExternalMessage(), "The workflow must have a namespace")
	assert.Equal(t, err.(*util.UserError).ExternalStatusCode(), codes.InvalidArgument)

	// UID
	workflow = util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Workflow",
			APIVersion: "argoproj.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "MY_NAMESPACE",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       "SCHEDULE_NAME",
				UID:        types.UID("1"),
			}},
		},
	})

	_, err = validateReportWorkflowRequest(workflow.ToStringForStore())
	assert.NotNil(t, err)
	assert.Contains(t, err.(*util.UserError).ExternalMessage(), "The workflow must have a UID")
	assert.Equal(t, err.(*util.UserError).ExternalStatusCode(), codes.InvalidArgument)
}

func TestValidateReportScheduledWorkflowRequest_UnmarshalError(t *testing.T) {
	_, err := validateReportScheduledWorkflowRequest("WRONG_SCHEDULED_WORKFLOW")
	assert.NotNil(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Could not unmarshal")
}

func TestValidateReportScheduledWorkflowRequest_MissingField(t *testing.T) {
	// Name
	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "MY_NAMESPACE",
			UID:       "1",
		},
	})

	_, err := validateReportScheduledWorkflowRequest(swf.ToStringForStore())
	assert.NotNil(t, err)
	assert.Contains(t, err.(*util.UserError).ExternalMessage(), "The resource must have a name")
	assert.Equal(t, err.(*util.UserError).ExternalStatusCode(), codes.InvalidArgument)

	// Namespace
	swf = util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name: "MY_NAME",
			UID:  "1",
		},
	})

	_, err = validateReportScheduledWorkflowRequest(swf.ToStringForStore())
	assert.NotNil(t, err)
	assert.Contains(t, err.(*util.UserError).ExternalMessage(), "The resource must have a namespace")
	assert.Equal(t, err.(*util.UserError).ExternalStatusCode(), codes.InvalidArgument)

	// UID
	swf = util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "MY_NAMESPACE",
		},
	})

	_, err = validateReportScheduledWorkflowRequest(swf.ToStringForStore())
	assert.NotNil(t, err)
	assert.Contains(t, err.(*util.UserError).ExternalMessage(), "The resource must have a UID")
	assert.Equal(t, err.(*util.UserError).ExternalStatusCode(), codes.InvalidArgument)
}

func TestReportScheduledWorkflow_InvalidManifestMigrated(t *testing.T) {
	clientManager, resourceManager, _ := initWithOneTimeRun(t)
	defer clientManager.Close()
	reportServer := NewReportServer(resourceManager)

	_, err := reportServer.ReportScheduledWorkflow(context.Background(), &api.ReportScheduledWorkflowRequest{
		ScheduledWorkflow: "INVALID_JSON",
	})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Could not unmarshal")
}

func TestReportScheduledWorkflow_MissingFields(t *testing.T) {
	clientManager, resourceManager, _ := initWithOneTimeRun(t)
	defer clientManager.Close()
	reportServer := NewReportServer(resourceManager)

	// Missing name
	scheduledWorkflow := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "MY_NAMESPACE",
			UID:       "1",
		},
	})
	_, err := reportServer.ReportScheduledWorkflow(context.Background(), &api.ReportScheduledWorkflowRequest{
		ScheduledWorkflow: scheduledWorkflow.ToStringForStore(),
	})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "must have a name")
}

func TestReportScheduledWorkflow_InvalidManifest(t *testing.T) {
	clientManager, resourceManager, _ := initWithOneTimeRun(t)
	defer clientManager.Close()
	reportServer := NewReportServer(resourceManager)

	_, err := reportServer.ReportScheduledWorkflow(context.Background(), &api.ReportScheduledWorkflowRequest{
		ScheduledWorkflow: "INVALID_JSON",
	})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Could not unmarshal")
}

// A caller that is not allowed to report is rejected before the manifest is
// decoded, so an invalid manifest yields the authorization error.
func TestReport_UnauthorizedBeforeManifestIsDecoded(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer clientManager.Close()
	clientManager.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	reportServer := NewReportServer(resourceManager)

	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	contexts := map[string]struct {
		ctx  context.Context
		code codes.Code
	}{
		"anonymous":    {metadata.NewIncomingContext(context.Background(), metadata.MD{}), codes.Unauthenticated},
		"unauthorized": {metadata.NewIncomingContext(context.Background(), md), codes.PermissionDenied},
	}
	for name, tc := range contexts {
		t.Run(name, func(t *testing.T) {
			_, err := reportServer.ReportWorkflow(tc.ctx, &api.ReportWorkflowRequest{Workflow: "INVALID_JSON"})
			require.NotNil(t, err)
			assert.Equal(t, tc.code, err.(*util.UserError).ExternalStatusCode())
			assert.NotContains(t, err.Error(), "Could not unmarshal")

			_, err = reportServer.ReportScheduledWorkflow(tc.ctx, &api.ReportScheduledWorkflowRequest{ScheduledWorkflow: "INVALID_JSON"})
			require.NotNil(t, err)
			assert.Equal(t, tc.code, err.(*util.UserError).ExternalStatusCode())
			assert.NotContains(t, err.Error(), "Could not unmarshal")
		})
	}
}
