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
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/structpb"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

func createJobServer(resourceManager *resource.ResourceManager) *JobServer {
	return &JobServer{
		BaseJobServer: &BaseJobServer{
			resourceManager: resourceManager,
			options: &JobServerOptions{
				CollectMetrics: false,
			},
		},
	}
}

func TestListRecurringRuns_MultiUser(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	userIdentity := "user@google.com"
	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + userIdentity})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	clients, manager, experiment := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)

	pipelineSpecStruct := &structpb.Struct{}
	yaml.Unmarshal([]byte(v2SpecHelloWorld), pipelineSpecStruct)

	apiRecurringRun := &apiv2.RecurringRun{
		DisplayName:    "recurring_run_1",
		Mode:           apiv2.RecurringRun_ENABLE,
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: experiment.UUID,
	}

	_, err := server.CreateRecurringRun(ctx, &apiv2.CreateRecurringRunRequest{RecurringRun: apiRecurringRun})
	assert.Nil(t, err)

	expectedRecurringRun := &apiv2.RecurringRun{
		RecurringRunId: "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "recurring_run_1",
		ServiceAccount: "pipeline-runner",
		Mode:           apiv2.RecurringRun_ENABLE,
		Namespace:      "ns1",
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		CreatedAt:      timestamppb.New(time.Unix(2, 0)),
		UpdatedAt:      timestamppb.New(time.Unix(2, 0)),
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		Status:       apiv2.RecurringRun_ENABLED,
		ExperimentId: experiment.UUID,
		Reconciliation: &apiv2.RecurringRun_Reconciliation{
			State: apiv2.RecurringRun_Reconciliation_PENDING,
		},
	}

	expectedRecurringRunsList := []*apiv2.RecurringRun{expectedRecurringRun}

	// List API should fail in multi-user mode for empty requests
	actualRecurringRunsList, err := server.ListRecurringRuns(ctx, &apiv2.ListRecurringRunsRequest{})
	assert.NotNil(t, err)
	assert.Nil(t, actualRecurringRunsList)

	actualRecurringRunsList2, err := server.ListRecurringRuns(ctx, &apiv2.ListRecurringRunsRequest{
		ExperimentId: experiment.UUID,
	})
	actualRecurringRunsList2.RecurringRuns[0].RuntimeConfig.Parameters = map[string]*structpb.Value{
		"param1": structpb.NewStringValue("world"),
	}
	assert.Nil(t, err)
	assert.Equal(t, 1, len(actualRecurringRunsList2.RecurringRuns))
	assert.Equal(t, expectedRecurringRunsList, actualRecurringRunsList2.RecurringRuns)
}

func TestCreateRecurringRun_MultiuserAuthenticatesBeforeConversion(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)

	// The recurring run has no name, so converting it fails. A caller without an
	// identity must be refused before the conversion is attempted.
	request := &apiv2.CreateRecurringRunRequest{RecurringRun: &apiv2.RecurringRun{Namespace: "ns1"}}
	_, err := server.CreateRecurringRun(context.Background(), request)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unauthenticated))

	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	ctx := metadata.NewIncomingContext(context.Background(), md)
	_, err = server.CreateRecurringRun(ctx, request)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Recurring run's name cannot be empty")
}

