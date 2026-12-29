// Copyright 2026 The Kubeflow Authors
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
	"net"
	"testing"
	"time"

	api "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	apicommon "github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/server"
	commonutil "github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/crd/controller/scheduledworkflow/client"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	swffake "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/fake"
	swfinformers "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/informers/externalversions"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
)

type retryingRunServiceClient struct {
	fakeRunServiceClient
	calls int
	keys  []string
	hints []int64
}

func (f *retryingRunServiceClient) CreateRun(ctx context.Context, request *api.CreateRunRequest, opts ...grpc.CallOption) (*api.Run, error) {
	f.calls++
	f.keys = append(f.keys, request.Run.DisplayName)
	f.hints = append(f.hints, request.Run.ScheduledAt.AsTime().Unix())
	if f.calls == 1 {
		return nil, errors.New("workflow creation temporarily failed after claim")
	}
	return &api.Run{DisplayName: f.keys[0], ScheduledAt: timestamppb.New(time.Unix(200, 0))}, nil
}

func TestSyncHandlerNoCatchupRetainsRequestKeyAfterSubmissionAndStatusFailures(t *testing.T) {
	swf := newTestSWFForAPIPath()
	swf.APIVersion = swfapi.SchemeGroupVersion.String()
	swf.Spec.Enabled = true
	swf.CreationTimestamp = metav1.NewTime(time.Unix(100, 0))
	swf.Spec.NoCatchup = commonutil.BoolPointer(true)
	swf.Spec.PeriodicSchedule = &swfapi.PeriodicSchedule{IntervalSecond: 10}
	fakeSWF := swffake.NewSimpleClientset(swf.Get())
	informer := swfinformers.NewSharedInformerFactory(fakeSWF, 0).Scheduledworkflow().V1beta1().ScheduledWorkflows()
	require.NoError(t, informer.Informer().GetStore().Add(swf.Get()))
	updates := 0
	var updated *swfapi.ScheduledWorkflow
	fakeSWF.PrependReactor("update", "scheduledworkflows", func(action ktesting.Action) (bool, runtime.Object, error) {
		updates++
		if updates == 1 {
			return true, nil, errors.New("status update temporarily failed")
		}
		updated = action.(ktesting.UpdateAction).GetObject().(*swfapi.ScheduledWorkflow).DeepCopy()
		return true, updated, nil
	})
	runs := &retryingRunServiceClient{}
	c := &Controller{
		swfClient:      client.NewScheduledWorkflowClient(fakeSWF, informer),
		workflowClient: client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{}),
		runClient:      runs, multiUser: true, location: time.UTC,
	}
	for i, now := range []int64{200, 300, 400} {
		c.time = &recurringRunRecoveryClock{now: now}
		_, retry, _, err := c.syncHandler(context.Background(), swf.Namespace+"/"+swf.Name)
		if i < 2 {
			require.Error(t, err)
			require.True(t, retry)
		} else {
			require.NoError(t, err)
		}
	}
	require.Equal(t, []string{swf.NextResourceName(), swf.NextResourceName(), swf.NextResourceName()}, runs.keys)
	require.Equal(t, []int64{200, 300, 400}, runs.hints)
	require.NotNil(t, updated)
	require.Equal(t, int64(200), updated.Status.Trigger.LastTriggeredTime.Unix())
	require.Equal(t, int64(1), *updated.Status.Trigger.LastIndex)
}

type recurringRunRecoveryClock struct{ now int64 }

func (c *recurringRunRecoveryClock) Now() time.Time { return time.Unix(c.now, 0) }

const (
	scheduleHeader    = "kubeflow-userid"
	schedulerIdentity = "system:serviceaccount:kubeflow:ml-pipeline-scheduledworkflow"
)

type scheduleRunReview struct{}

