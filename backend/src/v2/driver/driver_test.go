// Copyright 2023 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	commonmlflow "github.com/kubeflow/pipelines/backend/src/common/plugins/mlflow"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	clientmanager "github.com/kubeflow/pipelines/backend/src/v2/client_manager"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	"github.com/kubeflow/pipelines/backend/src/v2/compiler"
	"github.com/stretchr/testify/require"

	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/kubernetes_platform/go/kubernetesplatform"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	k8score "k8s.io/api/core/v1"
	k8sres "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func Test_resolveContainerCommandAndArgs_OptionalParameterDefault(t *testing.T) {
	componentSpec := &pipelinespec.ComponentSpec{
		InputDefinitions: &pipelinespec.ComponentInputsSpec{
			Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
				"message": {
					ParameterType: pipelinespec.ParameterType_STRING,
					DefaultValue:  structpb.NewStringValue("hello"),
					IsOptional:    true,
				},
			},
		},
	}
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{},
		},
	}
	tests := []struct {
		name      string
		container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
		expected  []string
	}{
		{
			name: "direct placeholder",
			container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
				Command: []string{"echo"},
				Args:    []string{"{{$.inputs.parameters['message']}}"},
			},
			expected: []string{"echo", "hello"},
		},
		{
			name: "IfPresent condition",
			container: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
				Command: []string{"echo"},
				Args: []string{
					`{"IfPresent": {"InputName": "message", "Then": ["--message", "{{$.inputs.parameters['message']}}"], "Else": ["--no-message"]}}`,
				},
			},
			expected: []string{"echo", "--message", "hello"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual, err := resolveContainerCommandAndArgs(test.container, componentSpec, executorInput)
			require.NoError(t, err)
			assert.Equal(t, test.expected, actual)
			assert.Empty(t, executorInput.GetInputs().GetParameterValues())
		})
	}
}

func Test_resolveContainerCommandAndArgs_ConcatPlaceholderFixture(t *testing.T) {
	pipelineSpec, _, err := util.LoadPipelineAndPlatformSpec(
		"../../../../test_data/sdk_compiled_pipelines/valid/pipeline_with_concat_placeholder.yaml")
	require.NoError(t, err)
	deploymentConfig, err := compiler.GetDeploymentConfig(pipelineSpec)
	require.NoError(t, err)
	container := deploymentConfig.GetExecutors()["exec-component-with-concat-placeholder"].GetContainer()
	require.NotNil(t, container)
	componentSpec := pipelineSpec.GetComponents()["comp-component-with-concat-placeholder"]
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"input_one": structpb.NewStringValue("one"),
				"input_two": structpb.NewStringValue("two"),
			},
		},
	}

	actual, err := resolveContainerCommandAndArgs(container, componentSpec, executorInput)

	require.NoError(t, err)
	// The fixture's script checks that $0 is exactly 'one+two=three'.
	assert.Equal(t, []string{
		"sh",
		"-ec",
		`echo "$0" > /tmp/test && [[ "$0" == 'one+two=three' ]]`,
		"one+two=three",
	}, actual)
}

func Test_initPodSpecPatch_acceleratorConfig(t *testing.T) {
	viper.Set("KFP_POD_NAME", "MyWorkflowPod")
	viper.Set("KFP_POD_UID", "a1b2c3d4-a1b2-a1b2-a1b2-a1b2c3d4e5f6")

	type args struct {
		container        *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
		componentSpec    *pipelinespec.ComponentSpec
		executorInput    *pipelinespec.ExecutorInput
		executionID      string
		pipelineName     string
		runID            string
		pipelineLogLevel string
		publishLogs      string
	}
	tests := []struct {
		name    string
		args    args
		want    string
		wantErr bool
		errMsg  string
	}{
		{
			"Valid - nvidia.com/gpu",
			args{
				&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
					Image:   "python:3.11",
					Args:    []string{"--function_to_execute", "add"},
					Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
					Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
						CpuLimit:    1.0,
						MemoryLimit: 0.65,
						Accelerator: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec_AcceleratorConfig{
							Type:  "nvidia.com/gpu",
							Count: 1,
						},
					},
				},
				&pipelinespec.ComponentSpec{
					Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "addition"},
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
							"a": {Type: pipelinespec.PrimitiveType_DOUBLE},
							"b": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
					OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
						Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
							"Output": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
				},
				nil,
				"1",
				"MyPipeline",
				"a1b2c3d4-a1b2-a1b2-a1b2-a1b2c3d4e5f6",
				"1",
				"false",
			},
			`"nvidia.com/gpu":"1"`,
			false,
			"",
		},
		{
			"Valid - amd.com/gpu",
			args{
				&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
					Image:   "python:3.11",
					Args:    []string{"--function_to_execute", "add"},
					Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
					Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
						CpuLimit:    1.0,
						MemoryLimit: 0.65,
						Accelerator: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec_AcceleratorConfig{
							Type:  "amd.com/gpu",
							Count: 1,
						},
					},
				},
				&pipelinespec.ComponentSpec{
					Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "addition"},
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
							"a": {Type: pipelinespec.PrimitiveType_DOUBLE},
							"b": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
					OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
						Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
							"Output": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
				},
				nil,
				"1",
				"MyPipeline",
				"a1b2c3d4-a1b2-a1b2-a1b2-a1b2c3d4e5f6",
				"1",
				"false",
			},
			`"amd.com/gpu":"1"`,
			false,
			"",
		},
		{
			"Valid - cloud-tpus.google.com/v3",
			args{
				&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
					Image:   "python:3.11",
					Args:    []string{"--function_to_execute", "add"},
					Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
					Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
						CpuLimit:    1.0,
						MemoryLimit: 0.65,
						Accelerator: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec_AcceleratorConfig{
							Type:  "cloud-tpus.google.com/v3",
							Count: 1,
						},
					},
				},
				&pipelinespec.ComponentSpec{
					Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "addition"},
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
							"a": {Type: pipelinespec.PrimitiveType_DOUBLE},
							"b": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
					OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
						Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
							"Output": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
				},
				nil,
				"1",
				"MyPipeline",
				"a1b2c3d4-a1b2-a1b2-a1b2-a1b2c3d4e5f6",
				"1",
				"false",
			},
			`"cloud-tpus.google.com/v3":"1"`,
			false,
			"",
		},
		{
			"Valid - cloud-tpus.google.com/v2",
			args{
				&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
					Image:   "python:3.11",
					Args:    []string{"--function_to_execute", "add"},
					Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
					Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
						CpuLimit:    1.0,
						MemoryLimit: 0.65,
						Accelerator: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec_AcceleratorConfig{
							Type:  "cloud-tpus.google.com/v2",
							Count: 1,
						},
					},
				},
				&pipelinespec.ComponentSpec{
					Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "addition"},
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
							"a": {Type: pipelinespec.PrimitiveType_DOUBLE},
							"b": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
					OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
						Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
							"Output": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
				},
				nil,
				"1",
				"MyPipeline",
				"a1b2c3d4-a1b2-a1b2-a1b2-a1b2c3d4e5f6",
				"1",
				"false",
			},
			`"cloud-tpus.google.com/v2":"1"`,
			false,
			"",
		},
		{
			"Valid - custom string",
			args{
				&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
					Image:   "python:3.11",
					Args:    []string{"--function_to_execute", "add"},
					Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
					Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
						CpuLimit:    1.0,
						MemoryLimit: 0.65,
						Accelerator: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec_AcceleratorConfig{
							Type:  "custom.example.com/accelerator-v1",
							Count: 1,
						},
					},
				},
				&pipelinespec.ComponentSpec{
					Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "addition"},
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
							"a": {Type: pipelinespec.PrimitiveType_DOUBLE},
							"b": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
					OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
						Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
							"Output": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
				},
				nil,
				"1",
				"MyPipeline",
				"a1b2c3d4-a1b2-a1b2-a1b2-a1b2c3d4e5f6",
				"1",
				"false",
			},
			`"custom.example.com/accelerator-v1":"1"`,
			false,
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			taskConfig := &TaskConfig{}

			podSpec, err := initPodSpecPatch(
				tt.args.container,
				tt.args.componentSpec,
				tt.args.executorInput,
				tt.args.executionID,
				"",
				tt.args.pipelineName,
				tt.args.runID,
				"my-run-name",
				tt.args.pipelineLogLevel,
				tt.args.publishLogs,
				"false",
				taskConfig,
				"",
				nil,
				"",
				false,
				"",
				"ml-pipeline.kubeflow",
				"8887",
				nil,
				proxy.EmptyConfig(),
			)
			if tt.wantErr {
				assert.Nil(t, podSpec)
				assert.NotNil(t, err)
				assert.Contains(t, err.Error(), tt.errMsg)
			} else {
				assert.Nil(t, err)
				podSpecString, err := json.Marshal(podSpec)
				assert.Nil(t, err)
				assert.Contains(t, string(podSpecString), tt.want)
			}

			assert.Empty(t, taskConfig.Resources.Limits)
			assert.Empty(t, taskConfig.Resources.Requests)
		})
	}
}

func Test_initPodSpecPatch_resource_placeholders(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image:   "python:3.11",
		Args:    []string{"--function_to_execute", "add"},
		Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
		Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
			ResourceCpuRequest:    "{{$.inputs.parameters['pipelinechannel--cpu_request']}}",
			ResourceCpuLimit:      "{{$.inputs.parameters['pipelinechannel--cpu_limit']}}",
			ResourceMemoryRequest: "{{$.inputs.parameters['pipelinechannel--memory_request']}}",
			ResourceMemoryLimit:   "{{$.inputs.parameters['pipelinechannel--memory_limit']}}",
			Accelerator: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec_AcceleratorConfig{
				ResourceType:  "{{$.inputs.parameters['pipelinechannel--accelerator_type']}}",
				ResourceCount: "{{$.inputs.parameters['pipelinechannel--accelerator_count']}}",
			},
		},
	}
	componentSpec := &pipelinespec.ComponentSpec{}
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"cpu_request": {
					Kind: &structpb.Value_StringValue{
						StringValue: "{{$.inputs.parameters['pipelinechannel--cpu_request']}}",
					},
				},
				"pipelinechannel--cpu_request": {
					Kind: &structpb.Value_StringValue{
						StringValue: "200m",
					},
				},
				"cpu_limit": {
					Kind: &structpb.Value_StringValue{
						StringValue: "{{$.inputs.parameters['pipelinechannel--cpu_limit']}}",
					},
				},
				"pipelinechannel--cpu_limit": {
					Kind: &structpb.Value_StringValue{
						StringValue: "400m",
					},
				},
				"memory_request": {
					Kind: &structpb.Value_StringValue{
						StringValue: "{{$.inputs.parameters['pipelinechannel--memory_request']}}",
					},
				},
				"pipelinechannel--memory_request": {
					Kind: &structpb.Value_StringValue{
						StringValue: "100Mi",
					},
				},
				"memory_limit": {
					Kind: &structpb.Value_StringValue{
						StringValue: "{{$.inputs.parameters['pipelinechannel--memory_limit']}}",
					},
				},
				"pipelinechannel--memory_limit": {
					Kind: &structpb.Value_StringValue{
						StringValue: "500Mi",
					},
				},
				"accelerator_type": {
					Kind: &structpb.Value_StringValue{
						StringValue: "{{$.inputs.parameters['pipelinechannel--accelerator_type']}}",
					},
				},
				"pipelinechannel--accelerator_type": {
					Kind: &structpb.Value_StringValue{
						StringValue: "nvidia.com/gpu",
					},
				},
				"accelerator_count": {
					Kind: &structpb.Value_StringValue{
						StringValue: "{{$.inputs.parameters['pipelinechannel--accelerator_count']}}",
					},
				},
				"pipelinechannel--accelerator_count": {
					Kind: &structpb.Value_StringValue{
						StringValue: "1",
					},
				},
			},
		},
	}

	taskConfig := &TaskConfig{}

	podSpec, err := initPodSpecPatch(
		containerSpec,
		componentSpec,
		executorInput,
		"27",
		"",
		"test",
		"0254beba-0be4-4065-8d97-7dc5e3adf300",
		"my-run-name",
		"1",
		"false",
		"false",
		taskConfig,
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		nil,
		proxy.EmptyConfig(),
	)
	assert.Nil(t, err)
	assert.Len(t, podSpec.Containers, 1)

	res := podSpec.Containers[0].Resources
	assert.Equal(t, k8sres.MustParse("200m"), res.Requests[k8score.ResourceCPU])
	assert.Equal(t, k8sres.MustParse("400m"), res.Limits[k8score.ResourceCPU])
	assert.Equal(t, k8sres.MustParse("100Mi"), res.Requests[k8score.ResourceMemory])
	assert.Equal(t, k8sres.MustParse("500Mi"), res.Limits[k8score.ResourceMemory])
	assert.Equal(t, k8sres.MustParse("1"), res.Limits[k8score.ResourceName("nvidia.com/gpu")])

	assert.Empty(t, taskConfig.Resources.Limits)
	assert.Empty(t, taskConfig.Resources.Requests)
}

