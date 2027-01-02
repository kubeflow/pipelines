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

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	api "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	commonutil "github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/crd/controller/scheduledworkflow/client"
	util "github.com/kubeflow/pipelines/backend/src/crd/controller/scheduledworkflow/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	swffake "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/fake"
	swfinformers "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/informers/externalversions"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestSubmitNewWorkflowIfNotAlreadySubmitted_BlockV1AllowsV2(t *testing.T) {
	tests := []struct {
		name          string
		workflowSpec  interface{}
		expectCreated bool
		expectError   string
	}{
		{
			name: "blocks v1 embedded workflow",
			workflowSpec: `{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind": "Workflow",
				"spec": {
					"entrypoint": "main",
					"templates": [
						{"name": "main", "container": {"image": "alpine"}}
					]
				}
			}`,
			expectCreated: false,
			expectError:   "has a legacy workflow template",
		},
		{
			name: "allows v2 embedded workflow",
			workflowSpec: `{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind": "Workflow",
				"spec": {
					"podMetadata": {
						"labels": {
							"pipelines.kubeflow.org/v2_component": "true"
						}
					},
					"entrypoint": "main",
					"templates": [
						{"name": "main", "container": {"image": "alpine"}}
					]
				}
			}`,
			expectCreated: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
			}()

			executionClient := &fakeExecutionClient{}
			controller := &Controller{
				workflowClient: client.NewWorkflowClient(executionClient, &fakeExecutionInformer{}),
			}
			swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "kubeflow.org/v1beta1",
					Kind:       "ScheduledWorkflow",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "scheduled-workflow",
					Namespace: "blocked-namespace",
					UID:       "scheduled-workflow-uid",
				},
				Spec: swfapi.ScheduledWorkflowSpec{
					Workflow: &swfapi.WorkflowResource{
						Spec: tt.workflowSpec,
					},
				},
			})

			submitted, workflowName, _, err := controller.submitNewWorkflowIfNotAlreadySubmitted(
				context.Background(), swf, 100, 200)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				assert.False(t, submitted)
				assert.Empty(t, workflowName)
			} else {
				require.NoError(t, err)
				assert.True(t, submitted)
				assert.NotEmpty(t, workflowName)
			}
			assert.Equal(t, tt.expectCreated, executionClient.createdWorkflow != nil)
		})
	}
}

func TestSubmitNewWorkflowIfNotAlreadySubmitted_PipelineVersionReference(t *testing.T) {
	executionClient := &fakeExecutionClient{}
	runClient := &fakeRunClient{}
	controller := &Controller{
		workflowClient: client.NewWorkflowClient(executionClient, &fakeExecutionInformer{}),
		runClient:      runClient,
	}
	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "kubeflow.org/v2beta1",
			Kind:       "ScheduledWorkflow",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scheduled-workflow",
			Namespace: "ns1",
			UID:       "scheduled-workflow-uid",
		},
		Spec: swfapi.ScheduledWorkflowSpec{
			ExperimentId:      "experiment-id",
			PipelineId:        "pipeline-id",
			PipelineVersionId: "pipeline-version-id",
			ServiceAccount:    "service-account",
			// The ScheduledWorkflow references a pipeline version instead of embedding
			// a compiled workflow, so the runtime inputs are all it carries.
			Workflow: &swfapi.WorkflowResource{
				Parameters: []swfapi.Parameter{
					{Name: "text", Value: `"world"`},
					{Name: "macros", Value: `"run-[[Index]]-scheduled-[[ScheduledTime]]-now-[[CurrentTime]]-uuid-[[RunUUID]]"`},
					{Name: "number", Value: `42`},
				},
				PipelineRoot: "gs://my-bucket/root",
			},
		},
	})

	submitted, workflowName, scheduledEpoch, err := controller.submitNewWorkflowIfNotAlreadySubmitted(
		context.Background(), swf, 100, 200)

	require.NoError(t, err)
	assert.True(t, submitted)
	assert.Equal(t, int64(100), scheduledEpoch)
	// No Argo workflow may be created directly; the run must go through the CreateRun
	// API so the referenced pipeline is resolved and compiled at trigger time.
	assert.Nil(t, executionClient.createdWorkflow)
	require.NotNil(t, runClient.createRunRequest)
	request := runClient.createRunRequest
	assert.Equal(t, "experiment-id", request.Run.ExperimentId)
	assert.Equal(t, string(swf.UID), request.Run.RecurringRunId)
	assert.Equal(t, workflowName, request.Run.DisplayName)
	assert.Equal(t, "service-account", request.Run.ServiceAccount)
	reference := request.Run.GetPipelineVersionReference()
	require.NotNil(t, reference)
	assert.Equal(t, "pipeline-id", reference.PipelineId)
	assert.Equal(t, "pipeline-version-id", reference.PipelineVersionId)
	require.NotNil(t, request.Run.RuntimeConfig)
	assert.Equal(t, "gs://my-bucket/root", request.Run.RuntimeConfig.PipelineRoot)
	assert.Equal(t, "world", request.Run.RuntimeConfig.Parameters["text"].GetStringValue())
	// Recurring-run macros are expanded with the trigger's scheduled epoch (100), the
	// current epoch (200) and the next index (1), matching the embedded-workflow path.
	// [[RunUUID]] is left intact for the API server, which knows the run ID.
	assert.Equal(t,
		"run-1-scheduled-19700101000140-now-19700101000320-uuid-[[RunUUID]]",
		request.Run.RuntimeConfig.Parameters["macros"].GetStringValue())
	// Non-string parameters pass through unchanged.
	assert.Equal(t, float64(42), request.Run.RuntimeConfig.Parameters["number"].GetNumberValue())
	// The trigger's scheduled time is recorded on the run.
	require.NotNil(t, request.Run.ScheduledAt)
	assert.Equal(t, int64(100), request.Run.ScheduledAt.GetSeconds())
}