func TestCreateJob_PrivatePipelineVersionUnauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })
	clients, manager, experiment := initWithExperiment(t)
	defer clients.Close()
	privatePipeline, err := manager.CreatePipeline(&model.Pipeline{Name: "private-pipeline", Namespace: "ns2"})
	require.NoError(t, err)
	pipelineStore, ok := clients.PipelineStore().(*storage.PipelineStore)
	require.True(t, ok)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(NonDefaultFakeUUID, nil))
	privateVersion, err := manager.CreatePipelineVersion(&model.PipelineVersion{
		Name:         "private-version",
		PipelineId:   privatePipeline.UUID,
		PipelineSpec: model.LargeText(testIRPipeline),
	})
	require.NoError(t, err)
	require.NotEqual(t, privatePipeline.UUID, privateVersion.UUID)

	reviewClient := &recordingSubjectAccessReviewClient{
		authorize: func(attributes authorizationv1.ResourceAttributes) bool {
			return attributes.Resource != common.RbacResourceTypePipelines
		},
	}
	clients.SubjectAccessReviewClientFake = reviewClient
	manager = resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	server := createJobServer(manager)
	_, err = server.createJob(ctx, &model.Job{
		DisplayName:  "private-pipeline-job",
		ExperimentId: experiment.UUID,
		Namespace:    experiment.Namespace,
		PipelineSpec: model.PipelineSpec{PipelineVersionId: privateVersion.UUID},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PermissionDenied")
	require.Len(t, reviewClient.requests, 2)
	assert.Equal(t, authorizationv1.ResourceAttributes{
		Namespace: "ns2",
		Verb:      common.RbacResourceVerbGet,
		Group:     common.RbacPipelinesGroup,
		Version:   common.RbacPipelinesVersion,
		Resource:  common.RbacResourceTypePipelines,
		Name:      privatePipeline.Name,
	}, reviewClient.requests[1])
}

func TestCreateJob_PrivatePipelineVersionMustMatchDestinationNamespace(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })
	clients, manager, experiment := initWithExperiment(t)
	defer clients.Close()
	privatePipeline, err := manager.CreatePipeline(&model.Pipeline{Name: "private-pipeline", Namespace: "ns2"})
	require.NoError(t, err)
	pipelineStore, ok := clients.PipelineStore().(*storage.PipelineStore)
	require.True(t, ok)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(NonDefaultFakeUUID, nil))
	privateVersion, err := manager.CreatePipelineVersion(&model.PipelineVersion{
		Name:         "private-version",
		PipelineId:   privatePipeline.UUID,
		PipelineSpec: model.LargeText(testIRPipeline),
	})
	require.NoError(t, err)
	require.NotEqual(t, privatePipeline.UUID, privateVersion.UUID)

	// Model the scheduled-workflow controller, whose cluster-wide pipeline read
	// permission must not let a namespaced recurring-run resource reference a
	// different tenant's private pipeline.
	reviewClient := &recordingSubjectAccessReviewClient{allowed: true}
	clients.SubjectAccessReviewClientFake = reviewClient
	manager = resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "system:serviceaccount:kubeflow:ml-pipeline-scheduledworkflow"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	server := createJobServer(manager)
	_, err = server.createJob(ctx, &model.Job{
		DisplayName:  "cross-namespace-pipeline-job",
		ExperimentId: experiment.UUID,
		Namespace:    experiment.Namespace,
		PipelineSpec: model.PipelineSpec{PipelineVersionId: privateVersion.UUID},
	})
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied))
	assert.Contains(t, err.Error(), "private pipeline can only be referenced")
	require.Len(t, reviewClient.requests, 2)
	assert.Equal(t, common.RbacResourceTypeJobs, reviewClient.requests[0].Resource)
	assert.Equal(t, common.RbacResourceTypePipelines, reviewClient.requests[1].Resource)
}

func TestCreateRecurringRun_EmptyCronField(t *testing.T) {
	clients, manager, experiment := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)
	request := &apiv2.CreateRecurringRunRequest{RecurringRun: &apiv2.RecurringRun{
		DisplayName:    "empty-cron-field",
		ExperimentId:   experiment.UUID,
		Mode:           apiv2.RecurringRun_ENABLE,
		MaxConcurrency: 1,
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: mustTestPipelineSpec(t)},
		Trigger: &apiv2.Trigger{Trigger: &apiv2.Trigger_CronSchedule{
			CronSchedule: &apiv2.CronSchedule{Cron: "0 0 12 1 * ,"},
		}},
	}}

	created, err := server.CreateRecurringRun(t.Context(), request)
	require.ErrorContains(t, err, "empty cron field")
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument))
	assert.Nil(t, created)
}