func (scheduleRunReview) Create(_ context.Context, review *authv1.SubjectAccessReview, _ metav1.CreateOptions) (*authv1.SubjectAccessReview, error) {
	attrs := review.Spec.ResourceAttributes
	allowed := false
	if attrs.Namespace == "ns1" && attrs.Group == "pipelines.kubeflow.org" && attrs.Resource == "runs" {
		switch review.Spec.User {
		case schedulerIdentity:
			allowed = attrs.Verb == "create"
		case "viewer@example.com":
			allowed = attrs.Verb == "get"
		case "user@google.com":
			allowed = attrs.Verb == "get" || attrs.Verb == "create"
		}
	}
	return &authv1.SubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
}

func scheduledRunClient(t *testing.T, manager *resource.ResourceManager) api.RunServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	api.RegisterRunServiceServer(srv, server.NewRunServer(manager, &server.RunServerOptions{}))
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///schedule",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return api.NewRunServiceClient(conn)
}

type recordingRunClient struct {
	api.RunServiceClient
	run      *api.Run
	requests []*api.CreateRunRequest
}

func (f *recordingRunClient) CreateRun(ctx context.Context, req *api.CreateRunRequest, opts ...grpc.CallOption) (*api.Run, error) {
	f.requests = append(f.requests, req)
	run, err := f.RunServiceClient.CreateRun(ctx, req, opts...)
	f.run = run
	return run, err
}