// The recurring run's enable_caching override is sent with every run, and
// an unset override stays unset rather than becoming false.
func TestSubmitNewWorkflowIfNotAlreadySubmitted_EnableCaching(t *testing.T) {
	for _, enableCaching := range []*bool{nil, commonutil.BoolPointer(false), commonutil.BoolPointer(true)} {
		runClient := &fakeRunClient{}
		controller := &Controller{
			workflowClient: client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{}),
			runClient:      runClient,
		}
		swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: "scheduled-workflow", Namespace: "ns1", UID: "scheduled-workflow-uid"},
			Spec: swfapi.ScheduledWorkflowSpec{
				PipelineId: "pipeline-id",
				Workflow:   &swfapi.WorkflowResource{EnableCaching: enableCaching},
			},
		})

		_, _, _, err := controller.submitNewWorkflowIfNotAlreadySubmitted(context.Background(), swf, 100, 200)

		require.NoError(t, err)
		require.NotNil(t, runClient.createRunRequest)
		assert.Equal(t, enableCaching, runClient.createRunRequest.Run.GetRuntimeConfig().EnableCaching)
	}
}

// fakeRunClient captures the CreateRun request the controller sends. The
// embedded interface satisfies the rest of RunServiceClient, so a method the
// controller is not expected to call panics instead of silently succeeding.
type fakeRunClient struct {
	api.RunServiceClient
	createRunRequest *api.CreateRunRequest
	createRunErr     error
}

func (f *fakeRunClient) CreateRun(ctx context.Context, in *api.CreateRunRequest,
	opts ...grpc.CallOption,
) (*api.Run, error) {
	f.createRunRequest = in
	if f.createRunErr != nil {
		return nil, f.createRunErr
	}
	return &api.Run{DisplayName: in.GetRun().GetDisplayName()}, nil
}

type fakeExecutionClient struct {
	createdWorkflow commonutil.ExecutionSpec
}

func (f *fakeExecutionClient) Execution(namespace string) commonutil.ExecutionInterface {
	return &fakeExecutionInterface{client: f}
}

func (f *fakeExecutionClient) Compare(old, new interface{}) bool {
	return false
}

type fakeExecutionInterface struct {
	client *fakeExecutionClient
}

func (f *fakeExecutionInterface) Create(ctx context.Context, execution commonutil.ExecutionSpec,
	opts metav1.CreateOptions) (commonutil.ExecutionSpec, error) {
	f.client.createdWorkflow = execution
	return execution, nil
}

func (f *fakeExecutionInterface) Update(ctx context.Context, execution commonutil.ExecutionSpec,
	opts metav1.UpdateOptions) (commonutil.ExecutionSpec, error) {
	return execution, nil
}

func (f *fakeExecutionInterface) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	return nil
}

func (f *fakeExecutionInterface) DeleteCollection(ctx context.Context, opts metav1.DeleteOptions,
	listOpts metav1.ListOptions) error {
	return nil
}