func Test_initPodSpecPatch_legacy_resources(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image:   "python:3.11",
		Args:    []string{"--function_to_execute", "add"},
		Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
		Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
			CpuRequest:            200,
			CpuLimit:              400,
			ResourceMemoryRequest: "100Mi",
			ResourceMemoryLimit:   "500Mi",
			Accelerator: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec_AcceleratorConfig{
				Type:  "nvidia.com/gpu",
				Count: 1,
			},
		},
	}
	componentSpec := &pipelinespec.ComponentSpec{}
	executorInput := &pipelinespec.ExecutorInput{}
	taskConfig := &TaskConfig{}

	podSpec, err := initPodSpecPatch(
		containerSpec,
		componentSpec,
		executorInput,
		"27",
		"",
		"test",
		"0254beba-0be4-4065-8d97-7dc5e3adf300",
		"my-run-name",
		"1",
		"false",
		"false",
		taskConfig,
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		nil,
		proxy.EmptyConfig(),
	)
	assert.Nil(t, err)
	assert.Len(t, podSpec.Containers, 1)

	res := podSpec.Containers[0].Resources
	assert.Equal(t, k8sres.MustParse("200"), res.Requests[k8score.ResourceCPU])
	assert.Equal(t, k8sres.MustParse("400"), res.Limits[k8score.ResourceCPU])
	assert.Equal(t, k8sres.MustParse("100Mi"), res.Requests[k8score.ResourceMemory])
	assert.Equal(t, k8sres.MustParse("500Mi"), res.Limits[k8score.ResourceMemory])
	assert.Equal(t, k8sres.MustParse("1"), res.Limits[k8score.ResourceName("nvidia.com/gpu")])

	assert.Empty(t, taskConfig.Resources.Limits)
	assert.Empty(t, taskConfig.Resources.Requests)
}

func Test_initPodSpecPatch_modelcar_input_artifact(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image:   "python:3.11",
		Args:    []string{"--function_to_execute", "add"},
		Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
	}
	componentSpec := &pipelinespec.ComponentSpec{}
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"my-model": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Uri: "oci://registry.domain.local/my-model:latest",
						},
					},
				},
			},
		},
	}
	taskConfig := &TaskConfig{}

	podSpec, err := initPodSpecPatch(
		containerSpec,
		componentSpec,
		executorInput,
		"27",
		"",
		"test",
		"0254beba-0be4-4065-8d97-7dc5e3adf300",
		"my-run-name",
		"1",
		"false",
		"false",
		taskConfig,
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		nil,
		proxy.EmptyConfig(),
	)
	assert.Nil(t, err)

	assert.Len(t, podSpec.InitContainers, 1)
	assert.Equal(t, podSpec.InitContainers[0].Name, "oci-prepull-0")
	assert.Equal(t, podSpec.InitContainers[0].Image, "registry.domain.local/my-model:latest")
	// Modelcar init container should have security context matching the main container
	assert.NotNil(t, podSpec.InitContainers[0].SecurityContext)
	assert.False(t, *podSpec.InitContainers[0].SecurityContext.AllowPrivilegeEscalation)
	assert.Equal(t, []k8score.Capability{"ALL"}, podSpec.InitContainers[0].SecurityContext.Capabilities.Drop)
	assert.Equal(t, k8score.SeccompProfileTypeRuntimeDefault, podSpec.InitContainers[0].SecurityContext.SeccompProfile.Type)

	assert.Len(t, podSpec.Volumes, 1)
	assert.Equal(t, podSpec.Volumes[0].Name, "oci-0")
	assert.NotNil(t, podSpec.Volumes[0].EmptyDir)

	assert.Len(t, podSpec.Containers, 2)
	assert.Len(t, podSpec.Containers[0].VolumeMounts, 1)
	assert.Equal(t, podSpec.Containers[0].VolumeMounts[0].Name, "oci-0")
	assert.Equal(t, podSpec.Containers[0].VolumeMounts[0].MountPath, "/oci/registry.domain.local_my-model:latest")
	assert.Equal(t, podSpec.Containers[0].VolumeMounts[0].SubPath, "registry.domain.local_my-model:latest")

	assert.Equal(t, podSpec.Containers[1].Name, "oci-0")
	assert.Equal(t, podSpec.Containers[1].Image, "registry.domain.local/my-model:latest")
	assert.Len(t, podSpec.Containers[1].VolumeMounts, 1)
	assert.Equal(t, podSpec.Containers[1].VolumeMounts[0].Name, "oci-0")
	assert.Equal(t, podSpec.Containers[1].VolumeMounts[0].MountPath, "/oci/registry.domain.local_my-model:latest")
	assert.Equal(t, podSpec.Containers[1].VolumeMounts[0].SubPath, "registry.domain.local_my-model:latest")
	// Modelcar sidecar should have security context matching the main container
	assert.NotNil(t, podSpec.Containers[1].SecurityContext)
	assert.False(t, *podSpec.Containers[1].SecurityContext.AllowPrivilegeEscalation)
	assert.Equal(t, []k8score.Capability{"ALL"}, podSpec.Containers[1].SecurityContext.Capabilities.Drop)
	assert.Equal(t, k8score.SeccompProfileTypeRuntimeDefault, podSpec.Containers[1].SecurityContext.SeccompProfile.Type)

	assert.Empty(t, taskConfig.Resources.Limits)
	assert.Empty(t, taskConfig.Resources.Requests)
}

func Test_initPodSpecPatch_modelcarDoesNotInheritMLflowCredentialEnvVars(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image:   "python:3.11",
		Args:    []string{"--function_to_execute", "add"},
		Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
		Env: []*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{{
			Name:  "KEEP_ME",
			Value: "yes",
		}},
	}
	componentSpec := &pipelinespec.ComponentSpec{}
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"my-model": {
					Artifacts: []*pipelinespec.RuntimeArtifact{{
						Uri: "oci://registry.domain.local/my-model:latest",
					}},
				},
			},
		},
	}
	taskConfig := &TaskConfig{}

	pluginEnvVars := []k8score.EnvVar{
		{Name: commonmlflow.EnvMLflowTrackingToken, Value: "token"},
		{Name: commonmlflow.EnvMLflowTrackingUsername, Value: "username"},
		{Name: commonmlflow.EnvMLflowTrackingPassword, Value: "password"},
	}

	podSpec, err := initPodSpecPatch(
		containerSpec,
		componentSpec,
		executorInput,
		"27",
		"",
		"test",
		"0254beba-0be4-4065-8d97-7dc5e3adf300",
		"my-run-name",
		"1",
		"false",
		"false",
		taskConfig,
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		pluginEnvVars,
		proxy.EmptyConfig(),
	)
	require.NoError(t, err)
	require.Len(t, podSpec.InitContainers, 1)
	require.Len(t, podSpec.Containers, 2)

	mainEnvNames := make([]string, 0, len(podSpec.Containers[0].Env))
	for _, envVar := range podSpec.Containers[0].Env {
		mainEnvNames = append(mainEnvNames, envVar.Name)
	}
	assert.Contains(t, mainEnvNames, commonmlflow.EnvMLflowTrackingToken)
	assert.Contains(t, mainEnvNames, commonmlflow.EnvMLflowTrackingUsername)
	assert.Contains(t, mainEnvNames, commonmlflow.EnvMLflowTrackingPassword)
	assert.Contains(t, mainEnvNames, "KEEP_ME")

	modelcarEnvNames := make([]string, 0, len(podSpec.InitContainers[0].Env))
	for _, envVar := range podSpec.InitContainers[0].Env {
		modelcarEnvNames = append(modelcarEnvNames, envVar.Name)
	}
	assert.NotContains(t, modelcarEnvNames, commonmlflow.EnvMLflowTrackingToken)
	assert.NotContains(t, modelcarEnvNames, commonmlflow.EnvMLflowTrackingUsername)
	assert.NotContains(t, modelcarEnvNames, commonmlflow.EnvMLflowTrackingPassword)
	assert.Contains(t, modelcarEnvNames, "KEEP_ME")

	sidecarEnvNames := make([]string, 0, len(podSpec.Containers[1].Env))
	for _, envVar := range podSpec.Containers[1].Env {
		sidecarEnvNames = append(sidecarEnvNames, envVar.Name)
	}
	assert.NotContains(t, sidecarEnvNames, commonmlflow.EnvMLflowTrackingToken)
	assert.NotContains(t, sidecarEnvNames, commonmlflow.EnvMLflowTrackingUsername)
	assert.NotContains(t, sidecarEnvNames, commonmlflow.EnvMLflowTrackingPassword)
	assert.Contains(t, sidecarEnvNames, "KEEP_ME")
}

// Validate that setting publishLogs to true propagates to the driver container
// commands in the podSpec.
func Test_initPodSpecPatch_publishLogs(t *testing.T) {
	podSpec, err := initPodSpecPatch(
		&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{},
		&pipelinespec.ComponentSpec{}, &pipelinespec.ExecutorInput{},
		"27",
		"",
		"test",
		"0254beba-0be4-4065-8d97-7dc5e3adf300",
		"my-run-name",
		"1",
		"true",
		"false",
		nil,
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		nil,
		proxy.EmptyConfig(),
	)
	assert.Nil(t, err)
	cmd := podSpec.Containers[0].Command
	assert.Contains(t, cmd, "--publish_logs")
	// TODO: There may be a simpler way to check this.
	for idx, val := range cmd {
		if val == "--publish_logs" {
			assert.Equal(t, cmd[idx+1], "true")
		}
	}
}

