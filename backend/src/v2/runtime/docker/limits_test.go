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

package docker

import (
	"context"
	"encoding/json"
	"os/exec"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

type resources = pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec

func TestLimitsOf(t *testing.T) {
	executorInput := &pipelinespec.ExecutorInput{Inputs: &pipelinespec.ExecutorInput_Inputs{
		ParameterValues: map[string]*structpb.Value{"pipelinechannel--memory": structpb.NewStringValue("2Gi")},
	}}
	for name, test := range map[string]struct {
		resources *resources
		want      Limits
	}{
		"none":                {nil, Limits{}},
		"requests only":       {&resources{ResourceCpuRequest: "2", ResourceMemoryRequest: "4Gi"}, Limits{}},
		"quantities":          {&resources{ResourceCpuLimit: "500m", ResourceMemoryLimit: "1Gi"}, Limits{CPUs: "0.5", MemoryBytes: 1 << 30}},
		"whole CPUs":          {&resources{ResourceCpuLimit: "2"}, Limits{CPUs: "2"}},
		"decimal memory":      {&resources{ResourceMemoryLimit: "500M"}, Limits{MemoryBytes: 500_000_000}},
		"older number fields": {&resources{CpuLimit: 1.5, MemoryLimit: 2}, Limits{CPUs: "1.5", MemoryBytes: 2_000_000_000}}, //nolint:staticcheck
		"from a parameter":    {&resources{ResourceMemoryLimit: "{{$.inputs.parameters['pipelinechannel--memory']}}"}, Limits{MemoryBytes: 2 << 30}},
	} {
		limits, err := limitsOf(executorInput, test.resources)
		require.NoError(t, err, name)
		assert.Equal(t, test.want, limits, name)
	}

	_, err := limitsOf(executorInput, &resources{ResourceCpuLimit: "plenty"})
	require.ErrorContains(t, err, "invalid CPU limit")
	_, err = limitsOf(executorInput, &resources{ResourceMemoryLimit: "a lot"})
	require.ErrorContains(t, err, "invalid memory limit")
}

func TestEngine_AppliesLimitsToTheContainer(t *testing.T) {
	ctx := context.Background()
	engine, identity := newTestEngine(t)
	created, err := engine.Create(ctx, ContainerSpec{
		Identity: identity,
		Image:    testImage,
		Command:  []string{"true"},
		Limits:   Limits{CPUs: "0.5", MemoryBytes: 64 << 20},
	})
	require.NoError(t, err)

	output, err := exec.Command("docker", "inspect", "--format", "{{json .HostConfig}}", created.ID).Output()
	require.NoError(t, err)
	var hostConfig struct {
		NanoCpus int64
		Memory   int64
	}
	require.NoError(t, json.Unmarshal(output, &hostConfig))
	assert.Equal(t, int64(500_000_000), hostConfig.NanoCpus)
	assert.Equal(t, int64(64<<20), hostConfig.Memory)
}