func (f *fakeExecutionInterface) Get(ctx context.Context, name string,
	opts metav1.GetOptions) (commonutil.ExecutionSpec, error) {
	return nil, nil
}

func (f *fakeExecutionInterface) List(ctx context.Context,
	opts metav1.ListOptions) (*commonutil.ExecutionSpecList, error) {
	return &commonutil.ExecutionSpecList{}, nil
}

func (f *fakeExecutionInterface) Patch(ctx context.Context, name string, pt types.PatchType, data []byte,
	opts metav1.PatchOptions, subresources ...string) (commonutil.ExecutionSpec, error) {
	return nil, nil
}

type fakeExecutionInformer struct {
	listErr error
}

func (f *fakeExecutionInformer) AddEventHandler(funcs cache.ResourceEventHandler) (
	cache.ResourceEventHandlerRegistration, error) {
	return nil, nil
}

func (f *fakeExecutionInformer) HasSynced() func() bool {
	return func() bool { return true }
}

func (f *fakeExecutionInformer) Get(namespace string, name string) (commonutil.ExecutionSpec, bool, error) {
	return nil, true, errors.New("not found")
}

func (f *fakeExecutionInformer) List(namespace string, labels *labels.Selector) (commonutil.ExecutionSpecList, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return commonutil.ExecutionSpecList{}, nil
}

func (f *fakeExecutionInformer) InformerFactoryStart(stopCh <-chan struct{}) {}

var _ commonutil.ExecutionClient = &fakeExecutionClient{}
var _ commonutil.ExecutionInterface = &fakeExecutionInterface{}
var _ commonutil.ExecutionInformer = &fakeExecutionInformer{}