func TestCreateRecurringRun(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)

	pipelineSpecStruct := &structpb.Struct{}
	yaml.Unmarshal([]byte(v2SpecHelloWorld), pipelineSpecStruct)

	apiRecurringRun := &apiv2.RecurringRun{
		DisplayName:    "recurring_run_1",
		Mode:           apiv2.RecurringRun_ENABLE,
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: "123e4567-e89b-12d3-a456-426655440000",
	}

	recurringRun, err := server.CreateRecurringRun(context.Background(), &apiv2.CreateRecurringRunRequest{RecurringRun: apiRecurringRun})
	assert.Nil(t, err)

	expectedRecurringRun := &apiv2.RecurringRun{
		RecurringRunId: "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "recurring_run_1",
		ServiceAccount: "pipeline-runner",
		Mode:           apiv2.RecurringRun_ENABLE,
		Namespace:      "ns1",
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		CreatedAt:      timestamppb.New(time.Unix(2, 0)),
		UpdatedAt:      timestamppb.New(time.Unix(2, 0)),
		Status:         apiv2.RecurringRun_ENABLED,
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: "123e4567-e89b-12d3-a456-426655440000",
		Reconciliation: &apiv2.RecurringRun_Reconciliation{
			State: apiv2.RecurringRun_Reconciliation_PENDING,
		},
	}
	recurringRun.RuntimeConfig.Parameters = map[string]*structpb.Value{
		"param1": structpb.NewStringValue("world"),
	}
	assert.Equal(t, expectedRecurringRun, recurringRun)
}

func TestGetRecurringRun(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)

	pipelineSpecStruct := &structpb.Struct{}
	yaml.Unmarshal([]byte(v2SpecHelloWorld), pipelineSpecStruct)

	apiRecurringRun := &apiv2.RecurringRun{
		DisplayName:    "recurring_run_1",
		Mode:           apiv2.RecurringRun_ENABLE,
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: "123e4567-e89b-12d3-a456-426655440000",
	}

	createdRecurringRun, err := server.CreateRecurringRun(context.Background(), &apiv2.CreateRecurringRunRequest{RecurringRun: apiRecurringRun})
	assert.Nil(t, err)

	expectedRecurringRun := &apiv2.RecurringRun{
		RecurringRunId: "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "recurring_run_1",
		ServiceAccount: "pipeline-runner",
		Mode:           apiv2.RecurringRun_ENABLE,
		Namespace:      "ns1",
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		CreatedAt:      timestamppb.New(time.Unix(2, 0)),
		UpdatedAt:      timestamppb.New(time.Unix(2, 0)),
		Status:         apiv2.RecurringRun_ENABLED,
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: "123e4567-e89b-12d3-a456-426655440000",
		Reconciliation: &apiv2.RecurringRun_Reconciliation{
			State: apiv2.RecurringRun_Reconciliation_PENDING,
		},
	}

	recurringRun, err := server.GetRecurringRun(context.Background(), &apiv2.GetRecurringRunRequest{RecurringRunId: createdRecurringRun.RecurringRunId})
	assert.Nil(t, err)
	recurringRun.RuntimeConfig.Parameters = map[string]*structpb.Value{
		"param1": structpb.NewStringValue("world"),
	}
	assert.Equal(t, expectedRecurringRun, recurringRun)
}