func TestSyncHandlerAcknowledgesDeletedRunAfterStatusFailure(t *testing.T) {
	// Match the multi-user install header and unprefixed service account identity.
	originalHeader, originalPrefix := viper.Get(apicommon.KubeflowUserIDHeader), viper.Get(apicommon.KubeflowUserIDPrefix)
	viper.Set(apicommon.KubeflowUserIDHeader, scheduleHeader)
	viper.Set(apicommon.KubeflowUserIDPrefix, "")
	originalMultiUser := viper.Get(apicommon.MultiUserMode)
	originalNamespace := viper.Get(apicommon.PodNamespace)
	viper.Set(apicommon.MultiUserMode, "true")
	viper.Set(apicommon.PodNamespace, "ns1")
	t.Cleanup(func() {
		viper.Set(apicommon.KubeflowUserIDHeader, originalHeader)
		viper.Set(apicommon.KubeflowUserIDPrefix, originalPrefix)
		viper.Set(apicommon.MultiUserMode, originalMultiUser)
		viper.Set(apicommon.PodNamespace, originalNamespace)
	})
	proxy.InitializeConfigWithEmptyForTests()
	clock := &recurringRunRecoveryClock{now: 200}
	clients, err := resource.NewFakeClientManager(clock, commonutil.NewUUIDGenerator())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, clients.Close()) })
	clients.SubjectAccessReviewClientFake = scheduleRunReview{}
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	experiment, err := manager.CreateExperiment(&model.Experiment{Name: "recovery", Namespace: "ns1"})
	require.NoError(t, err)
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(scheduleHeader, "user@google.com"))
	job, err := manager.CreateJob(ctx, &model.Job{
		DisplayName: "recovery", K8SName: "recovery", Namespace: "ns1", ExperimentId: experiment.UUID,
		Enabled: true, MaxConcurrency: 1, NoCatchup: true,
		Trigger: model.Trigger{PeriodicSchedule: model.PeriodicSchedule{
			PeriodicScheduleStartTimeInSec: commonutil.Int64Pointer(290), IntervalSecond: commonutil.Int64Pointer(10),
		}},
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(`{
"pipelineInfo":{"name":"recovery"},"schemaVersion":"2.1.0",
"root":{"dag":{"tasks":{"main":{"componentRef":{"name":"main"},"taskInfo":{"name":"main"}}}}},
"components":{"main":{"executorLabel":"main"}},
"deploymentSpec":{"executors":{"main":{"container":{"image":"alpine","command":["echo","hello"]}}}}
}`)},
	})
	require.NoError(t, err)
	swf, err := clients.SwfClient().ScheduledWorkflow(job.Namespace).Get(ctx, job.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	fakeSWF := swffake.NewSimpleClientset()
	informer := swfinformers.NewSharedInformerFactory(fakeSWF, 0).Scheduledworkflow().V1beta1().ScheduledWorkflows()
	require.NoError(t, informer.Informer().GetStore().Add(swf))
	statusUpdateCount := 0
	var updated *swfapi.ScheduledWorkflow
	fakeSWF.PrependReactor("update", "scheduledworkflows", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.UpdateAction).GetObject().(*swfapi.ScheduledWorkflow).DeepCopy()
		if action.GetSubresource() == "status" {
			statusUpdateCount++
			if statusUpdateCount == 2 {
				return true, nil, errors.New("status temporarily unavailable")
			}
		}
		updated = obj
		require.NoError(t, informer.Informer().GetStore().Update(updated))
		if action.GetSubresource() == "status" {
			_, err := clients.SwfClient().ScheduledWorkflow(job.Namespace).UpdateStatus(ctx, updated)
			return true, updated, err
		}
		_, err := clients.SwfClient().ScheduledWorkflow(job.Namespace).Update(ctx, updated)
		return true, updated, err
	})
	rpc := scheduledRunClient(t, manager)
	runs := &recordingRunClient{RunServiceClient: rpc}
	c := &Controller{
		swfClient:          client.NewScheduledWorkflowClient(fakeSWF, informer),
		workflowClient:     client.NewWorkflowClient(&fakeExecutionClient{}, &fakeExecutionInformer{}),
		runClient:          runs,
		multiUser:          true,
		location:           time.UTC,
		time:               clock,
		userIdentityHeader: scheduleHeader,
		userIdentityValue:  schedulerIdentity,
	}
	key := swf.Namespace + "/" + swf.Name
	// Establish stable conditions, labels and empty history before the first tick.
	_, _, _, err = c.syncHandler(ctx, key)
	require.NoError(t, err)
	require.Equal(t, 1, statusUpdateCount)
	require.Nil(t, runs.run)
	require.Nil(t, updated.Status.Trigger.LastIndex)

	clock.now = 300
	// A read-only identity cannot consume a due tick.
	as := func(user string) context.Context {
		return metadata.NewOutgoingContext(context.Background(), metadata.Pairs(scheduleHeader, user))
	}
	viewer := as("viewer@example.com")
	_, err = rpc.CreateRun(viewer, &api.CreateRunRequest{Run: &api.Run{
		RecurringRunId: job.UUID, DisplayName: "denied", ScheduledAt: timestamppb.New(clock.Now()),
	}})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
	require.Zero(t, clients.ExecClientFake.GetWorkflowCount())
	_, retry, _, err := c.syncHandler(ctx, key)
	require.ErrorContains(t, err, "status temporarily unavailable")
	require.True(t, retry)
	require.NotNil(t, runs.run)
	firstRun := runs.run
	require.Equal(t, int64(300), firstRun.ScheduledAt.Seconds)
	state, err := clients.JobStore().GetRecurringRunState(job.UUID)
	require.NoError(t, err)
	require.False(t, state.Pending)
	require.Equal(t, int64(1), state.LastRunIndex)
	// The deployed scheduler can create runs, but cannot read them.
	require.Len(t, runs.requests, 1)
	request := runs.requests[0]
	stored, err := manager.GetRun(firstRun.RunId)
	require.NoError(t, err)
	execution, err := clients.ExecClientFake.Execution(job.Namespace).Get(ctx, stored.K8SName, metav1.GetOptions{})
	require.NoError(t, err)
	labels := execution.ExecutionObjectMeta().Labels
	require.Equal(t, firstRun.RunId, labels[commonutil.LabelKeyWorkflowRunId])
	require.Equal(t, job.K8SName, labels[commonutil.LabelKeyWorkflowScheduledWorkflowName])
	require.Equal(t, "300", labels[commonutil.LabelKeyWorkflowEpoch])
	require.Equal(t, "1", labels[commonutil.LabelKeyWorkflowIndex])
	ack := &api.Run{
		RunId: stored.UUID, Namespace: job.Namespace, ExperimentId: experiment.UUID,
		RecurringRunId: job.UUID, DisplayName: request.Run.DisplayName,
		CreatedAt:   timestamppb.New(time.Unix(stored.CreatedAtInSec, 0)),
		ScheduledAt: timestamppb.New(time.Unix(300, 0)),
	}
	require.True(t, proto.Equal(ack, firstRun), "expected only the scheduler acknowledgement")
	_, err = rpc.GetRun(as(schedulerIdentity), &api.GetRunRequest{RunId: firstRun.RunId})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
	replay, err := rpc.CreateRun(as(schedulerIdentity), request)
	require.NoError(t, err)
	require.True(t, proto.Equal(ack, replay))
	viewed, err := rpc.GetRun(viewer, &api.GetRunRequest{RunId: firstRun.RunId})
	require.NoError(t, err)
	require.Equal(t, firstRun.RunId, viewed.RunId)
	_, err = rpc.CreateRun(viewer, request)
	require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
	readable, err := rpc.CreateRun(as("user@google.com"), request)
	require.NoError(t, err)
	require.Equal(t, firstRun.RunId, readable.RunId)
	require.NotNil(t, readable.GetPipelineSpec())
	require.Equal(t, 1, clients.ExecClientFake.GetWorkflowCount())

	// The API committed the tick, but the controller has not acknowledged it.
	// Retention or a user may delete the run while the controller is recovering.
	require.NoError(t, manager.DeleteRun(ctx, firstRun.RunId))

	clock.now = 400
	again, retry, _, err := c.syncHandler(ctx, key)
	require.NoError(t, err)
	require.True(t, again)
	require.False(t, retry)
	require.True(t, proto.Equal(ack, runs.run), "deleted ticks must return the same acknowledgement")
	require.NotNil(t, updated)
	require.Equal(t, int64(1), *updated.Status.Trigger.LastIndex)
	require.Equal(t, int64(300), updated.Status.Trigger.LastTriggeredTime.Unix(), "acknowledge the consumed tick's original API time")
	require.Equal(t, 3, statusUpdateCount)
	require.Len(t, runs.requests, 2)
	require.Equal(t, runs.requests[0].Run.DisplayName, runs.requests[1].Run.DisplayName)
	require.Zero(t, clients.ExecClientFake.GetWorkflowCount(), "acknowledgement must not recreate the deleted Workflow")
	_, err = manager.GetRun(firstRun.RunId)
	require.Error(t, err, "acknowledgement must not recreate the deleted database row")
	afterAcknowledgement, err := clients.JobStore().GetRecurringRunState(job.UUID)
	require.NoError(t, err)
	require.Equal(t, state, afterAcknowledgement)

	// The refreshed controller cursor requests a new key for the next due tick.
	clock.now = 500
	again, retry, _, err = c.syncHandler(ctx, key)
	require.NoError(t, err)
	require.True(t, again)
	require.False(t, retry)
	require.NotEqual(t, firstRun.RunId, runs.run.RunId)
	require.Equal(t, int64(500), runs.run.ScheduledAt.Seconds)
	require.Len(t, runs.requests, 3)
	require.NotEqual(t, runs.requests[0].Run.DisplayName, runs.requests[2].Run.DisplayName)
	require.Equal(t, 1, clients.ExecClientFake.GetWorkflowCount())
	nextState, err := clients.JobStore().GetRecurringRunState(job.UUID)
	require.NoError(t, err)
	require.Equal(t, int64(2), nextState.LastRunIndex)
	require.Equal(t, int64(500), nextState.LastScheduledAtInSec)
	require.False(t, nextState.Pending)
}