func TestCrdPluginsInputToProto(t *testing.T) {
	t.Run("valid single plugin", func(t *testing.T) {
		input := map[string]apiextensionsv1.JSON{
			"mlflow": {Raw: []byte(`{"experiment_name":"my-exp"}`)},
		}
		result, err := crdPluginsInputToProto(input)
		require.NoError(t, err)
		require.Len(t, result, 1)
		require.Contains(t, result, "mlflow")
		assert.Equal(t, "my-exp", result["mlflow"].Fields["experiment_name"].GetStringValue())
	})

	t.Run("valid multiple plugins", func(t *testing.T) {
		input := map[string]apiextensionsv1.JSON{
			"mlflow": {Raw: []byte(`{"experiment_name":"exp-1"}`)},
			"other":  {Raw: []byte(`{"key":"val"}`)},
		}
		result, err := crdPluginsInputToProto(input)
		require.NoError(t, err)
		require.Len(t, result, 2)
		assert.Contains(t, result, "mlflow")
		assert.Contains(t, result, "other")
	})

	t.Run("empty map", func(t *testing.T) {
		result, err := crdPluginsInputToProto(map[string]apiextensionsv1.JSON{})
		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("invalid inner value", func(t *testing.T) {
		input := map[string]apiextensionsv1.JSON{
			"mlflow": {Raw: []byte(`"not-an-object"`)},
		}
		_, err := crdPluginsInputToProto(input)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid plugins_input entry")
	})
}

func TestSubmitNewWorkflowIfNotAlreadySubmitted_MultiUserUsesPersistedRun(t *testing.T) {
	for _, embedded := range []bool{false, true} {
		name := "pipeline reference"
		if embedded {
			name = "embedded workflow"
		}
		t.Run(name, func(t *testing.T) {
			executionClient := &fakeExecutionClient{}
			runClient := &fakeRunServiceClient{response: &api.Run{DisplayName: "fake-run", ScheduledAt: timestamppb.New(time.Unix(80, 0))}}
			controller := &Controller{
				workflowClient:     client.NewWorkflowClient(executionClient, &fakeExecutionInformer{}),
				runClient:          runClient,
				multiUser:          true,
				tokenSrc:           &fakeTokenSource{token: "controller-token"},
				userIdentityHeader: "kubeflow-userid",
				userIdentityValue:  "system:serviceaccount:kubeflow:ml-pipeline-scheduledworkflow",
			}
			swf := newTestSWFForAPIPath()
			swf.Spec.ExperimentId = "untrusted-experiment"
			swf.Spec.PipelineId = "untrusted-pipeline"
			swf.Spec.PipelineVersionId = "untrusted-version"
			swf.Spec.ServiceAccount = "privileged-account"
			swf.Spec.Workflow.PipelineRoot = "s3://untrusted-root"
			// Invalid inputs must not even be parsed on the multi-user path.
			swf.Spec.Workflow.Parameters = []swfapi.Parameter{{Name: "command", Value: "invalid json"}}
			swf.Spec.PluginsInput = map[string]apiextensionsv1.JSON{
				"plugin": {Raw: []byte("invalid json")},
			}
			if embedded {
				swf.Spec.Workflow.Spec = "invalid embedded workflow"
			}

			submitted, name, scheduledAt, err := controller.submitNewWorkflowIfNotAlreadySubmitted(context.Background(), swf, 100, 200)
			require.NoError(t, err)
			assert.True(t, submitted)
			assert.Equal(t, "fake-run", name)
			assert.Equal(t, int64(80), scheduledAt, "the API owns the actual scheduled time")
			assert.Nil(t, executionClient.createdWorkflow, "multi-user schedules must never create workflows directly")
			want := &api.CreateRunRequest{Run: &api.Run{
				RecurringRunId: string(swf.UID),
				DisplayName:    swf.NextResourceName(),
				ScheduledAt:    timestamppb.New(time.Unix(100, 0)),
			}}
			assert.True(t, proto.Equal(want, runClient.capturedRequest), "unexpected request: %v", runClient.capturedRequest)
			md, ok := metadata.FromOutgoingContext(runClient.capturedCtx)
			require.True(t, ok)
			assert.Equal(t, []string{"Bearer controller-token"}, md.Get("authorization"))
			assert.Equal(t, []string{controller.userIdentityValue}, md.Get("kubeflow-userid"))
		})
	}
}

func TestSubmitNextWorkflowUsesAPIScheduledTimeInMultiUserMode(t *testing.T) {
	for _, multiUser := range []bool{false, true} {
		name := "single user"
		if multiUser {
			name = "multi user"
		}
		t.Run(name, func(t *testing.T) {
			runClient := &fakeRunServiceClient{response: &api.Run{
				DisplayName: "scheduled-run", ScheduledAt: timestamppb.New(time.Unix(80, 0)),
			}}
			controller := &Controller{
				workflowClient: client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{}),
				runClient:      runClient, multiUser: multiUser, location: time.UTC,
			}
			swf := newTestSWFForAPIPath()
			swf.Spec.Enabled = true
			swf.CreationTimestamp = metav1.NewTime(time.Unix(100, 0))
			swf.Spec.PeriodicSchedule = &swfapi.PeriodicSchedule{IntervalSecond: 60}
			submitted, scheduledAt, err := controller.submitNextWorkflowIfNeeded(context.Background(), swf, 0, 200)
			require.NoError(t, err)
			require.True(t, submitted)
			wantTime := int64(160)
			if multiUser {
				wantTime = 80
			}
			require.Equal(t, wantTime, scheduledAt)
			swf.UpdateStatus(submitted, scheduledAt, nil, nil, time.UTC)
			require.Equal(t, wantTime, swf.Status.Trigger.LastTriggeredTime.Unix())
		})
	}
}

func TestMultiUserSubmissionRejectsMissingOrInvalidAPIScheduledTime(t *testing.T) {
	for name, timestamp := range map[string]*timestamppb.Timestamp{
		"missing": nil,
		"invalid": {Seconds: 253402300800},
	} {
		t.Run(name, func(t *testing.T) {
			controller := &Controller{
				workflowClient: client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{}),
				runClient: &fakeRunServiceClient{response: &api.Run{
					DisplayName: "scheduled-run", ScheduledAt: timestamp,
				}},
				multiUser: true,
			}
			submitted, _, _, err := controller.submitNewWorkflowIfNotAlreadySubmitted(context.Background(), newTestSWFForAPIPath(), 100, 200)
			require.ErrorContains(t, err, "no valid scheduled time")
			require.False(t, submitted)
		})
	}
}

func TestSubmitGenericScheduleWithoutMultiUserFlagUsesAPI(t *testing.T) {
	executionClient := &fakeExecutionClient{}
	runClient := &fakeRunClient{}
	controller := &Controller{
		workflowClient: client.NewWorkflowClient(executionClient, &fakeExecutionInformer{}),
		runClient:      runClient,
	}
	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "api-schedule", Namespace: "ns1", UID: "schedule-uid"},
		Spec:       swfapi.ScheduledWorkflowSpec{Enabled: true, ExperimentId: "experiment-id", ServiceAccount: "runner"},
	})
	submitted, _, scheduledEpoch, err := controller.submitNewWorkflowIfNotAlreadySubmitted(context.Background(), swf, 100, 200)
	require.NoError(t, err)
	require.True(t, submitted)
	require.Equal(t, int64(100), scheduledEpoch)
	require.Nil(t, executionClient.createdWorkflow)
	require.NotNil(t, runClient.createRunRequest)
	require.Equal(t, "schedule-uid", runClient.createRunRequest.Run.RecurringRunId)
}

