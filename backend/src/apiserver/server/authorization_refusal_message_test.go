// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// A request that addresses a resource by ID carries neither the namespace the
// resource is stored in nor its name. A caller who is refused must not learn
// them from the refusal, whether the caller is denied by RBAC or sent no
// identity at all.
func TestAuthorizationRefusalsOmitStoredNamespaceAndName(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	initEnvVars()

	clients, err := resource.NewFakeClientManager(util.NewFakeTimeForEpoch(), util.NewUUIDGenerator())
	require.NoError(t, err)
	defer clients.Close()
	clients.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})

	// Every stored value below starts with this prefix and no request contains it.
	const stored = "restricted-"
	const namespace = stored + "namespace"
	experiment, err := manager.CreateExperiment(&model.Experiment{Name: stored + "experiment", Namespace: namespace})
	require.NoError(t, err)
	run, err := clients.RunStore().CreateRun(&model.Run{
		UUID: "7f1c2a7e-6d0b-4c58-9a57-0c5f4b1d2e01", DisplayName: stored + "run", K8SName: stored + "workflow",
		Namespace: namespace, ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)
	job, err := clients.JobStore().CreateJob(&model.Job{
		UUID: "7f1c2a7e-6d0b-4c58-9a57-0c5f4b1d2e02", DisplayName: stored + "recurring-run", K8SName: stored + "scheduled-workflow",
		Namespace: namespace, ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)
	pipeline, err := manager.CreatePipeline(&model.Pipeline{Name: stored + "pipeline", Namespace: namespace})
	require.NoError(t, err)
	artifact, err := clients.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: namespace, Type: model.ArtifactType(apiv2.Artifact_Artifact), Name: stored + "artifact",
	})
	require.NoError(t, err)

	experiments := createExperimentServer(manager)
	runs := createRunServer(manager)
	jobs := createJobServer(manager)
	pipelines := createPipelineServer(manager, http.DefaultClient)
	uploads := NewPipelineUploadServer(manager, &PipelineUploadServerOptions{})
	artifacts := createArtifactServer(manager)

	newRun := func(namespace string) *apiv2.CreateRunRequest {
		return &apiv2.CreateRunRequest{Run: &apiv2.Run{DisplayName: "new-run", ExperimentId: experiment.UUID, Namespace: namespace}}
	}
	newRecurringRun := func(namespace string) *apiv2.CreateRecurringRunRequest {
		return &apiv2.CreateRecurringRunRequest{RecurringRun: &apiv2.RecurringRun{
			DisplayName: "new-recurring-run", ExperimentId: experiment.UUID, Namespace: namespace,
			MaxConcurrency: 1, Mode: apiv2.RecurringRun_ENABLE,
			Trigger:        &apiv2.Trigger{Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{Cron: "1 * * * *"}}},
			PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: mustTestPipelineSpec(t)},
		}}
	}

	// Requests that are refused by the authorization check itself.
	requests := map[string]func(ctx context.Context) error{
		"GetExperiment": func(ctx context.Context) error {
			_, err := experiments.GetExperiment(ctx, &apiv2.GetExperimentRequest{ExperimentId: experiment.UUID})
			return err
		},
		"GetRun": func(ctx context.Context) error {
			_, err := runs.GetRun(ctx, &apiv2.GetRunRequest{RunId: run.UUID})
			return err
		},
		"ListRuns by experiment": func(ctx context.Context) error {
			_, err := runs.ListRuns(ctx, &apiv2.ListRunsRequest{ExperimentId: experiment.UUID})
			return err
		},
		"CreateRun in experiment": func(ctx context.Context) error {
			_, err := runs.CreateRun(ctx, newRun(""))
			return err
		},
		"GetRecurringRun": func(ctx context.Context) error {
			_, err := jobs.GetRecurringRun(ctx, &apiv2.GetRecurringRunRequest{RecurringRunId: job.UUID})
			return err
		},
		"ListRecurringRuns by experiment": func(ctx context.Context) error {
			_, err := jobs.ListRecurringRuns(ctx, &apiv2.ListRecurringRunsRequest{ExperimentId: experiment.UUID})
			return err
		},
		"CreateRecurringRun in experiment": func(ctx context.Context) error {
			_, err := jobs.CreateRecurringRun(ctx, newRecurringRun(""))
			return err
		},
		"GetPipeline": func(ctx context.Context) error {
			_, err := pipelines.GetPipeline(ctx, &apiv2.GetPipelineRequest{PipelineId: pipeline.UUID})
			return err
		},
		"ListPipelineVersions": func(ctx context.Context) error {
			_, err := pipelines.ListPipelineVersions(ctx, &apiv2.ListPipelineVersionsRequest{PipelineId: pipeline.UUID})
			return err
		},
		"GetArtifact": func(ctx context.Context) error {
			_, err := artifacts.GetArtifact(ctx, &apiv2.GetArtifactRequest{ArtifactId: artifact.UUID})
			return err
		},
	}
	// Requests that are refused before authorization because the namespace they
	// claim is not the experiment's.
	mismatches := map[string]func(ctx context.Context) error{
		"CreateRun in another namespace": func(ctx context.Context) error {
			_, err := runs.CreateRun(ctx, newRun("another-namespace"))
			return err
		},
		"CreateRecurringRun in another namespace": func(ctx context.Context) error {
			_, err := jobs.CreateRecurringRun(ctx, newRecurringRun("another-namespace"))
			return err
		},
	}

	denied := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		common.GetKubeflowUserIDHeader(), common.GetKubeflowUserIDPrefix()+"outsider@example.com"))
	callers := []struct {
		name     string
		ctx      context.Context
		wantCode codes.Code
	}{
		{name: "denied user", ctx: denied, wantCode: codes.PermissionDenied},
		{name: "no identity", ctx: context.Background(), wantCode: codes.Unauthenticated},
	}
	for _, caller := range callers {
		for name, request := range requests {
			t.Run(caller.name+"/"+name, func(t *testing.T) {
				assertRefusalOmits(t, request(caller.ctx), caller.wantCode, stored)
			})
		}
		t.Run(caller.name+"/UploadPipelineVersion", func(t *testing.T) {
			body, writer := setupWriter("")
			setWriterWithBuffer(FormFileKey, "pipeline.yaml", v2SpecHelloWorld, writer)
			req := httptest.NewRequest(http.MethodPost, "/apis/v2/pipelines/upload_version?pipelineid="+pipeline.UUID, body)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			for _, id := range metadata.ValueFromIncomingContext(caller.ctx, common.GetKubeflowUserIDHeader()) {
				req.Header.Add(common.GetKubeflowUserIDHeader(), id)
			}
			reply := httptest.NewRecorder()
			uploads.UploadPipelineVersion(reply, req)
			require.Equal(t, 4, reply.Code/100, reply.Body.String())
			if caller.wantCode == codes.PermissionDenied {
				assert.Contains(t, reply.Body.String(), "permission to create pipelines.pipelines.kubeflow.org")
			} else {
				assert.Contains(t, reply.Body.String(), "authentication failed")
			}
			assert.NotContains(t, reply.Body.String(), stored)
		})
	}
	for name, request := range mismatches {
		t.Run(name, func(t *testing.T) {
			assertRefusalOmits(t, request(denied), codes.InvalidArgument, stored)
		})
	}
}

// assertRefusalOmits checks the status that apiServerInterceptor would send to
// the client for err.
func assertRefusalOmits(t *testing.T, err error, wantCode codes.Code, stored string) {
	t.Helper()
	require.Error(t, err)
	reply := status.Convert(util.ToGRPCError(err))
	assert.Equal(t, wantCode, reply.Code(), reply.Message())
	assert.NotContains(t, reply.Message(), stored)
	for _, detail := range reply.Proto().GetDetails() {
		assert.NotContains(t, string(detail.GetValue()), stored)
	}
}