func TestListRecurringRuns(t *testing.T) {
	clients, manager, experiment := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)

	pipelineSpecStruct := &structpb.Struct{}
	yaml.Unmarshal([]byte(v2SpecHelloWorld), pipelineSpecStruct)

	apiRecurringRun := &apiv2.RecurringRun{
		DisplayName:    "recurring_run_1",
		Mode:           apiv2.RecurringRun_ENABLE,
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: experiment.UUID,
	}

	_, err := server.CreateRecurringRun(context.Background(), &apiv2.CreateRecurringRunRequest{RecurringRun: apiRecurringRun})
	assert.Nil(t, err)

	expectedRecurringRun := &apiv2.RecurringRun{
		RecurringRunId: "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "recurring_run_1",
		ServiceAccount: "pipeline-runner",
		Mode:           apiv2.RecurringRun_ENABLE,
		Namespace:      "ns1",
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		CreatedAt:      timestamppb.New(time.Unix(2, 0)),
		UpdatedAt:      timestamppb.New(time.Unix(2, 0)),
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		Status:       apiv2.RecurringRun_ENABLED,
		ExperimentId: experiment.UUID,
		Reconciliation: &apiv2.RecurringRun_Reconciliation{
			State: apiv2.RecurringRun_Reconciliation_PENDING,
		},
	}

	expectedRecurringRunsList := []*apiv2.RecurringRun{expectedRecurringRun}

	actualRecurringRunsList, err := server.ListRecurringRuns(context.Background(), &apiv2.ListRecurringRunsRequest{})
	assert.Nil(t, err)
	assert.Equal(t, 1, len(actualRecurringRunsList.RecurringRuns))
	actualRecurringRunsList.RecurringRuns[0].RuntimeConfig.Parameters = map[string]*structpb.Value{
		"param1": structpb.NewStringValue("world"),
	}
	assert.Equal(t, expectedRecurringRunsList, actualRecurringRunsList.RecurringRuns)

	actualRecurringRunsList2, err := server.ListRecurringRuns(context.Background(), &apiv2.ListRecurringRunsRequest{
		ExperimentId: experiment.UUID,
	})
	actualRecurringRunsList2.RecurringRuns[0].RuntimeConfig.Parameters = map[string]*structpb.Value{
		"param1": structpb.NewStringValue("world"),
	}
	assert.Nil(t, err)
	assert.Equal(t, 1, len(actualRecurringRunsList2.RecurringRuns))
	assert.Equal(t, expectedRecurringRunsList, actualRecurringRunsList2.RecurringRuns)
}

func TestEnableRecurringRun(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)

	pipelineSpecStruct := &structpb.Struct{}
	yaml.Unmarshal([]byte(v2SpecHelloWorld), pipelineSpecStruct)

	apiRecurringRun := &apiv2.RecurringRun{
		DisplayName:    "recurring_run_1",
		Mode:           apiv2.RecurringRun_ENABLE,
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: "123e4567-e89b-12d3-a456-426655440000",
	}

	createdRecurringRun, err := server.CreateRecurringRun(context.Background(), &apiv2.CreateRecurringRunRequest{RecurringRun: apiRecurringRun})
	assert.Nil(t, err)

	_, err = server.EnableRecurringRun(context.Background(), &apiv2.EnableRecurringRunRequest{RecurringRunId: createdRecurringRun.RecurringRunId})
	assert.Nil(t, err)
}

func TestDisableRecurringRun(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)

	pipelineSpecStruct := &structpb.Struct{}
	yaml.Unmarshal([]byte(v2SpecHelloWorld), pipelineSpecStruct)

	apiRecurringRun := &apiv2.RecurringRun{
		DisplayName:    "recurring_run_1",
		Mode:           apiv2.RecurringRun_ENABLE,
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: "123e4567-e89b-12d3-a456-426655440000",
	}

	createdRecurringRun, err := server.CreateRecurringRun(context.Background(), &apiv2.CreateRecurringRunRequest{RecurringRun: apiRecurringRun})
	assert.Nil(t, err)

	_, err = server.DisableRecurringRun(context.Background(), &apiv2.DisableRecurringRunRequest{RecurringRunId: createdRecurringRun.RecurringRunId})
	assert.Nil(t, err)
}