// workflowLookupInformer lets tests distinguish API reconciliation from recovery
// based only on the presence of a namespace-editable Workflow.
type workflowLookupInformer struct {
	fakeExecutionInformer
	getCalls    int
	lookupError error
}

func (f *workflowLookupInformer) Get(namespace, name string) (commonutil.ExecutionSpec, bool, error) {
	f.getCalls++
	return nil, false, f.lookupError
}

type reconciliationRunClient struct {
	api.RunServiceClient
	request  *api.CreateRunRequest
	response *api.Run
	err      error
}

func (f *reconciliationRunClient) CreateRun(ctx context.Context, request *api.CreateRunRequest, opts ...grpc.CallOption) (*api.Run, error) {
	f.request = request
	return f.response, f.err
}

func TestExistingWorkflowRequiresMultiUserAPIReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		multiUser   bool
		lookupError error
		apiError    error
	}{
		{name: "multi-user uses API result", multiUser: true},
		{name: "multi-user propagates denial", multiUser: true, apiError: status.Error(codes.PermissionDenied, "recurring run authorization denied")},
		{name: "multi-user propagates failure", multiUser: true, apiError: status.Error(codes.Unavailable, "API unavailable")},
		{name: "multi-user ignores workflow lookup failure", multiUser: true, lookupError: errors.New("workflow cache unavailable")},
		{name: "single-user recovers existing workflow"},
		{name: "single-user propagates workflow lookup failure", lookupError: errors.New("workflow cache unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			informer := &workflowLookupInformer{lookupError: tc.lookupError}
			executionClient := &fakeExecutionClient{}
			runClient := &reconciliationRunClient{
				response: &api.Run{DisplayName: "persisted-run", ScheduledAt: timestamppb.New(time.Unix(80, 0))},
				err:      tc.apiError,
			}
			controller := &Controller{
				workflowClient: client.NewWorkflowClient(executionClient, informer),
				runClient:      runClient, multiUser: tc.multiUser,
			}
			swf := newTestSWFForAPIPath()
			submitted, name, scheduledAt, err := controller.submitNewWorkflowIfNotAlreadySubmitted(context.Background(), swf, 100, 200)
			require.Nil(t, executionClient.createdWorkflow)
			if tc.multiUser {
				require.NotNil(t, runClient.request, "existing Workflows must not bypass API authorization and reconciliation")
				require.Zero(t, informer.getCalls)
				wantRequest := &api.CreateRunRequest{Run: &api.Run{
					RecurringRunId: string(swf.UID), DisplayName: swf.NextResourceName(),
					ScheduledAt: timestamppb.New(time.Unix(100, 0)),
				}}
				require.True(t, proto.Equal(wantRequest, runClient.request))
				if tc.apiError != nil {
					require.ErrorIs(t, err, tc.apiError)
					require.False(t, submitted)
					require.Empty(t, name)
					return
				}
				require.NoError(t, err)
				require.True(t, submitted)
				require.Equal(t, "persisted-run", name)
				require.Equal(t, int64(80), scheduledAt)
				swf.UpdateStatus(submitted, scheduledAt, nil, nil, time.UTC)
				require.Equal(t, int64(80), swf.Status.Trigger.LastTriggeredTime.Unix())
			} else {
				require.Nil(t, runClient.request)
				require.Equal(t, 1, informer.getCalls)
				if tc.lookupError != nil {
					require.ErrorIs(t, err, tc.lookupError)
					require.False(t, submitted)
					require.Empty(t, name)
					return
				}
				require.NoError(t, err)
				require.True(t, submitted)
				require.Equal(t, swf.NextResourceName(), name)
				require.Equal(t, int64(100), scheduledAt)
			}
		})
	}
}

