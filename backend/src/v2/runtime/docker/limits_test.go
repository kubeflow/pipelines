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
	"errors"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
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

	hostConfig := func(id string) (nanoCPUs, memory int64) {
		output, err := exec.Command("docker", "inspect", "--format", "{{json .HostConfig}}", id).Output()
		require.NoError(t, err)
		var config struct {
			NanoCpus int64
			Memory   int64
		}
		require.NoError(t, json.Unmarshal(output, &config))
		return config.NanoCpus, config.Memory
	}
	nanoCPUs, memory := hostConfig(created.ID)
	assert.Equal(t, int64(500_000_000), nanoCPUs)
	assert.Equal(t, int64(64<<20), memory)

	// More CPUs than the daemon has is what all of them are.
	_, above := newTestEngine(t)
	created, err = engine.Create(ctx, ContainerSpec{Identity: above, Image: testImage, Command: []string{"true"}, Limits: Limits{CPUs: "100000"}})
	require.NoError(t, err)
	output, err := exec.Command("docker", "info", "--format", "{{.NCPU}}").Output()
	require.NoError(t, err)
	cpus, err := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64)
	require.NoError(t, err)
	nanoCPUs, _ = hostConfig(created.ID)
	assert.Equal(t, cpus*1_000_000_000, nanoCPUs)
}

// Regression: Docker refuses a CPU limit above the number of CPUs its daemon
// has. A pipeline written for a cluster failed at that task, and again on
// every retry, on a machine with fewer CPUs, which keeps to such a limit
// anyway. The limit is lowered to the daemon's CPUs.
func TestEngine_LowersACPULimitToTheDaemonsCPUs(t *testing.T) {
	ctx := context.Background()
	identity := runtime.TaskAttemptIdentity{RunID: "run", TaskID: "task", AttemptID: "attempt"}
	// passed returns the --cpus that a container with the limit is created
	// with, by a daemon that says it has the given CPUs, or fails to say.
	passed := func(daemonCPUs, limit string) string {
		var cpus string
		engine := &Engine{run: func(_ context.Context, _ []string, stdout, _ io.Writer, args ...string) error {
			switch args[0] {
			case "info":
				if daemonCPUs == "" {
					return errors.New("the daemon did not answer")
				}
				_, err := io.WriteString(stdout, daemonCPUs+"\n")
				return err
			case "create":
				for index, argument := range args {
					if argument == "--cpus" {
						cpus = args[index+1]
					}
				}
			}
			return nil
		}}
		require.NoError(t, engine.Check(ctx))
		// No container is found afterwards, which is not what is examined
		// here.
		_, _ = engine.Create(ctx, ContainerSpec{Identity: identity, Image: testImage, Command: []string{"true"}, Limits: Limits{CPUs: limit}})
		return cpus
	}

	assert.Equal(t, "8", passed("8", "16"))
	assert.Equal(t, "8", passed("8", "8.5"))
	assert.Equal(t, "8", passed("8", "8"))
	assert.Equal(t, "0.5", passed("8", "0.5"))
	assert.Equal(t, "16", passed("", "16"), "a limit is passed as it is when the daemon's CPUs are not known")
	assert.Equal(t, "16", passed("<no value>", "16"), "a limit is passed as it is when the daemon's CPUs are not known")
}