func Test_initPodSpecPatch_resourceRequests(t *testing.T) {
	viper.Set("KFP_POD_NAME", "MyWorkflowPod")
	viper.Set("KFP_POD_UID", "a1b2c3d4-a1b2-a1b2-a1b2-a1b2c3d4e5f6")
	type args struct {
		container        *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
		componentSpec    *pipelinespec.ComponentSpec
		executorInput    *pipelinespec.ExecutorInput
		executionID      string
		pipelineName     string
		runID            string
		pipelineLogLevel string
		publishLogs      string
	}
	tests := []struct {
		name    string
		args    args
		want    string
		notWant string
	}{
		{
			"Valid - with requests",
			args{
				&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
					Image:   "python:3.11",
					Args:    []string{"--function_to_execute", "add"},
					Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
					Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
						CpuLimit:      2.0,
						MemoryLimit:   1.5,
						CpuRequest:    1.0,
						MemoryRequest: 0.65,
					},
				},
				&pipelinespec.ComponentSpec{
					Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "addition"},
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
							"a": {Type: pipelinespec.PrimitiveType_DOUBLE},
							"b": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
					OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
						Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
							"Output": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
				},
				nil,
				"1",
				"MyPipeline",
				"a1b2c3d4-a1b2-a1b2-a1b2-a1b2c3d4e5f6",
				"1",
				"false",
			},
			`"resources":{"limits":{"cpu":"2","memory":"1500M"},"requests":{"cpu":"1","memory":"650M"}}`,
			"",
		},
		{
			"Valid - zero requests",
			args{
				&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
					Image:   "python:3.11",
					Args:    []string{"--function_to_execute", "add"},
					Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
					Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
						CpuLimit:      2.0,
						MemoryLimit:   1.5,
						CpuRequest:    0,
						MemoryRequest: 0,
					},
				},
				&pipelinespec.ComponentSpec{
					Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "addition"},
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
							"a": {Type: pipelinespec.PrimitiveType_DOUBLE},
							"b": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
					OutputDefinitions: &pipelinespec.ComponentOutputsSpec{
						Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
							"Output": {Type: pipelinespec.PrimitiveType_DOUBLE},
						},
					},
				},
				nil,
				"1",
				"MyPipeline",
				"a1b2c3d4-a1b2-a1b2-a1b2-a1b2c3d4e5f6",
				"1",
				"false",
			},
			`"resources":{"limits":{"cpu":"2","memory":"1500M"}}`,
			`"requests"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			taskConfig := &TaskConfig{}

			podSpec, err := initPodSpecPatch(
				tt.args.container,
				tt.args.componentSpec,
				tt.args.executorInput,
				tt.args.executionID,
				"",
				tt.args.pipelineName,
				tt.args.runID,
				"my-run-name",
				tt.args.pipelineLogLevel,
				tt.args.publishLogs,
				"false",
				taskConfig,
				"",
				nil,
				"",
				false,
				"",
				"ml-pipeline.kubeflow",
				"8887",
				nil,
				proxy.EmptyConfig(),
			)
			assert.Nil(t, err)
			assert.NotEmpty(t, podSpec)
			podSpecString, err := json.Marshal(podSpec)
			assert.Nil(t, err)
			if tt.want != "" {
				assert.Contains(t, string(podSpecString), tt.want)
			}
			if tt.notWant != "" {
				assert.NotContains(t, string(podSpecString), tt.notWant)
			}

			assert.Empty(t, taskConfig.Resources.Limits)
			assert.Empty(t, taskConfig.Resources.Requests)
		})
	}
}

func Test_initPodSpecPatch_TaskConfig_ForwardsResourcesOnly(t *testing.T) {

	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image:   "python:3.11",
		Args:    []string{"--function_to_execute", "add"},
		Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
		Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
			ResourceCpuLimit:      "2.0",
			ResourceMemoryLimit:   "1.5",
			ResourceCpuRequest:    "1.0",
			ResourceMemoryRequest: "0.65G",
		},
	}
	componentSpec := &pipelinespec.ComponentSpec{
		TaskConfigPassthroughs: []*pipelinespec.TaskConfigPassthrough{
			{
				Field:       pipelinespec.TaskConfigPassthroughType_RESOURCES,
				ApplyToTask: false,
			},
		},
	}
	executorInput := &pipelinespec.ExecutorInput{}

	taskCfg := &TaskConfig{}
	podSpec, err := initPodSpecPatch(containerSpec, componentSpec, executorInput, "27", "", "test", "0254beba-0be4-4065-8d97-7dc5e3adf300", "my-run-name", "1", "false", "false", taskCfg, "", nil, "", false, "", "ml-pipeline.kubeflow", "8887", nil, proxy.EmptyConfig())
	assert.Nil(t, err)
	assert.NotNil(t, podSpec)
	assert.Len(t, podSpec.Containers, 1)

	assert.Empty(t, podSpec.Containers[0].Resources.Requests)
	assert.Empty(t, podSpec.Containers[0].Resources.Limits)

	// Forwarded resources captured in TaskConfig
	res := taskCfg.Resources
	assert.True(t, res.Requests[k8score.ResourceCPU].Equal(k8sres.MustParse("1")))
	assert.True(t, res.Limits[k8score.ResourceCPU].Equal(k8sres.MustParse("2")))
	assert.True(t, res.Requests[k8score.ResourceMemory].Equal(k8sres.MustParse("0.65G")))
	assert.True(t, res.Limits[k8score.ResourceMemory].Equal(k8sres.MustParse("1.5")))
}

func Test_initPodSpecPatch_inputTaskFinalStatus(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image:   "python:3.11",
		Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
		Args:    []string{"--executor-input", "{{$}}", "--function_to_execute", "exit-op"},
	}
	componentSpec := &pipelinespec.ComponentSpec{
		Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "exec-exit-op"},
		InputDefinitions: &pipelinespec.ComponentInputsSpec{
			Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
				"status": {ParameterType: pipelinespec.ParameterType_TASK_FINAL_STATUS},
			},
		},
	}
	finalStatusStruct, err := structpb.NewStruct(map[string]interface{}{
		"state":                   "test-state",
		"pipelineTaskName":        "test-pipeline-task-name",
		"pipelineJobResourceName": "test-job-resource-name",
		"error":                   map[string]interface{}{},
	})
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"status": {
					Kind: &structpb.Value_StructValue{
						StructValue: finalStatusStruct,
					},
				},
			},
		},
	}
	require.NoError(t, err)

	podSpec, err := initPodSpecPatch(containerSpec, componentSpec, executorInput, "27", "", "test", "0254beba-0be4-4065-8d97-7dc5e3adf300", "my-run-name", "1", "false", "false", nil, "", nil, "", false, "", "ml-pipeline.kubeflow", "8887", nil, proxy.EmptyConfig())
	require.Nil(t, err)

	expectedExecutorInput := map[string]interface{}{
		"inputs": map[string]interface{}{
			"parameterValues": map[string]interface{}{
				"status": map[string]interface{}{
					"error":                   map[string]interface{}{},
					"pipelineJobResourceName": "test-job-resource-name",
					"pipelineTaskName":        "test-pipeline-task-name",
					"state":                   "test-state",
				},
			},
		},
	}
	actualExecutorInput := map[string]interface{}{}

	for i, arg := range podSpec.Containers[0].Command {
		if arg == "--executor_input" {
			err := json.Unmarshal([]byte(podSpec.Containers[0].Command[i+1]), &actualExecutorInput)
			fmt.Println(podSpec.Containers[0].Command[i+1])
			require.Nil(t, err)
		}
	}

	assert.Equal(t, expectedExecutorInput, actualExecutorInput)

	// Verify component spec is not passed to the launcher (it's not needed in current implementation)
	for _, arg := range podSpec.Containers[0].Command {
		assert.NotEqual(t, "--component_spec", arg, "component_spec should not be in launcher command")
	}
}

func Test_addModelcarsToPodSpec_repeatedURIReusesMount(t *testing.T) {
	const uri = "oci://registry.domain.local/my-model:latest"
	artifacts := map[string]*pipelinespec.ArtifactList{
		"models": {
			Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: uri}, {Uri: uri}},
		},
	}
	podSpec := &k8score.PodSpec{Containers: []k8score.Container{{Name: "main"}}}

	addModelcarsToPodSpec(artifacts, nil, podSpec)

	assert.Len(t, podSpec.InitContainers, 1)
	assert.Len(t, podSpec.Volumes, 1)
	assert.Len(t, podSpec.Containers, 2)
	assert.Equal(t, []k8score.VolumeMount{
		{Name: "oci-0", MountPath: "/oci/registry.domain.local_my-model:latest", SubPath: "registry.domain.local_my-model:latest"},
	}, podSpec.Containers[0].VolumeMounts)
	assert.Equal(t, []string{uri, uri}, []string{
		artifacts["models"].GetArtifacts()[0].GetUri(),
		artifacts["models"].GetArtifacts()[1].GetUri(),
	})
}

func TestNeedsWorkspaceMount(t *testing.T) {
	tests := []struct {
		name          string
		executorInput *pipelinespec.ExecutorInput
		expected      bool
	}{
		{
			name: "workspace path placeholder in parameters",
			executorInput: &pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{
					ParameterValues: map[string]*structpb.Value{
						"workspace_path": {
							Kind: &structpb.Value_StringValue{
								StringValue: "{{$.workspace_path}}",
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "workspace path prefix in parameters",
			executorInput: &pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{
					ParameterValues: map[string]*structpb.Value{
						"file_path": {
							Kind: &structpb.Value_StringValue{
								StringValue: "/kfp-workspace/data/file.txt",
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "artifact with workspace metadata",
			executorInput: &pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{
					Artifacts: map[string]*pipelinespec.ArtifactList{
						"model": {
							Artifacts: []*pipelinespec.RuntimeArtifact{
								{
									Metadata: &structpb.Struct{
										Fields: map[string]*structpb.Value{
											"_kfp_workspace": {
												Kind: &structpb.Value_BoolValue{
													BoolValue: true,
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "artifact list with workspace metadata on a later member",
			executorInput: &pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{
					Artifacts: map[string]*pipelinespec.ArtifactList{
						"models": {
							Artifacts: []*pipelinespec.RuntimeArtifact{
								{Uri: "s3://bucket/trained"},
								{
									Uri: "s3://bucket/imported",
									Metadata: &structpb.Struct{
										Fields: map[string]*structpb.Value{
											"_kfp_workspace": structpb.NewBoolValue(true),
										},
									},
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "workspace path with subdirectory",
			executorInput: &pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{
					ParameterValues: map[string]*structpb.Value{
						"file_path": {
							Kind: &structpb.Value_StringValue{
								StringValue: "{{$.workspace_path}}/data",
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "no workspace usage",
			executorInput: &pipelinespec.ExecutorInput{
				Inputs: &pipelinespec.ExecutorInput_Inputs{
					ParameterValues: map[string]*structpb.Value{
						"text": {
							Kind: &structpb.Value_StringValue{
								StringValue: "hello world",
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name:          "workspace path in a list parameter",
			executorInput: listParameterInput(t, []interface{}{"s3://bucket/model", "/kfp-workspace/data/model"}),
			expected:      true,
		},
		{
			name:          "unresolved workspace path placeholder in a list parameter",
			executorInput: listParameterInput(t, []interface{}{"{{$.workspace_path}}/data/model"}),
			expected:      false,
		},
		{
			name:          "workspace path in a nested list parameter",
			executorInput: listParameterInput(t, []interface{}{[]interface{}{1.0, "/kfp-workspace/data/model"}}),
			expected:      true,
		},
		{
			name:          "workspace path in a struct within a list parameter",
			executorInput: listParameterInput(t, []interface{}{map[string]interface{}{"out": "/kfp-workspace/data/model"}}),
			expected:      true,
		},
		{
			name:          "list parameter without workspace paths",
			executorInput: listParameterInput(t, []interface{}{"s3://bucket/model", 1.0, true}),
			expected:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := needsWorkspaceMount(tt.executorInput)
			if result != tt.expected {
				t.Errorf("needsWorkspaceMount() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestMentionsWorkspacePath(t *testing.T) {
	for text, expected := range map[string]bool{
		"/kfp-workspace":                       true,
		"/kfp-workspace/data/file.txt":         true,
		"--output=/kfp-workspace/data":         true,
		"a /kfp-workspace/b":                   true,
		"s3://bucket/kfp-workspace-backup/x":   false,
		"s3://bucket/kfp-workspace/x":          false,
		"/kfp-workspace-backup/x":              false,
		"/data/kfp-workspace/x":                false,
		"s3://bucket/x /kfp-workspace/y":       true,
		"/kfp-workspaces then /kfp-workspace/": true,
		`ls "/kfp-workspace"`:                  true,
		"/kfp-workspace and more":              true,
		"/kfp-workspaces":                      false,
		"/kfp-workspace:/opt/lib":              true,
		"/opt/lib:/kfp-workspace/lib":          true,
		"gs://kfp-workspace/x":                 false,
	} {
		assert.Equal(t, expected, mentionsWorkspacePath(text), text)
	}
	assert.False(t, needsWorkspaceMount(listParameterInput(t, []interface{}{"s3://bucket/kfp-workspace-backup/x"})))
	assert.True(t, needsWorkspaceMount(listParameterInput(t, []interface{}{"a", `cat "/kfp-workspace"`})))
	assert.True(t, needsWorkspaceMount(listParameterInput(t, []interface{}{"x", "--out=/kfp-workspace/data"})))
}

// listParameterInput returns an ExecutorInput with one list parameter.
func listParameterInput(t *testing.T, items []interface{}) *pipelinespec.ExecutorInput {
	t.Helper()
	value, err := structpb.NewValue(items)
	require.NoError(t, err)
	return &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{"paths": value},
		},
	}
}

func TestGetWorkspaceMount(t *testing.T) {
	pvcName := "test-workflow-kfp-workspace"

	workspaceVolume, workspaceVolumeMount := getWorkspaceMount(pvcName)

	if workspaceVolume.Name != "kfp-workspace" {
		t.Errorf("Expected volume name kfp-workspace, got %s", workspaceVolume.Name)
	}

	if workspaceVolume.PersistentVolumeClaim == nil {
		t.Error("Expected PersistentVolumeClaim to be set")
	}

	if workspaceVolume.PersistentVolumeClaim.ClaimName != pvcName {
		t.Errorf("Expected claim name %s, got %s", pvcName, workspaceVolume.PersistentVolumeClaim.ClaimName)
	}

	if workspaceVolumeMount.Name != "kfp-workspace" {
		t.Errorf("Expected volume mount name kfp-workspace, got %s", workspaceVolumeMount.Name)
	}

	if workspaceVolumeMount.MountPath != "/kfp-workspace" {
		t.Errorf("Expected mount path /kfp-workspace, got %s", workspaceVolumeMount.MountPath)
	}
}

// Ensure that when workspace is used, missing RunName leads to an error during pod spec init.
func Test_initPodSpecPatch_WorkspaceRequiresRunName(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "python:3.11"}
	componentSpec := &pipelinespec.ComponentSpec{}
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"workspace_param": {Kind: &structpb.Value_StringValue{StringValue: "{{$.workspace_path}}"}},
			},
		},
	}
	taskCfg := &TaskConfig{}
	_, err := initPodSpecPatch(containerSpec, componentSpec, executorInput, "27", "", "test", "run-id", "", "1", "false", "false", taskCfg, "", nil, "", false, "", "ml-pipeline.kubeflow", "8887", nil, proxy.EmptyConfig())
	require.NotNil(t, err)
}

func TestValidateVolumeMounts(t *testing.T) {
	tests := []struct {
		name        string
		podSpec     *k8score.PodSpec
		expectError bool
	}{
		{
			name: "no conflicting volume mounts",
			podSpec: &k8score.PodSpec{
				Containers: []k8score.Container{
					{
						Name: "main",
						VolumeMounts: []k8score.VolumeMount{
							{
								Name:      "data",
								MountPath: "/data",
							},
						},
					},
				},
			},
			expectError: false,
		},
		{
			name: "conflicting volume mount path",
			podSpec: &k8score.PodSpec{
				Containers: []k8score.Container{
					{
						Name: "main",
						VolumeMounts: []k8score.VolumeMount{
							{
								Name:      "workspace",
								MountPath: "/kfp-workspace",
							},
						},
					},
				},
			},
			expectError: true,
		},
		{
			name: "conflicting volume mount subpath",
			podSpec: &k8score.PodSpec{
				Containers: []k8score.Container{
					{
						Name: "main",
						VolumeMounts: []k8score.VolumeMount{
							{
								Name:      "data",
								MountPath: "/kfp-workspace/data",
							},
						},
					},
				},
			},
			expectError: true,
		},
		{
			name: "conflicting volume name kfp-workspace",
			podSpec: &k8score.PodSpec{
				Containers: []k8score.Container{
					{
						Name: "main",
						VolumeMounts: []k8score.VolumeMount{
							{
								Name:      "kfp-workspace",
								MountPath: "/data",
							},
						},
					},
				},
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateVolumeMounts(tt.podSpec)
			if tt.expectError && err == nil {
				t.Error("Expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("Expected no error but got: %v", err)
			}
		})
	}
}

func TestWorkspaceMount_PassthroughVolumes_CaptureOnly(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "python:3.11"}
	componentSpec := &pipelinespec.ComponentSpec{
		TaskConfigPassthroughs: []*pipelinespec.TaskConfigPassthrough{
			{
				Field:       pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES,
				ApplyToTask: false,
			},
		},
	}
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"workspace_param": {Kind: &structpb.Value_StringValue{StringValue: "{{$.workspace_path}}"}},
			},
		},
	}
	taskCfg := &TaskConfig{}
	podSpec, err := initPodSpecPatch(containerSpec, componentSpec, executorInput, "27", "", "test", "run", "my-run-name", "1", "false", "false", taskCfg, "", nil, "", false, "", "ml-pipeline.kubeflow", "8887", nil, proxy.EmptyConfig())
	assert.Nil(t, err)

	// Should not mount workspace to pod (no volumes on pod), only capture to TaskConfig
	assert.Empty(t, podSpec.Volumes)
	assert.Empty(t, podSpec.Containers[0].VolumeMounts)
	assert.NotEmpty(t, taskCfg.Volumes)
	assert.NotEmpty(t, taskCfg.VolumeMounts)

	if assert.Len(t, taskCfg.Volumes, 1) {
		assert.Equal(t, "kfp-workspace", taskCfg.Volumes[0].Name)
		if assert.NotNil(t, taskCfg.Volumes[0].PersistentVolumeClaim) {
			assert.Equal(t, "my-run-name-kfp-workspace", taskCfg.Volumes[0].PersistentVolumeClaim.ClaimName)
		}
	}

	if assert.Len(t, taskCfg.VolumeMounts, 1) {
		assert.Equal(t, "kfp-workspace", taskCfg.VolumeMounts[0].Name)
		assert.Equal(t, "/kfp-workspace", taskCfg.VolumeMounts[0].MountPath)
	}
}

func TestWorkspaceMount_PassthroughVolumes_ApplyAndCapture(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "python:3.11"}
	componentSpec := &pipelinespec.ComponentSpec{
		TaskConfigPassthroughs: []*pipelinespec.TaskConfigPassthrough{
			{
				Field:       pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES,
				ApplyToTask: true,
			},
		},
	}
	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: map[string]*structpb.Value{
				"workspace_param": {Kind: &structpb.Value_StringValue{StringValue: "{{$.workspace_path}}"}},
			},
		},
	}
	taskCfg := &TaskConfig{}
	podSpec, err := initPodSpecPatch(containerSpec, componentSpec, executorInput, "27", "", "test", "run", "my-run-name", "1", "false", "false", taskCfg, "", nil, "", false, "", "ml-pipeline.kubeflow", "8887", nil, proxy.EmptyConfig())
	assert.Nil(t, err)
	// Should mount workspace to pod and also capture to TaskConfig
	assert.NotEmpty(t, podSpec.Volumes)
	assert.NotEmpty(t, podSpec.Containers[0].VolumeMounts)
	assert.NotEmpty(t, taskCfg.Volumes)
	assert.NotEmpty(t, taskCfg.VolumeMounts)

	if assert.Len(t, podSpec.Volumes, 1) {
		assert.Equal(t, "kfp-workspace", podSpec.Volumes[0].Name)
		if assert.NotNil(t, podSpec.Volumes[0].PersistentVolumeClaim) {
			assert.Equal(t, "my-run-name-kfp-workspace", podSpec.Volumes[0].PersistentVolumeClaim.ClaimName)
		}
	}

	if assert.Len(t, podSpec.Containers, 1) {
		if assert.Len(t, podSpec.Containers[0].VolumeMounts, 1) {
			assert.Equal(t, "kfp-workspace", podSpec.Containers[0].VolumeMounts[0].Name)
			assert.Equal(t, "/kfp-workspace", podSpec.Containers[0].VolumeMounts[0].MountPath)
		}
	}

	if assert.Len(t, taskCfg.Volumes, 1) {
		assert.Equal(t, "kfp-workspace", taskCfg.Volumes[0].Name)
		if assert.NotNil(t, taskCfg.Volumes[0].PersistentVolumeClaim) {
			assert.Equal(t, "my-run-name-kfp-workspace", taskCfg.Volumes[0].PersistentVolumeClaim.ClaimName)
		}
	}

	if assert.Len(t, taskCfg.VolumeMounts, 1) {
		assert.Equal(t, "kfp-workspace", taskCfg.VolumeMounts[0].Name)
		assert.Equal(t, "/kfp-workspace", taskCfg.VolumeMounts[0].MountPath)
	}
}

func TestWorkspaceMount_TriggeredByArtifactMetadata(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "python:3.9"}
	componentSpec := &pipelinespec.ComponentSpec{
		TaskConfigPassthroughs: []*pipelinespec.TaskConfigPassthrough{
			{
				Field:       pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES,
				ApplyToTask: true,
			},
		},
	}

	// Build an ExecutorInput that does NOT reference workspace path in params,
	// but contains an input artifact marked as already in workspace.
	execInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{
				"data": {
					Artifacts: []*pipelinespec.RuntimeArtifact{
						{
							Uri: "minio://mlpipeline/sample/sample.txt",
							Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{
								"_kfp_workspace": structpb.NewBoolValue(true),
							}},
						},
					},
				},
			},
		},
	}

	taskCfg := &TaskConfig{}
	podSpec, err := initPodSpecPatch(
		containerSpec,
		componentSpec,
		execInput,
		"27",
		"",
		"test",
		"0254beba-0be4-4065-8d97-7dc5e3adf300",
		"my-run-name",
		"1",
		"false",
		"false",
		taskCfg,
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		nil,
		proxy.EmptyConfig(),
	)
	assert.Nil(t, err)

	// Expect workspace volume mounted
	if assert.Len(t, podSpec.Volumes, 1) {
		assert.Equal(t, "kfp-workspace", podSpec.Volumes[0].Name)
		if assert.NotNil(t, podSpec.Volumes[0].PersistentVolumeClaim) {
			assert.Equal(t, "my-run-name-kfp-workspace", podSpec.Volumes[0].PersistentVolumeClaim.ClaimName)
		}
	}
	if assert.Len(t, podSpec.Containers, 1) {
		if assert.Len(t, podSpec.Containers[0].VolumeMounts, 1) {
			assert.Equal(t, "kfp-workspace", podSpec.Containers[0].VolumeMounts[0].Name)
			assert.Equal(t, "/kfp-workspace", podSpec.Containers[0].VolumeMounts[0].MountPath)
		}
	}

	// Expect volumes to be captured in TaskConfig
	if assert.Len(t, taskCfg.Volumes, 1) {
		assert.Equal(t, "kfp-workspace", taskCfg.Volumes[0].Name)
	}
	if assert.Len(t, taskCfg.VolumeMounts, 1) {
		assert.Equal(t, "kfp-workspace", taskCfg.VolumeMounts[0].Name)
		assert.Equal(t, "/kfp-workspace", taskCfg.VolumeMounts[0].MountPath)
	}
}

func Test_initPodSpecPatch_TaskConfig_Env_Passthrough_CaptureOnly(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image: "python:3.11",
		Env: []*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{{
			Name:  "FOO",
			Value: "bar",
		}},
	}
	componentSpec := &pipelinespec.ComponentSpec{
		TaskConfigPassthroughs: []*pipelinespec.TaskConfigPassthrough{
			{Field: pipelinespec.TaskConfigPassthroughType_ENV, ApplyToTask: false},
		},
	}
	executorInput := &pipelinespec.ExecutorInput{}
	taskCfg := &TaskConfig{}
	podSpec, err := initPodSpecPatch(containerSpec, componentSpec, executorInput, "27", "", "test", "run", "my-run-name", "1", "false", "false", taskCfg, "", nil, "", false, "", "ml-pipeline.kubeflow", "8887", nil, proxy.EmptyConfig())
	assert.Nil(t, err)

	// User-defined env should be captured to TaskConfig only, not applied to pod
	// However, KFP env vars (KFP_POD_NAME, KFP_POD_UID, NAMESPACE) are always added to pod
	assert.Len(t, podSpec.Containers[0].Env, 3)

	// Verify KFP env vars are present in pod
	kfpEnvVars := make(map[string]bool)
	for _, env := range podSpec.Containers[0].Env {
		kfpEnvVars[env.Name] = true
	}
	assert.True(t, kfpEnvVars["KFP_POD_NAME"])
	assert.True(t, kfpEnvVars["KFP_POD_UID"])
	assert.True(t, kfpEnvVars["NAMESPACE"])

	// Verify user-defined FOO env is NOT in pod spec
	assert.False(t, kfpEnvVars["FOO"])

	// Verify user-defined env is captured in TaskConfig
	if assert.Len(t, taskCfg.Env, 1) {
		assert.Equal(t, "FOO", taskCfg.Env[0].Name)
		assert.Equal(t, "bar", taskCfg.Env[0].Value)
	}
}

func Test_initPodSpecPatch_RejectsReservedRuntimeEnvVar(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image: "python:3.11",
		Env: []*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{{
			Name:  "NAMESPACE",
			Value: "user-controlled",
		}},
	}

	_, err := initPodSpecPatch(
		containerSpec,
		&pipelinespec.ComponentSpec{},
		&pipelinespec.ExecutorInput{},
		"27",
		"",
		"test",
		"run",
		"my-run-name",
		"1",
		"false",
		"false",
		&TaskConfig{},
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		nil,
		proxy.EmptyConfig(),
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reserved for KFP runtime identity")
}

func Test_extendPodSpecPatch_RejectsReservedSecretEnvVar(t *testing.T) {
	podSpec, err := initPodSpecPatch(
		&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "python:3.11"},
		&pipelinespec.ComponentSpec{},
		&pipelinespec.ExecutorInput{},
		"27",
		"",
		"test",
		"run",
		"my-run-name",
		"1",
		"false",
		"false",
		&TaskConfig{},
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		nil,
		proxy.EmptyConfig(),
	)
	require.NoError(t, err)

	err = extendPodSpecPatch(
		context.Background(),
		podSpec,
		common.Options{
			KubernetesExecutorConfig: &kubernetesplatform.KubernetesExecutorConfig{
				SecretAsEnv: []*kubernetesplatform.SecretAsEnv{{
					SecretName: "my-secret",
					KeyToEnv: []*kubernetesplatform.SecretAsEnv_SecretKeyToEnvMap{{
						SecretKey: "key",
						EnvVar:    "KFP_POD_NAME",
					}},
				}},
			},
		},
		nil,
		&TaskConfig{},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reserved for KFP runtime identity")
}

func Test_extendPodSpecPatch_RejectsReservedConfigMapAndFieldPathEnvVar(t *testing.T) {
	podSpec, err := initPodSpecPatch(
		&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "python:3.11"},
		&pipelinespec.ComponentSpec{},
		&pipelinespec.ExecutorInput{},
		"27",
		"",
		"test",
		"run",
		"my-run-name",
		"1",
		"false",
		"false",
		&TaskConfig{},
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		nil,
		proxy.EmptyConfig(),
	)
	require.NoError(t, err)

	err = extendPodSpecPatch(
		context.Background(),
		podSpec,
		common.Options{
			KubernetesExecutorConfig: &kubernetesplatform.KubernetesExecutorConfig{
				ConfigMapAsEnv: []*kubernetesplatform.ConfigMapAsEnv{{
					ConfigMapName: "my-config",
					KeyToEnv: []*kubernetesplatform.ConfigMapAsEnv_ConfigMapKeyToEnvMap{{
						ConfigMapKey: "key",
						EnvVar:       "KFP_POD_UID",
					}},
				}},
			},
		},
		nil,
		&TaskConfig{},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reserved for KFP runtime identity")

	err = extendPodSpecPatch(
		context.Background(),
		podSpec,
		common.Options{
			KubernetesExecutorConfig: &kubernetesplatform.KubernetesExecutorConfig{
				FieldPathAsEnv: []*kubernetesplatform.FieldPathAsEnv{{
					Name:      "NAMESPACE",
					FieldPath: "metadata.annotations['user-namespace']",
				}},
			},
		},
		nil,
		&TaskConfig{},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reserved for KFP runtime identity")
}

func Test_initPodSpecPatch_TaskConfig_Resources_Passthrough_ApplyAndCapture(t *testing.T) {
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image:   "python:3.11",
		Args:    []string{"--function_to_execute", "add"},
		Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
		Resources: &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec{
			CpuLimit:      2.0,
			MemoryLimit:   1.5,
			CpuRequest:    1.0,
			MemoryRequest: 0.65,
		},
	}
	componentSpec := &pipelinespec.ComponentSpec{
		TaskConfigPassthroughs: []*pipelinespec.TaskConfigPassthrough{
			{Field: pipelinespec.TaskConfigPassthroughType_RESOURCES, ApplyToTask: true},
		},
	}
	executorInput := &pipelinespec.ExecutorInput{}
	taskCfg := &TaskConfig{}
	podSpec, err := initPodSpecPatch(containerSpec, componentSpec, executorInput, "27", "", "test", "run", "my-run-name", "1", "false", "false", taskCfg, "", nil, "", false, "", "ml-pipeline.kubeflow", "8887", nil, proxy.EmptyConfig())
	assert.Nil(t, err)
	// Resources should be both on pod and in TaskConfig
	assert.NotEmpty(t, podSpec.Containers[0].Resources.Requests)
	assert.NotEmpty(t, podSpec.Containers[0].Resources.Limits)
	assert.NotEmpty(t, taskCfg.Resources.Requests)
	assert.NotEmpty(t, taskCfg.Resources.Limits)

	resPod := podSpec.Containers[0].Resources
	assert.Equal(t, k8sres.MustParse("1"), resPod.Requests[k8score.ResourceCPU])
	assert.Equal(t, k8sres.MustParse("2"), resPod.Limits[k8score.ResourceCPU])
	assert.Equal(t, k8sres.MustParse("0.65G"), resPod.Requests[k8score.ResourceMemory])
	assert.Equal(t, k8sres.MustParse("1.5G"), resPod.Limits[k8score.ResourceMemory])

	resCfg := taskCfg.Resources
	assert.Equal(t, k8sres.MustParse("1"), resCfg.Requests[k8score.ResourceCPU])
	assert.Equal(t, k8sres.MustParse("2"), resCfg.Limits[k8score.ResourceCPU])
	assert.Equal(t, k8sres.MustParse("0.65G"), resCfg.Requests[k8score.ResourceMemory])
	assert.Equal(t, k8sres.MustParse("1.5G"), resCfg.Limits[k8score.ResourceMemory])
}

func Test_initPodSpecPatch_TaskConfig_Affinity_NodeSelector_Tolerations_Passthrough(t *testing.T) {

	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "python:3.11"}
	componentSpec := &pipelinespec.ComponentSpec{
		TaskConfigPassthroughs: []*pipelinespec.TaskConfigPassthrough{
			{Field: pipelinespec.TaskConfigPassthroughType_KUBERNETES_AFFINITY, ApplyToTask: false},
			{Field: pipelinespec.TaskConfigPassthroughType_KUBERNETES_NODE_SELECTOR, ApplyToTask: false},
			{Field: pipelinespec.TaskConfigPassthroughType_KUBERNETES_TOLERATIONS, ApplyToTask: false},
		},
	}

	secs := int64(3600)
	k8sExecCfg := &kubernetesplatform.KubernetesExecutorConfig{
		NodeSelector: &kubernetesplatform.NodeSelector{Labels: map[string]string{"disktype": "ssd"}},
		Tolerations: []*kubernetesplatform.Toleration{{
			Key:               "example-key",
			Operator:          "Exists",
			Effect:            "NoExecute",
			TolerationSeconds: &secs,
		}},
		NodeAffinity: []*kubernetesplatform.NodeAffinityTerm{{
			MatchExpressions: []*kubernetesplatform.SelectorRequirement{{
				Key:      "zone",
				Operator: "In",
				Values:   []string{"us-west-1"},
			}},
		}},
	}

	opts := common.Options{
		PipelineName:             "p",
		Component:                componentSpec,
		Container:                containerSpec,
		KubernetesExecutorConfig: k8sExecCfg,
	}

	executorInput := &pipelinespec.ExecutorInput{Inputs: &pipelinespec.ExecutorInput_Inputs{ParameterValues: map[string]*structpb.Value{}}}

	taskCfg := &TaskConfig{}

	podSpec, err := initPodSpecPatch(containerSpec, componentSpec, executorInput, "27", "", "test", "run", "my-run-name", "1", "false", "false", taskCfg, "", nil, "", false, "", "ml-pipeline.kubeflow", "8887", nil, proxy.EmptyConfig())
	assert.Nil(t, err)

	err = extendPodSpecPatch(
		newTestLoggerContext(t),
		podSpec,
		opts,
		mapToIOParameters(map[string]*structpb.Value{}),
		taskCfg,
	)
	assert.Nil(t, err)

	assert.Nil(t, podSpec.Affinity)
	assert.Empty(t, podSpec.NodeSelector)
	assert.Empty(t, podSpec.Tolerations)

	assert.Equal(t, map[string]string{"disktype": "ssd"}, taskCfg.NodeSelector)
	if assert.Len(t, taskCfg.Tolerations, 1) {
		assert.Equal(t, "example-key", taskCfg.Tolerations[0].Key)
		assert.Equal(t, k8score.TaintEffect("NoExecute"), taskCfg.Tolerations[0].Effect)
		if assert.NotNil(t, taskCfg.Tolerations[0].TolerationSeconds) {
			assert.Equal(t, int64(3600), *taskCfg.Tolerations[0].TolerationSeconds)
		}
	}

	if assert.NotNil(t, taskCfg.Affinity) && assert.NotNil(t, taskCfg.Affinity.NodeAffinity) {
		if assert.NotNil(t, taskCfg.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution) {
			terms := taskCfg.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			if assert.NotEmpty(t, terms) && assert.NotEmpty(t, terms[0].MatchExpressions) {
				expr := terms[0].MatchExpressions[0]
				assert.Equal(t, "zone", expr.Key)
				assert.Equal(t, k8score.NodeSelectorOpIn, expr.Operator)
				assert.Equal(t, []string{"us-west-1"}, expr.Values)
			}
		}
	}
}

func Test_initPodSpecPatch_TaskConfig_Affinity_NodeSelector_Tolerations_ApplyAndCapture(t *testing.T) {

	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{Image: "python:3.11"}
	componentSpec := &pipelinespec.ComponentSpec{
		TaskConfigPassthroughs: []*pipelinespec.TaskConfigPassthrough{
			{Field: pipelinespec.TaskConfigPassthroughType_KUBERNETES_AFFINITY, ApplyToTask: true},
			{Field: pipelinespec.TaskConfigPassthroughType_KUBERNETES_NODE_SELECTOR, ApplyToTask: true},
			{Field: pipelinespec.TaskConfigPassthroughType_KUBERNETES_TOLERATIONS, ApplyToTask: true},
		},
	}

	secs := int64(3600)
	weight := int32(100)
	k8sExecCfg := &kubernetesplatform.KubernetesExecutorConfig{
		NodeSelector: &kubernetesplatform.NodeSelector{Labels: map[string]string{"disktype": "ssd"}},
		Tolerations: []*kubernetesplatform.Toleration{{
			Key:               "example-key",
			Operator:          "Exists",
			Effect:            "NoExecute",
			TolerationSeconds: &secs,
		}},
		NodeAffinity: []*kubernetesplatform.NodeAffinityTerm{{
			MatchExpressions: []*kubernetesplatform.SelectorRequirement{{
				Key:      "zone",
				Operator: "In",
				Values:   []string{"us-west-1"},
			}},
			Weight: &weight,
		}},
	}

	opts := common.Options{
		PipelineName:             "p",
		Component:                componentSpec,
		Container:                containerSpec,
		KubernetesExecutorConfig: k8sExecCfg,
	}

	executorInput := &pipelinespec.ExecutorInput{Inputs: &pipelinespec.ExecutorInput_Inputs{ParameterValues: map[string]*structpb.Value{}}}
	taskCfg := &TaskConfig{}

	podSpec, err := initPodSpecPatch(containerSpec, componentSpec, executorInput, "27", "", "test", "run", "my-run-name", "1", "false", "false", taskCfg, "", nil, "", false, "", "ml-pipeline.kubeflow", "8887", nil, proxy.EmptyConfig())
	assert.Nil(t, err)

	err = extendPodSpecPatch(
		newTestLoggerContext(t),
		podSpec,
		opts,
		mapToIOParameters(map[string]*structpb.Value{}),
		taskCfg,
	)
	assert.Nil(t, err)

	assert.Equal(t, map[string]string{"disktype": "ssd"}, podSpec.NodeSelector)
	if assert.Len(t, podSpec.Tolerations, 1) {
		assert.Equal(t, "example-key", podSpec.Tolerations[0].Key)
		assert.Equal(t, k8score.TaintEffect("NoExecute"), podSpec.Tolerations[0].Effect)
		if assert.NotNil(t, podSpec.Tolerations[0].TolerationSeconds) {
			assert.Equal(t, int64(3600), *podSpec.Tolerations[0].TolerationSeconds)
		}
	}

	if assert.NotNil(t, podSpec.Affinity) && assert.NotNil(t, podSpec.Affinity.NodeAffinity) {
		prefs := podSpec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
		if assert.NotEmpty(t, prefs) {
			assert.Equal(t, int32(100), prefs[0].Weight)
			if assert.NotEmpty(t, prefs[0].Preference.MatchExpressions) {
				expr := prefs[0].Preference.MatchExpressions[0]
				assert.Equal(t, "zone", expr.Key)
				assert.Equal(t, k8score.NodeSelectorOpIn, expr.Operator)
				assert.Equal(t, []string{"us-west-1"}, expr.Values)
			}
		}
	}

	assert.Equal(t, map[string]string{"disktype": "ssd"}, taskCfg.NodeSelector)
	if assert.Len(t, taskCfg.Tolerations, 1) {
		assert.Equal(t, "example-key", taskCfg.Tolerations[0].Key)
		assert.Equal(t, k8score.TaintEffect("NoExecute"), taskCfg.Tolerations[0].Effect)
		if assert.NotNil(t, taskCfg.Tolerations[0].TolerationSeconds) {
			assert.Equal(t, int64(3600), *taskCfg.Tolerations[0].TolerationSeconds)
		}
	}

	if assert.NotNil(t, taskCfg.Affinity) && assert.NotNil(t, taskCfg.Affinity.NodeAffinity) {
		prefs := taskCfg.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
		if assert.NotEmpty(t, prefs) {
			assert.Equal(t, int32(100), prefs[0].Weight)
			if assert.NotEmpty(t, prefs[0].Preference.MatchExpressions) {
				expr := prefs[0].Preference.MatchExpressions[0]
				assert.Equal(t, "zone", expr.Key)
				assert.Equal(t, k8score.NodeSelectorOpIn, expr.Operator)
				assert.Equal(t, []string{"us-west-1"}, expr.Values)
			}
		}
	}
}

func Test_initPodSpecPatch_mlPipelineServerConfig(t *testing.T) {

	customAddress := "custom-ml-pipeline.custom-namespace.svc.cluster.local"
	customPort := "9999"
	taskCfg := &TaskConfig{}
	podSpec, err := initPodSpecPatch(
		&pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{},
		&pipelinespec.ComponentSpec{},
		&pipelinespec.ExecutorInput{},
		"27",
		"",
		"test",
		"0254beba-0be4-4065-8d97-7dc5e3adf300",
		"my-run-name",
		"1",
		"false",
		"false",
		taskCfg,
		"",
		nil,
		"",
		false,
		"",
		customAddress,
		customPort,
		nil,
		proxy.EmptyConfig(),
	)
	assert.Nil(t, err)
	assert.NotNil(t, podSpec)

	cmd := podSpec.Containers[0].Command

	var foundAddress, foundPort bool
	for idx, val := range cmd {
		if val == "--ml_pipeline_server_address" && idx+1 < len(cmd) {
			assert.Equal(t, customAddress, cmd[idx+1],
				"--ml_pipeline_server_address should have custom value, not default")
			foundAddress = true
		}
		if val == "--ml_pipeline_server_port" && idx+1 < len(cmd) {
			assert.Equal(t, customPort, cmd[idx+1],
				"--ml_pipeline_server_port should have custom value, not default")
			foundPort = true
		}
	}
	assert.True(t, foundAddress, "--ml_pipeline_server_address not found in launcher command")
	assert.True(t, foundPort, "--ml_pipeline_server_port not found in launcher command")
}

func Test_validateNonRoot(t *testing.T) {
	validOpts := func() common.Options {
		return common.Options{
			PipelineName: "pipeline-1",
			Run:          &apiv2.Run{RunId: "run-1"},
			Component:    &pipelinespec.ComponentSpec{},
			Task:         &pipelinespec.PipelineTaskSpec{TaskInfo: &pipelinespec.PipelineTaskInfo{Name: "task-1"}},
			ParentTask:   &apiv2.PipelineTask{TaskId: "parent-task", ScopePath: "root"},
		}
	}
	tests := []struct {
		name    string
		opts    common.Options
		wantErr bool
		errMsg  string
	}{
		{
			name:    "missing pipeline name returns error",
			opts:    common.Options{},
			wantErr: true,
			errMsg:  "pipeline name is required",
		},
		{
			name:    "missing run ID returns error",
			opts:    common.Options{PipelineName: "pipeline-1"},
			wantErr: true,
			errMsg:  "KFP run ID is required",
		},
		{
			name: "nil component spec returns error",
			opts: common.Options{
				PipelineName: "pipeline-1",
				Run:          &apiv2.Run{RunId: "run-1"},
			},
			wantErr: true,
			errMsg:  "component spec is required",
		},
		{
			name: "missing task name returns error",
			opts: common.Options{
				PipelineName: "pipeline-1",
				Run:          &apiv2.Run{RunId: "run-1"},
				Component:    &pipelinespec.ComponentSpec{},
			},
			wantErr: true,
			errMsg:  "task spec is required",
		},
		{
			name: "runtime config present returns error",
			opts: func() common.Options {
				opts := validOpts()
				opts.RuntimeConfig = &pipelinespec.PipelineJob_RuntimeConfig{}
				return opts
			}(),
			wantErr: true,
			errMsg:  "runtime config is unnecessary",
		},
		{
			name: "missing parent task returns error",
			opts: common.Options{
				PipelineName: "pipeline-1",
				Run:          &apiv2.Run{RunId: "run-1"},
				Component:    &pipelinespec.ComponentSpec{},
				Task:         &pipelinespec.PipelineTaskSpec{TaskInfo: &pipelinespec.PipelineTaskInfo{Name: "task-1"}},
			},
			wantErr: true,
			errMsg:  "parent task scope path is required for DAG",
		},
		{
			name: "missing parent task id returns error",
			opts: common.Options{
				PipelineName: "pipeline-1",
				Run:          &apiv2.Run{RunId: "run-1"},
				Component:    &pipelinespec.ComponentSpec{},
				Task:         &pipelinespec.PipelineTaskSpec{TaskInfo: &pipelinespec.PipelineTaskInfo{Name: "task-1"}},
				ParentTask:   &apiv2.PipelineTask{ScopePath: "root"},
			},
			wantErr: true,
			errMsg:  "parent task is required",
		},
		{
			name:    "valid non-root options pass validation",
			opts:    validOpts(),
			wantErr: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateNonRoot(test.opts)
			if test.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), test.errMsg)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func Test_provisionOutputs(t *testing.T) {
	tests := []struct {
		name             string
		pipelineRoot     string
		taskName         string
		outputsSpec      *pipelinespec.ComponentOutputsSpec
		outputURISalt    string
		publishOutput    string
		wantArtifacts    []string
		wantParameters   []string
		wantLogsArtifact bool
		wantOutputFile   string
	}{
		{
			name:         "provisions output artifacts with URIs",
			pipelineRoot: "gs://my-bucket/pipeline-root",
			taskName:     "my-task",
			outputsSpec: &pipelinespec.ComponentOutputsSpec{
				Artifacts: map[string]*pipelinespec.ComponentOutputsSpec_ArtifactSpec{
					"model": {
						ArtifactType: &pipelinespec.ArtifactTypeSchema{
							Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
								SchemaTitle: "system.Model",
							},
						},
					},
				},
			},
			outputURISalt:    "salt-123",
			publishOutput:    "false",
			wantArtifacts:    []string{"model"},
			wantLogsArtifact: false,
			wantOutputFile:   "/gcs/my-bucket/pipeline-root/my-task/salt-123/output_metadata.json",
		},
		{
			name:         "provisions output parameters",
			pipelineRoot: "gs://my-bucket/pipeline-root",
			taskName:     "my-task",
			outputsSpec: &pipelinespec.ComponentOutputsSpec{
				Parameters: map[string]*pipelinespec.ComponentOutputsSpec_ParameterSpec{
					"accuracy": {ParameterType: pipelinespec.ParameterType_NUMBER_DOUBLE},
					"model_id": {ParameterType: pipelinespec.ParameterType_STRING},
				},
			},
			outputURISalt:  "salt-456",
			publishOutput:  "false",
			wantParameters: []string{"accuracy", "model_id"},
		},
		{
			name:         "publish logs adds executor-logs artifact",
			pipelineRoot: "gs://my-bucket/pipeline-root",
			taskName:     "my-task",
			outputsSpec: &pipelinespec.ComponentOutputsSpec{
				Artifacts: map[string]*pipelinespec.ComponentOutputsSpec_ArtifactSpec{
					"output": {
						ArtifactType: &pipelinespec.ArtifactTypeSchema{
							Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
								SchemaTitle: "system.Artifact",
							},
						},
					},
				},
			},
			outputURISalt:    "salt-789",
			publishOutput:    "true",
			wantArtifacts:    []string{"output", "executor-logs"},
			wantLogsArtifact: true,
		},
		{
			name:             "nil artifacts with publish logs only adds executor-logs",
			pipelineRoot:     "gs://my-bucket/pipeline-root",
			taskName:         "my-task",
			outputsSpec:      &pipelinespec.ComponentOutputsSpec{},
			outputURISalt:    "salt-000",
			publishOutput:    "true",
			wantArtifacts:    []string{"executor-logs"},
			wantLogsArtifact: true,
		},
		{
			name:          "empty outputs spec produces no artifacts or parameters",
			pipelineRoot:  "gs://my-bucket/pipeline-root",
			taskName:      "my-task",
			outputsSpec:   &pipelinespec.ComponentOutputsSpec{},
			outputURISalt: "salt-empty",
			publishOutput: "false",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			outputs := provisionOutputs(
				test.pipelineRoot,
				test.taskName,
				test.outputsSpec,
				test.outputURISalt,
				test.publishOutput,
			)
			assert.NotNil(t, outputs)
			assert.NotNil(t, outputs.Artifacts)
			assert.NotNil(t, outputs.Parameters)
			assert.NotEmpty(t, outputs.OutputFile)
			if test.wantOutputFile != "" {
				assert.Equal(t, test.wantOutputFile, outputs.OutputFile)
			}

			for _, artifactName := range test.wantArtifacts {
				artifactList, ok := outputs.Artifacts[artifactName]
				assert.True(t, ok, "expected artifact %q", artifactName)
				if ok {
					assert.Len(t, artifactList.Artifacts, 1)
					assert.NotEmpty(t, artifactList.Artifacts[0].Uri)
					assert.Contains(t, artifactList.Artifacts[0].Uri, test.pipelineRoot)
				}
			}

			for _, paramName := range test.wantParameters {
				param, ok := outputs.Parameters[paramName]
				assert.True(t, ok, "expected parameter %q", paramName)
				if ok {
					assert.Equal(t, fmt.Sprintf("/tmp/kfp/outputs/%s", paramName), param.OutputFile)
				}
			}

			if test.wantLogsArtifact {
				_, ok := outputs.Artifacts["executor-logs"]
				assert.True(t, ok, "expected executor-logs artifact when publishOutput is true")
			}

			if len(test.wantArtifacts) == 0 && !test.wantLogsArtifact {
				assert.Empty(t, outputs.Artifacts, "expected no artifacts for empty outputs spec")
			}
			if len(test.wantParameters) == 0 {
				assert.Empty(t, outputs.Parameters, "expected no parameters for empty outputs spec")
			}
		})
	}
}

// recordingDispatcher records plugin lifecycle calls for test assertions.
type recordingDispatcher struct {
	plugins.NoOpDispatcher
	appliedProperties map[string]string
	startCount        int
	endCount          int
	endStates         []apiv2.PipelineTask_TaskState
	endErr            error
	envErr            error
}

func (r *recordingDispatcher) ApplyCustomProperties(properties map[string]string) {
	r.appliedProperties = properties
}

func (r *recordingDispatcher) OnTaskStart(_ context.Context, _ *plugins.TaskInfo) (*plugins.TaskStartResult, error) {
	r.startCount++
	return &plugins.TaskStartResult{
		CustomProperties: map[string]string{"plugins.test": "1"},
	}, nil
}

func (r *recordingDispatcher) OnTaskEnd(_ context.Context, taskInfo *plugins.TaskInfo) error {
	r.endCount++
	if taskInfo != nil {
		r.endStates = append(r.endStates, taskInfo.RunStatus)
	}
	return r.endErr
}

func (r *recordingDispatcher) RetrieveUserContainerEnvVars(_ *plugins.TaskInfo) ([]k8score.EnvVar, error) {
	if r.envErr != nil {
		return nil, r.envErr
	}
	return nil, nil
}

func TestApplyParentPluginCustomProperties_WithProperties(t *testing.T) {
	parentTask := &apiv2.PipelineTask{
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{
			CustomProperties: map[string]*structpb.Value{
				"plugins.mlflow.run_id": structpb.NewStringValue("nested-run-123"),
			},
		},
	}
	recorder := &recordingDispatcher{}
	applyParentPluginCustomProperties(recorder, parentTask)

	require.NotNil(t, recorder.appliedProperties)
	assert.Equal(t, "nested-run-123", recorder.appliedProperties["plugins.mlflow.run_id"])
}

func TestApplyParentPluginCustomProperties_NilParentTask(t *testing.T) {
	recorder := &recordingDispatcher{}
	applyParentPluginCustomProperties(recorder, nil)

	assert.Nil(t, recorder.appliedProperties)
}

func TestApplyParentPluginCustomProperties_NoCustomProperties(t *testing.T) {
	parentTask := &apiv2.PipelineTask{}
	recorder := &recordingDispatcher{}
	applyParentPluginCustomProperties(recorder, parentTask)

	assert.Nil(t, recorder.appliedProperties)
}

func TestContainer_PluginLifecycle_PostStartErrorEndsOnce(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	recorder := &recordingDispatcher{envErr: fmt.Errorf("env inject failed")}
	opts.PluginDispatcher = recorder

	_, err = Container(context.Background(), opts, tc.ClientManager)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "env inject failed")
	assert.Equal(t, 1, recorder.startCount)
	assert.Equal(t, 1, recorder.endCount)
	require.Len(t, recorder.endStates, 1)
	assert.Equal(t, apiv2.PipelineTask_FAILED, recorder.endStates[0])
}

func TestContainer_PluginLifecycle_SuccessfulHandoffLeavesOpen(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	recorder := &recordingDispatcher{}
	opts.PluginDispatcher = recorder

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	require.NoError(t, err)
	require.NotNil(t, execution)
	assert.Equal(t, 1, recorder.startCount)
	assert.Equal(t, 0, recorder.endCount, "launcher handoff must leave plugin task open")
}

func TestContainer_PluginLifecycle_OnTaskEndErrorDoesNotPanic(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	recorder := &recordingDispatcher{
		envErr: fmt.Errorf("env inject failed"),
		endErr: fmt.Errorf("plugin end failed"),
	}
	opts.PluginDispatcher = recorder

	_, err = Container(context.Background(), opts, tc.ClientManager)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "env inject failed", "original execution error must be preserved when end hook also fails")
	assert.NotContains(t, err.Error(), "plugin end failed")
	assert.Equal(t, 1, recorder.startCount)
	assert.Equal(t, 1, recorder.endCount)
}

func TestContainer_PluginLifecycle_CacheHitEndsOnceCached(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	opts.Task = proto.Clone(taskSpec).(*pipelinespec.PipelineTaskSpec)
	opts.Task.CachingOptions = &pipelinespec.PipelineTaskSpec_CachingOptions{EnableCache: true}

	cachedTask := &apiv2.PipelineTask{
		TaskId: "prior-cached-task",
		RunId:  "prior-run",
		Name:   "create-dataset",
		State:  apiv2.PipelineTask_SUCCEEDED,
		Outputs: &apiv2.PipelineTask_InputOutputs{
			Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{},
		},
	}
	tc.ClientManager = clientmanager.NewFakeClientManager(
		tc.ClientManager.K8sClient(),
		&forceCacheHitAPI{API: tc.MockAPI, cachedTask: cachedTask},
	)

	recorder := &recordingDispatcher{}
	opts.PluginDispatcher = recorder

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	require.NoError(t, err)
	require.NotNil(t, execution)
	require.NotNil(t, execution.Cached)
	assert.True(t, *execution.Cached)
	assert.Equal(t, 1, recorder.startCount)
	assert.Equal(t, 1, recorder.endCount)
	require.Len(t, recorder.endStates, 1)
	assert.Equal(t, apiv2.PipelineTask_CACHED, recorder.endStates[0])
	stored, err := tc.MockAPI.GetTask(context.Background(), &apiv2.GetTaskRequest{RunId: opts.Run.GetRunId(), TaskId: execution.TaskID})
	require.NoError(t, err)
	require.Equal(t, cachedTask.GetTaskId(), stored.GetCachedTaskId())

}

// forceCacheHitAPI returns a fixed cached task for every FindCachedTask lookup.
type forceCacheHitAPI struct {
	kfpapi.API
	cachedTask *apiv2.PipelineTask
}

func (f *forceCacheHitAPI) FindCachedTask(
	_ context.Context,
	_ *apiv2.FindCachedTaskRequest,
) (*apiv2.FindCachedTaskResponse, error) {
	return &apiv2.FindCachedTaskResponse{Task: f.cachedTask}, nil
}

func TestContainer_PluginLifecycle_SkippedEndsOnce(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	opts.Task = proto.Clone(taskSpec).(*pipelinespec.PipelineTaskSpec)
	opts.Task.TriggerPolicy = &pipelinespec.PipelineTaskSpec_TriggerPolicy{
		Condition: "false",
	}
	recorder := &recordingDispatcher{}
	opts.PluginDispatcher = recorder

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	require.NoError(t, err)
	require.NotNil(t, execution)
	require.NotNil(t, execution.Condition)
	assert.False(t, *execution.Condition)
	assert.Equal(t, 1, recorder.startCount)
	assert.Equal(t, 1, recorder.endCount)
	require.Len(t, recorder.endStates, 1)
	assert.Equal(t, apiv2.PipelineTask_SKIPPED, recorder.endStates[0])
}

func TestContainer_PluginLifecycle_PreStartFailureDoesNotCallEnd(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	recorder := &recordingDispatcher{}
	opts.PluginDispatcher = recorder

	k8sClient := k8sfake.NewClientset()
	k8sClient.PrependReactor("get", "configmaps", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("simulated configmap failure")
	})
	tc.ClientManager = clientmanager.NewFakeClientManager(k8sClient, tc.MockAPI)

	_, err = Container(context.Background(), opts, tc.ClientManager)
	require.Error(t, err)
	assert.Equal(t, 0, recorder.startCount, "OnTaskStart should not run before plugin start")
	assert.Equal(t, 0, recorder.endCount, "OnTaskEnd should not run when start never ran")
}

func TestContainer_PluginLifecycle_CustomPropertiesSetOnTask(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	recorder := &recordingDispatcher{}
	opts.PluginDispatcher = recorder

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	require.NoError(t, err)
	require.NotEmpty(t, execution.TaskID)

	task, err := tc.ClientManager.KFPAPIClient().GetTask(context.Background(), &apiv2.GetTaskRequest{
		TaskId: execution.TaskID,
		RunId:  tc.Run.GetRunId(),
	})
	require.NoError(t, err)
	require.NotNil(t, task.GetStatusMetadata())
	require.NotNil(t, task.GetStatusMetadata().GetCustomProperties())
	assert.Equal(t, "1", task.GetStatusMetadata().GetCustomProperties()["plugins.test"].GetStringValue())
}

func TestUpdateTaskAttemptLocalFieldsAfterCreate_PreservesStatusMetadata(t *testing.T) {
	mockAPI := kfpapi.NewMockAPI()
	run := &apiv2.Run{RunId: "run-retry"}
	mockAPI.AddRun(run)

	existingTask := &apiv2.PipelineTask{
		TaskId:    "task-1",
		RunId:     run.GetRunId(),
		Name:      "train",
		Type:      apiv2.PipelineTask_RUNTIME,
		State:     apiv2.PipelineTask_FAILED,
		ScopePath: "root",
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{
			CustomProperties: map[string]*structpb.Value{
				"plugins.mlflow.run_id": structpb.NewStringValue("old-run"),
			},
		},
	}
	_, err := mockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		Task:  existingTask,
		RunId: run.GetRunId(),
	})
	require.NoError(t, err)

	attemptFields := &apiv2.PipelineTask{
		State: apiv2.PipelineTask_RUNNING,
		StatusMetadata: &apiv2.PipelineTask_StatusMetadata{
			CustomProperties: map[string]*structpb.Value{
				"plugins.mlflow.run_id": structpb.NewStringValue("new-run"),
			},
		},
	}
	updated, err := updateTaskAttemptLocalFieldsAfterCreate(
		context.Background(),
		mockAPI,
		existingTask,
		attemptFields,
	)
	require.NoError(t, err)
	require.NotNil(t, updated.GetStatusMetadata())
	require.Equal(
		t,
		"new-run",
		updated.GetStatusMetadata().GetCustomProperties()["plugins.mlflow.run_id"].GetStringValue(),
	)
	require.Equal(t, apiv2.PipelineTask_RUNNING, updated.GetState())
}

// A $(VAR) reference in a value expands from the entries before it, so the pod
// has to get user env in spec order. The cache key hashes that same order.
func Test_initPodSpecPatch_keepsUserEnvOrder(t *testing.T) {

	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image:   "python:3.11",
		Command: []string{"sh", "-ec", "python3 -m kfp.components.executor_main"},
		Env: []*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{
			{Name: "B", Value: "$(A)"},
			{Name: "A", Value: "x"},
		},
	}

	podSpec, err := initPodSpecPatch(
		containerSpec,
		&pipelinespec.ComponentSpec{},
		&pipelinespec.ExecutorInput{},
		"27",
		"",
		"test",
		"0254beba-0be4-4065-8d97-7dc5e3adf300",
		"my-run-name",
		"1",
		"false",
		"false",
		&TaskConfig{},
		"",
		nil,
		"",
		false,
		"",
		"ml-pipeline.kubeflow",
		"8887",
		nil,
		proxy.EmptyConfig(),
	)
	require.NoError(t, err)
	require.Len(t, podSpec.Containers, 1)

	var userEnv []k8score.EnvVar
	for _, env := range podSpec.Containers[0].Env {
		if env.Name == "A" || env.Name == "B" {
			userEnv = append(userEnv, env)
		}
	}
	assert.Equal(t, []k8score.EnvVar{
		{Name: "B", Value: "$(A)"},
		{Name: "A", Value: "x"},
	}, userEnv)
}

type retryAwareMockAPI struct {
	kfpapi.API
	cachedTask        *apiv2.PipelineTask
	registeredTaskID  string
	hasRegisteredPods bool
	updatedStates     []apiv2.PipelineTask_TaskState
	updatedPods       [][]string
}

func (r *retryAwareMockAPI) FindCachedTask(
	_ context.Context,
	_ *apiv2.FindCachedTaskRequest,
) (*apiv2.FindCachedTaskResponse, error) {
	if r.cachedTask != nil {
		return &apiv2.FindCachedTaskResponse{Task: r.cachedTask}, nil
	}
	return r.API.FindCachedTask(context.Background(), nil)
}

func (r *retryAwareMockAPI) UpdateTask(
	ctx context.Context,
	req *apiv2.UpdateTaskRequest,
) (*apiv2.PipelineTask, error) {
	r.updatedStates = append(r.updatedStates, req.GetTask().GetState())
	var podNames []string
	for _, pod := range req.GetTask().GetPods() {
		podNames = append(podNames, pod.GetName())
	}
	r.updatedPods = append(r.updatedPods, podNames)
	if req.GetTaskId() == r.registeredTaskID && !r.hasRegisteredPods {
		isTerminal := req.GetTask().GetState() == apiv2.PipelineTask_CACHED ||
			req.GetTask().GetState() == apiv2.PipelineTask_SKIPPED ||
			req.GetTask().GetState() == apiv2.PipelineTask_FAILED ||
			req.GetTask().GetState() == apiv2.PipelineTask_SUCCEEDED
		if isTerminal {
			return nil, fmt.Errorf("stale task update: terminal update rejected because task %s is waiting for retry pod to register", req.GetTaskId())
		}
		if req.GetTask().GetState() == apiv2.PipelineTask_RUNNING && len(req.GetTask().GetPods()) > 0 {
			r.hasRegisteredPods = true
		}
	}
	return r.API.UpdateTask(ctx, req)
}

func TestContainer_RetryCacheHit_EstablishesDriverAttemptBeforeTerminalCached(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	opts.Task = proto.Clone(taskSpec).(*pipelinespec.PipelineTaskSpec)
	opts.Task.CachingOptions = &pipelinespec.PipelineTaskSpec_CachingOptions{EnableCache: true}

	cachedTask := &apiv2.PipelineTask{
		TaskId: "prior-cached-task",
		RunId:  "prior-run",
		Name:   "create-dataset",
		State:  apiv2.PipelineTask_SUCCEEDED,
		Outputs: &apiv2.PipelineTask_InputOutputs{
			Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{},
		},
	}
	existingResetTask := &apiv2.PipelineTask{
		TaskId:       "retry-task-1",
		RunId:        opts.Run.GetRunId(),
		ParentTaskId: util.StringPointer(opts.ParentTask.GetTaskId()),
		ScopePath:    opts.ScopePath.DotNotation(),
		Name:         opts.TaskName,
		Type:         apiv2.PipelineTask_RUNTIME,
		State:        apiv2.PipelineTask_RUNNING,
		// Pods is empty, matching task reset for retry
	}
	_, err = tc.MockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		Task:  existingResetTask,
		RunId: opts.Run.GetRunId(),
	})
	require.NoError(t, err)

	mock := &retryAwareMockAPI{
		API:              tc.MockAPI,
		cachedTask:       cachedTask,
		registeredTaskID: "retry-task-1",
	}
	tc.ClientManager = clientmanager.NewFakeClientManager(
		tc.ClientManager.K8sClient(),
		mock,
	)

	recorder := &recordingDispatcher{}
	opts.PluginDispatcher = recorder

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	require.NoError(t, err)
	require.NotNil(t, execution)
	require.NotNil(t, execution.Cached)
	assert.True(t, *execution.Cached)

	// Verify driver established RUNNING attempt before finalizing to CACHED
	require.GreaterOrEqual(t, len(mock.updatedStates), 2)
	assert.Equal(t, apiv2.PipelineTask_RUNNING, mock.updatedStates[0], "first update must register attempt in RUNNING state")
	assert.Equal(t, apiv2.PipelineTask_CACHED, mock.updatedStates[1], "second update must finalize to CACHED")
	assert.Equal(t, 1, recorder.startCount)
	assert.Equal(t, 1, recorder.endCount)
	require.Len(t, recorder.endStates, 1)
	assert.Equal(t, apiv2.PipelineTask_CACHED, recorder.endStates[0])
}

func TestContainer_RetrySkipped_EstablishesDriverAttemptBeforeTerminalSkipped(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	opts.Task = proto.Clone(taskSpec).(*pipelinespec.PipelineTaskSpec)
	opts.Task.TriggerPolicy = &pipelinespec.PipelineTaskSpec_TriggerPolicy{
		Condition: "false",
	}

	existingResetTask := &apiv2.PipelineTask{
		TaskId:       "retry-task-2",
		RunId:        opts.Run.GetRunId(),
		ParentTaskId: util.StringPointer(opts.ParentTask.GetTaskId()),
		ScopePath:    opts.ScopePath.DotNotation(),
		Name:         opts.TaskName,
		Type:         apiv2.PipelineTask_RUNTIME,
		State:        apiv2.PipelineTask_RUNNING,
		// Pods is empty, matching task reset for retry
	}
	_, err = tc.MockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		Task:  existingResetTask,
		RunId: opts.Run.GetRunId(),
	})
	require.NoError(t, err)

	mock := &retryAwareMockAPI{
		API:              tc.MockAPI,
		registeredTaskID: "retry-task-2",
	}
	tc.ClientManager = clientmanager.NewFakeClientManager(
		tc.ClientManager.K8sClient(),
		mock,
	)

	recorder := &recordingDispatcher{}
	opts.PluginDispatcher = recorder

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	require.NoError(t, err)
	require.NotNil(t, execution)
	require.NotNil(t, execution.Condition)
	assert.False(t, *execution.Condition)

	// Verify driver established RUNNING attempt before finalizing to SKIPPED
	require.GreaterOrEqual(t, len(mock.updatedStates), 2)
	assert.Equal(t, apiv2.PipelineTask_RUNNING, mock.updatedStates[0], "first update must register attempt in RUNNING state")
	assert.Equal(t, apiv2.PipelineTask_SKIPPED, mock.updatedStates[1], "second update must finalize to SKIPPED")
	assert.Equal(t, 1, recorder.startCount)
	assert.Equal(t, 1, recorder.endCount)
	require.Len(t, recorder.endStates, 1)
	assert.Equal(t, apiv2.PipelineTask_SKIPPED, recorder.endStates[0])
}

// A driver pod retried by Argo finds the row an earlier driver pod left. It must register itself
// as RUNNING next to the earlier pod before its terminal update, or the store would treat that
// update as the old attempt changing state.
func TestContainer_RetriedDriverPod_RegistersBesideEarlierDriverPod(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	opts.PodName = "driver-attempt-2"
	opts.PodUID = "driver-uid-2"
	opts.Task = proto.Clone(taskSpec).(*pipelinespec.PipelineTaskSpec)
	opts.Task.TriggerPolicy = &pipelinespec.PipelineTaskSpec_TriggerPolicy{Condition: "false"}

	_, err = tc.MockAPI.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		Task: &apiv2.PipelineTask{
			TaskId:       "retry-task-3",
			RunId:        opts.Run.GetRunId(),
			ParentTaskId: util.StringPointer(opts.ParentTask.GetTaskId()),
			ScopePath:    opts.ScopePath.DotNotation(),
			Name:         opts.TaskName,
			Type:         apiv2.PipelineTask_RUNTIME,
			State:        apiv2.PipelineTask_FAILED,
			Pods: []*apiv2.PipelineTask_TaskPod{
				{Name: "driver-attempt-1", Uid: "driver-uid-1", Type: apiv2.PipelineTask_DRIVER},
			},
		},
		RunId: opts.Run.GetRunId(),
	})
	require.NoError(t, err)

	mock := &retryAwareMockAPI{API: tc.MockAPI, registeredTaskID: "retry-task-3", hasRegisteredPods: true}
	tc.ClientManager = clientmanager.NewFakeClientManager(tc.ClientManager.K8sClient(), mock)

	_, err = Container(context.Background(), opts, tc.ClientManager)
	require.NoError(t, err)

	require.GreaterOrEqual(t, len(mock.updatedStates), 2)
	assert.Equal(t, apiv2.PipelineTask_RUNNING, mock.updatedStates[0], "the new driver attempt must register as RUNNING first")
	assert.Equal(t, []string{"driver-attempt-1", "driver-attempt-2"}, mock.updatedPods[0])
	assert.Equal(t, apiv2.PipelineTask_SKIPPED, mock.updatedStates[1])
	assert.Equal(t, []string{"driver-attempt-1", "driver-attempt-2"}, mock.updatedPods[1], "the earlier driver pod must stay recorded")
}