// A ScheduledWorkflow created directly against Kubernetes can have a name that is
// not a valid label value. Syncing it must fail that object only, permanently.
func TestSyncHandlerFailsPermanentlyWhenNameIsNotALabelValue(t *testing.T) {
	tests := []struct {
		name        string
		swfName     string
		expectError bool
	}{
		{name: "longest label value", swfName: strings.Repeat("a", 63)},
		{name: "longer than a label value", swfName: strings.Repeat("a", 64), expectError: true},
		{name: "longest object name", swfName: strings.Repeat("a", 253), expectError: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			swf := &swfapi.ScheduledWorkflow{
				ObjectMeta: metav1.ObjectMeta{Name: tc.swfName, Namespace: "tenant-a"},
			}
			fakeSWF := swffake.NewSimpleClientset()
			fakeSWF.PrependReactor("update", "scheduledworkflows", func(action ktesting.Action) (bool, runtime.Object, error) {
				return true, action.(ktesting.UpdateAction).GetObject(), nil
			})
			informer := swfinformers.NewSharedInformerFactory(fakeSWF, 0).Scheduledworkflow().V1beta1().ScheduledWorkflows()
			require.NoError(t, informer.Informer().GetStore().Add(swf))
			controller := &Controller{
				swfClient:      client.NewScheduledWorkflowClient(fakeSWF, informer),
				workflowClient: client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{}),
				runClient:      &fakeRunClient{},
				multiUser:      true,
				location:       time.UTC,
				time:           commonutil.NewFakeTimeForEpoch(),
			}

			syncAgain, retryOnError, synced, err := controller.syncHandler(context.Background(), "tenant-a/"+tc.swfName)

			assert.False(t, syncAgain)
			assert.False(t, retryOnError)
			require.NotNil(t, synced)
			if !tc.expectError {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "tenant-a/"+tc.swfName)
			assert.Contains(t, err.Error(), "not a valid label value")
		})
	}
}