func TestRecurringRun_GetReflectsReconciliationAndMissingCR(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)

	pipelineSpecStruct := &structpb.Struct{}
	yaml.Unmarshal([]byte(v2SpecHelloWorld), pipelineSpecStruct)

	apiRecurringRun := &apiv2.RecurringRun{
		DisplayName:    "recurring_run_reconcile",
		Mode:           apiv2.RecurringRun_ENABLE,
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: "123e4567-e89b-12d3-a456-426655440000",
	}

	created, err := server.CreateRecurringRun(context.Background(), &apiv2.CreateRecurringRunRequest{RecurringRun: apiRecurringRun})
	require.NoError(t, err)
	if assert.NotNil(t, created.GetReconciliation()) {
		assert.Equal(t, apiv2.RecurringRun_Reconciliation_PENDING, created.GetReconciliation().GetState())
		assert.Equal(t, apiv2.RecurringRun_STATUS_UNSPECIFIED, created.GetReconciliation().GetObservedStatus())
	}

	// Simulate deleting the CR and disabling the recurring run via API -> reconciled DISABLED immediately.
	job, err := manager.GetJob(created.RecurringRunId)
	assert.Nil(t, err)
	err = clients.SwfClient().ScheduledWorkflow("ns1").Delete(context.Background(), job.K8SName, &metav1.DeleteOptions{})
	assert.Nil(t, err)
	_, err = server.DisableRecurringRun(context.Background(), &apiv2.DisableRecurringRunRequest{RecurringRunId: created.RecurringRunId})
	assert.Nil(t, err)

	fetched, err := server.GetRecurringRun(context.Background(), &apiv2.GetRecurringRunRequest{RecurringRunId: created.RecurringRunId})
	assert.Nil(t, err)
	assert.Equal(t, apiv2.RecurringRun_DISABLED, fetched.GetStatus())
	if assert.NotNil(t, fetched.GetReconciliation()) {
		assert.Equal(t, apiv2.RecurringRun_Reconciliation_RECONCILED, fetched.GetReconciliation().GetState())
		assert.Equal(t, apiv2.RecurringRun_DISABLED, fetched.GetReconciliation().GetObservedStatus())
	}
}

