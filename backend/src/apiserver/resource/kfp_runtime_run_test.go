// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resource

import (
	"context"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
)

// useKFPRuntime selects the KFP runtime for one test.
func useKFPRuntime(t *testing.T) {
	t.Helper()
	previous := viper.Get(common.RuntimeExecutor)
	t.Cleanup(func() { viper.Set(common.RuntimeExecutor, previous) })
	viper.Set(common.RuntimeExecutor, "docker")
}

func TestCreateRun_KFPRuntimeStoresPendingRunWithoutWorkflow(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)

	created, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"run [[RunUUID]]"}`},
		},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)

	stored, err := manager.GetRun(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStatePending, stored.State)
	assert.Equal(t, created.UUID, stored.K8SName)
	assert.Equal(t, "ns1", stored.Namespace)
	assert.Zero(t, stored.FinishedAtInSec)
	assert.Equal(t, stored.CreatedAtInSec, stored.ScheduledAtInSec)
	assert.Empty(t, stored.WorkflowRuntimeManifest)

	// The stored manifest is the validated job a worker executes, with the
	// same parameter macros expanded as on the Argo path.
	job := &pipelinespec.PipelineJob{}
	require.NoError(t, protojson.Unmarshal([]byte(stored.PipelineRuntimeManifest), job))
	assert.Equal(t, "run1", job.GetDisplayName())
	assert.Equal(t, "run "+created.UUID, job.GetRuntimeConfig().GetParameterValues()["text"].GetStringValue())
	assert.NotEmpty(t, job.GetPipelineSpec().GetFields()["root"])

	assert.Zero(t, store.ExecClientFake.GetWorkflowCount(), "no Argo workflow may be submitted")
}

func TestCreateRun_KFPRuntimeValidatesInputs(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)

	_, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world","undeclared":1}`},
		},
		ExperimentId: experiment.UUID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "undeclared")

	runs, total, _, err := store.RunStore().ListRuns(&model.FilterContext{}, list.EmptyOptions(), false)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, runs)
}

func TestCreateRun_KFPRuntimeRejectsUnsupportedPipelinesAtSubmission(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)
	// An executor that cannot apply a CPU limit must not run the task as if
	// it had none.
	looping := strings.Replace(v2SpecHelloWorld, "image: ", "resources: {cpuLimit: 2}\n        image: ", 1)
	require.NotEqual(t, v2SpecHelloWorld, looping)

	_, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(looping),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: experiment.UUID,
	})
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), err)
	assert.Contains(t, err.Error(), "uses resource requests or limits")

	_, total, _, err := store.RunStore().ListRuns(&model.FilterContext{}, list.EmptyOptions(), false)
	require.NoError(t, err)
	assert.Zero(t, total, "a rejected run is not stored")
}

func TestCreateRun_KFPRuntimeRejectsRecurringRuns(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	useKFPRuntime(t)

	_, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName:    "run1",
		RecurringRunId: "job-1",
		PipelineSpec:   model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld)},
		ExperimentId:   experiment.UUID,
	})
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.FailedPrecondition), err)
}