func TestSyncHandlerUpdatesObservedGenerationAcrossModeAndOneOffChanges(t *testing.T) {
	tests := []struct {
		name              string
		initial           *swfapi.ScheduledWorkflow
		wantConditionType swfapi.ScheduledWorkflowConditionType
		expectMainUpdate  bool
	}{
		{
			name: "scheduled workflow after rapid toggle keeps Enabled condition while advancing ObservedGeneration via status subresource",
			initial: &swfapi.ScheduledWorkflow{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "sched-rapid",
					Namespace:  "tenant-a",
					Generation: 3,
					Labels: map[string]string{
						commonutil.LabelKeyWorkflowScheduledWorkflowName: "sched-rapid",
						commonutil.LabelKeyScheduledWorkflowEnabled:      "true",
						commonutil.LabelKeyScheduledWorkflowStatus:       string(swfapi.ScheduledWorkflowEnabled),
					},
				},
				Spec: swfapi.ScheduledWorkflowSpec{
					Enabled: true,
					Trigger: swfapi.Trigger{
						PeriodicSchedule: &swfapi.PeriodicSchedule{
							StartTime:      commonutil.Metav1TimePointer(metav1.NewTime(time.Unix(1000, 0))),
							IntervalSecond: 60,
						},
					},
				},
				Status: swfapi.ScheduledWorkflowStatus{
					ObservedGeneration: 1,
					Conditions: []swfapi.ScheduledWorkflowCondition{
						{
							Type:    swfapi.ScheduledWorkflowEnabled,
							Status:  "True",
							Reason:  string(swfapi.ScheduledWorkflowEnabled),
							Message: "The schedule is enabled.",
						},
					},
				},
			},
			wantConditionType: swfapi.ScheduledWorkflowEnabled,
		},
		{
			name: "one-off workflow disabled keeps Running condition while advancing ObservedGeneration via status subresource",
			initial: &swfapi.ScheduledWorkflow{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "oneoff-disable",
					Namespace:  "tenant-a",
					Generation: 2,
					Labels: map[string]string{
						commonutil.LabelKeyWorkflowScheduledWorkflowName: "oneoff-disable",
						commonutil.LabelKeyScheduledWorkflowEnabled:      "false",
						commonutil.LabelKeyScheduledWorkflowStatus:       string(swfapi.ScheduledWorkflowRunning),
					},
				},
				Spec: swfapi.ScheduledWorkflowSpec{
					Enabled: false,
				},
				Status: swfapi.ScheduledWorkflowStatus{
					ObservedGeneration: 1,
					Conditions: []swfapi.ScheduledWorkflowCondition{
						{
							Type:    swfapi.ScheduledWorkflowRunning,
							Status:  "True",
							Reason:  string(swfapi.ScheduledWorkflowRunning),
							Message: "The one-off schedule is running.",
						},
					},
				},
			},
			wantConditionType: swfapi.ScheduledWorkflowRunning,
		},
		{
			name: "missing label triggers metadata update before status subresource write",
			initial: &swfapi.ScheduledWorkflow{
				ObjectMeta: metav1.ObjectMeta{Name: "sched-with-label", Namespace: "tenant-a", Generation: 2},
				Spec: swfapi.ScheduledWorkflowSpec{
					Enabled: false,
				},
				Status: swfapi.ScheduledWorkflowStatus{
					ObservedGeneration: 1,
					Conditions: []swfapi.ScheduledWorkflowCondition{
						{
							Type:    swfapi.ScheduledWorkflowRunning,
							Status:  "True",
							Reason:  string(swfapi.ScheduledWorkflowRunning),
							Message: "The one-off schedule is running.",
						},
					},
				},
			},
			wantConditionType: swfapi.ScheduledWorkflowRunning,
			expectMainUpdate:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			swf := tc.initial.DeepCopy()
			var mainUpdated *swfapi.ScheduledWorkflow
			var statusUpdated *swfapi.ScheduledWorkflow
			fakeSWF := swffake.NewSimpleClientset()
			fakeSWF.PrependReactor("update", "scheduledworkflows", func(action ktesting.Action) (bool, runtime.Object, error) {
				obj := action.(ktesting.UpdateAction).GetObject().(*swfapi.ScheduledWorkflow).DeepCopy()
				if action.GetSubresource() == "status" {
					statusUpdated = obj.DeepCopy()
					return true, obj, nil
				}
				mainUpdated = obj.DeepCopy()
				// Emulate Kubernetes stripping status on main-resource PUT when /status subresource is enabled.
				obj.Status = swf.Status
				return true, obj, nil
			})
			informer := swfinformers.NewSharedInformerFactory(fakeSWF, 0).Scheduledworkflow().V1beta1().ScheduledWorkflows()
			require.NoError(t, informer.Informer().GetStore().Add(swf))
			controller := &Controller{
				swfClient:      client.NewScheduledWorkflowClient(fakeSWF, informer),
				workflowClient: client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{}),
				runClient:      &fakeRunClient{},
				multiUser:      true,
				location:       time.UTC,
				time:           commonutil.NewFakeTimeForEpoch(),
			}

			_, _, _, err := controller.syncHandler(context.Background(), "tenant-a/"+swf.Name)
			require.NoError(t, err)
			if tc.expectMainUpdate {
				require.NotNil(t, mainUpdated, "expected metadata label Update on main resource")
			} else {
				require.Nil(t, mainUpdated, "status-only update must not call main Update")
			}
			require.NotNil(t, statusUpdated, "expected UpdateStatus on /status subresource")
			assert.Equal(t, swf.Generation, statusUpdated.Status.ObservedGeneration)
			require.Len(t, statusUpdated.Status.Conditions, 1)
			assert.Equal(t, tc.wantConditionType, statusUpdated.Status.Conditions[0].Type)
		})
	}
}