func TestDeleteRecurringRun(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := createJobServer(manager)

	pipelineSpecStruct := &structpb.Struct{}
	yaml.Unmarshal([]byte(v2SpecHelloWorld), pipelineSpecStruct)

	apiRecurringRun := &apiv2.RecurringRun{
		DisplayName:    "recurring_run_1",
		Mode:           apiv2.RecurringRun_ENABLE,
		MaxConcurrency: 1,
		Trigger: &apiv2.Trigger{
			Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
				StartTime: timestamppb.New(time.Unix(1, 0)),
				Cron:      "1 * * * *",
			}},
		},
		PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
		RuntimeConfig: &apiv2.RuntimeConfig{
			PipelineRoot: "model-pipeline-root",
			Parameters: map[string]*structpb.Value{
				"param1": structpb.NewStringValue("world"),
			},
		},
		ExperimentId: "123e4567-e89b-12d3-a456-426655440000",
	}

	createdRecurringRun, err := server.CreateRecurringRun(context.Background(), &apiv2.CreateRecurringRunRequest{RecurringRun: apiRecurringRun})
	assert.Nil(t, err)

	_, err = server.DeleteRecurringRun(context.Background(), &apiv2.DeleteRecurringRunRequest{RecurringRunId: createdRecurringRun.RecurringRunId})
	assert.Nil(t, err)

	// Verify the recurring run is gone.
	_, err = server.GetRecurringRun(context.Background(), &apiv2.GetRecurringRunRequest{RecurringRunId: createdRecurringRun.RecurringRunId})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestJobServer_CreateRecurringRun_NamespaceResolution(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	pipelineSpecStruct := &structpb.Struct{}
	require.NoError(t, yaml.Unmarshal([]byte(v2SpecHelloWorld), pipelineSpecStruct))

	newRecurringRun := func(namespace string) *apiv2.RecurringRun {
		return &apiv2.RecurringRun{
			DisplayName:    "job1",
			Namespace:      namespace,
			Mode:           apiv2.RecurringRun_ENABLE,
			MaxConcurrency: 1,
			Trigger: &apiv2.Trigger{
				Trigger: &apiv2.Trigger_CronSchedule{CronSchedule: &apiv2.CronSchedule{
					StartTime: timestamppb.New(time.Unix(1, 0)),
					Cron:      "1 * * * *",
				}},
			},
			PipelineSource: &apiv2.RecurringRun_PipelineSpec{PipelineSpec: pipelineSpecStruct},
			RuntimeConfig: &apiv2.RuntimeConfig{
				Parameters: map[string]*structpb.Value{"param1": structpb.NewStringValue("world")},
			},
		}
	}

	tests := []struct {
		name          string
		request       *apiv2.CreateRecurringRunRequest
		wantNamespace string
		wantErrMsg    string
	}{
		{
			name:          "namespace on the recurring run body",
			request:       &apiv2.CreateRecurringRunRequest{RecurringRun: newRecurringRun("ns1")},
			wantNamespace: "ns1",
		},
		{
			name:          "namespace from the request (?namespace=)",
			request:       &apiv2.CreateRecurringRunRequest{RecurringRun: newRecurringRun(""), Namespace: "ns1"},
			wantNamespace: "ns1",
		},
		{
			name:          "recurring run body wins over the request",
			request:       &apiv2.CreateRecurringRunRequest{RecurringRun: newRecurringRun("ns1"), Namespace: "ns2"},
			wantNamespace: "ns1",
		},
		{
			name:       "neither is set",
			request:    &apiv2.CreateRecurringRunRequest{RecurringRun: newRecurringRun("")},
			wantErrMsg: "a recurring run cannot have an empty namespace in multi-user mode",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A real UUID generator: the constant-UUID fake collides on the
			// primary key when a second experiment is created, which surfaces
			// misleadingly as a duplicate-name error.
			initEnvVars()
			clients, err := resource.NewFakeClientManager(util.NewFakeTimeForEpoch(), util.NewUUIDGenerator())
			require.NoError(t, err)
			defer clients.Close()
			manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
			server := createJobServer(manager)
			md := metadata.New(map[string]string{
				common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com",
			})
			ctx := metadata.NewIncomingContext(context.Background(), md)

			got, err := server.CreateRecurringRun(ctx, tt.request)
			if tt.wantErrMsg != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrMsg)
				return
			}
			require.NoError(t, err)

			// The recurring run has no experiment of its own, so it must land in
			// the default experiment of the resolved namespace.
			experiment, err := manager.GetExperiment(got.GetExperimentId())
			require.NoError(t, err)
			assert.Equal(t, tt.wantNamespace, experiment.Namespace)
			assert.Equal(t, "Default", experiment.Name)
		})
	}
}

type countingJobStore struct {
	storage.JobStoreInterface
	getJobCalls int
}

func (s *countingJobStore) GetJob(id string) (*model.Job, error) {
	s.getJobCalls++
	return s.JobStoreInterface.GetJob(id)
}

func TestGetRecurringRun_MultiUser_SingleLookup(t *testing.T) {
	initEnvVars()
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer clientManager.Close()
	countingStore := &countingJobStore{JobStoreInterface: clientManager.JobStore()}
	clientManager.SetJobStore(countingStore)
	manager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})

	exp, err := manager.CreateExperiment(&model.Experiment{Name: "exp", Namespace: "ns1"})
	require.NoError(t, err)
	createdJob, err := manager.CreateJob(ctx, &model.Job{
		DisplayName:    "single-lookup-job",
		K8SName:        "single-lookup-job",
		Namespace:      "ns1",
		ExperimentId:   exp.UUID,
		Enabled:        true,
		MaxConcurrency: 1,
		PipelineSpec:   model.PipelineSpec{PipelineSpecManifest: model.LargeText(testIRPipeline)},
	})
	require.NoError(t, err)

	server := createJobServer(manager)
	countingStore.getJobCalls = 0

	got, err := server.GetRecurringRun(ctx, &apiv2.GetRecurringRunRequest{RecurringRunId: createdJob.UUID})
	require.NoError(t, err)
	assert.Equal(t, createdJob.UUID, got.GetRecurringRunId())
	assert.Equal(t, 1, countingStore.getJobCalls, "expected exactly 1 job DB lookup on authorized GetRecurringRun")
}