func TestSyncHandlerRecordsValidSwflistDuration(t *testing.T) {
	const maxExpectedSeconds = 3600.0

	t.Run("ok observation", func(t *testing.T) {
		histogram, ok := processNextItemOperationDuration.WithLabelValues("swflist", "ok").(prometheus.Histogram)
		require.True(t, ok)

		var before dto.Metric
		require.NoError(t, histogram.Write(&before))

		swf := &swfapi.ScheduledWorkflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "sched-metric-ok",
				Namespace:  "tenant-a",
				Generation: 1,
			},
			Spec: swfapi.ScheduledWorkflowSpec{Enabled: false},
		}
		fakeSWF := swffake.NewSimpleClientset()
		fakeSWF.PrependReactor("update", "scheduledworkflows", func(action ktesting.Action) (bool, runtime.Object, error) {
			return true, action.(ktesting.UpdateAction).GetObject().(*swfapi.ScheduledWorkflow).DeepCopy(), nil
		})
		informer := swfinformers.NewSharedInformerFactory(fakeSWF, 0).Scheduledworkflow().V1beta1().ScheduledWorkflows()
		require.NoError(t, informer.Informer().GetStore().Add(swf))
		controller := &Controller{
			swfClient:      client.NewScheduledWorkflowClient(fakeSWF, informer),
			workflowClient: client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{}),
			runClient:      &fakeRunClient{},
			multiUser:      true,
			location:       time.UTC,
			time:           commonutil.NewFakeTimeForEpoch(),
		}

		_, _, _, err := controller.syncHandler(context.Background(), "tenant-a/"+swf.Name)
		require.NoError(t, err)

		var after dto.Metric
		require.NoError(t, histogram.Write(&after))
		require.Equal(t, before.GetHistogram().GetSampleCount()+1, after.GetHistogram().GetSampleCount())
		deltaSeconds := after.GetHistogram().GetSampleSum() - before.GetHistogram().GetSampleSum()
		assert.GreaterOrEqual(t, deltaSeconds, 0.0)
		assert.Less(t, deltaSeconds, maxExpectedSeconds, "swflist ok duration must be measured from time.Now(), not zero time.Time{}")
	})

	t.Run("error observation", func(t *testing.T) {
		histogram, ok := processNextItemOperationDuration.WithLabelValues("swflist", "error").(prometheus.Histogram)
		require.True(t, ok)

		var before dto.Metric
		require.NoError(t, histogram.Write(&before))

		listErr := errors.New("list active workflows boom")
		swf := &swfapi.ScheduledWorkflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "sched-metric-err",
				Namespace:  "tenant-a",
				Generation: 1,
			},
			Spec: swfapi.ScheduledWorkflowSpec{Enabled: false},
		}
		fakeSWF := swffake.NewSimpleClientset()
		informer := swfinformers.NewSharedInformerFactory(fakeSWF, 0).Scheduledworkflow().V1beta1().ScheduledWorkflows()
		require.NoError(t, informer.Informer().GetStore().Add(swf))
		controller := &Controller{
			swfClient:      client.NewScheduledWorkflowClient(fakeSWF, informer),
			workflowClient: client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{listErr: listErr}),
			runClient:      &fakeRunClient{},
			multiUser:      true,
			location:       time.UTC,
			time:           commonutil.NewFakeTimeForEpoch(),
		}

		_, retry, _, err := controller.syncHandler(context.Background(), "tenant-a/"+swf.Name)
		require.Error(t, err)
		assert.True(t, retry)
		assert.Contains(t, err.Error(), "can't fetch active workflows")
		assert.ErrorIs(t, err, listErr)

		var after dto.Metric
		require.NoError(t, histogram.Write(&after))
		require.Equal(t, before.GetHistogram().GetSampleCount()+1, after.GetHistogram().GetSampleCount())
		deltaSeconds := after.GetHistogram().GetSampleSum() - before.GetHistogram().GetSampleSum()
		assert.GreaterOrEqual(t, deltaSeconds, 0.0)
		assert.Less(t, deltaSeconds, maxExpectedSeconds, "swflist error duration must be measured from time.Now(), not zero time.Time{}")
	})
}

func TestSyncHandlerSubmitErrorMessagePreservesCause(t *testing.T) {
	submitErr := errors.New("api create run failed")
	swf := newTestSWFForAPIPath().Get()
	swf.Name = "sched-submit-err"
	swf.Namespace = "tenant-a"
	swf.Spec.Enabled = true
	swf.Spec.MaxConcurrency = commonutil.Int64Pointer(1)
	swf.CreationTimestamp = metav1.NewTime(time.Unix(100, 0))
	swf.Spec.PeriodicSchedule = &swfapi.PeriodicSchedule{IntervalSecond: 60}
	fakeSWF := swffake.NewSimpleClientset()
	informer := swfinformers.NewSharedInformerFactory(fakeSWF, 0).Scheduledworkflow().V1beta1().ScheduledWorkflows()
	require.NoError(t, informer.Informer().GetStore().Add(swf))
	controller := &Controller{
		swfClient:      client.NewScheduledWorkflowClient(fakeSWF, informer),
		workflowClient: client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{}),
		runClient:      &fakeRunClient{createRunErr: submitErr},
		multiUser:      true,
		location:       time.UTC,
		time:           commonutil.NewRealTime(),
	}

	_, retry, _, err := controller.syncHandler(context.Background(), "tenant-a/"+swf.Name)
	require.Error(t, err)
	assert.True(t, retry)
	assert.Contains(t, err.Error(), "can't submit next workflow")
	assert.NotContains(t, err.Error(), "can't fetch completed workflows")
	assert.ErrorIs(t, err, submitErr)
}
