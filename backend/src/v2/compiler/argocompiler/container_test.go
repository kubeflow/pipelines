// Copyright 2021-2024 The Kubeflow Authors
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

package argocompiler

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	wfapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	backendcommon "github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient"
	"github.com/kubeflow/pipelines/backend/src/v2/config"
	"github.com/kubeflow/pipelines/kubernetes_platform/go/kubernetesplatform"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	k8score "k8s.io/api/core/v1"
)

func TestContainerDoesNotSaveSpecOrImplementationToWorkflowArguments(t *testing.T) {
	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Arguments: wfapi.Arguments{Parameters: []wfapi.Parameter{}},
				Templates: []wfapi.Template{},
			},
		},
	}

	componentSpec := &pipelinespec.ComponentSpec{
		Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "exec-test"},
	}
	containerSpec := &pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec{
		Image:   "python:3.11",
		Command: []string{"python"},
		Args:    []string{"-c", "print('hello')"},
	}

	require.NoError(t, c.Container("comp-test", componentSpec, containerSpec))

	assert.Empty(t, c.wf.Spec.Arguments.Parameters, "container tasks should not store spec or implementation workflow arguments")
}

func TestAddContainerExecutorTemplate(t *testing.T) {
	tests := []struct {
		name                  string
		configMapName         string
		configMapKey          string
		mountPath             string
		expectedVolumeName    string
		expectedConfigMapName string
		expectedMountPath     string
	}{
		{
			name:                  "Test with valid settings",
			configMapName:         "kube-root-ca.crt",
			configMapKey:          "ca.crt",
			mountPath:             "/etc/ssl/custom",
			expectedVolumeName:    "ca-bundle",
			expectedConfigMapName: "kube-root-ca.crt",
			expectedMountPath:     "/etc/ssl/custom/ca.crt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			c := &workflowCompiler{
				templates: make(map[string]*wfapi.Template),
				wf: &wfapi.Workflow{
					Spec: wfapi.WorkflowSpec{
						Templates: []wfapi.Template{},
					},
				},
			}

			c.addContainerExecutorTemplate(&pipelinespec.PipelineTaskSpec{ComponentRef: &pipelinespec.ComponentRef{Name: "comp-test-ref"}}, &kubernetesplatform.KubernetesExecutorConfig{})
			assert.NotEmpty(t, "system-container-impl", "Template name should not be empty")

			executorTemplate, exists := c.templates["system-container-impl"]
			assert.True(t, exists, "Template should exist with the returned name")
			assert.NotNil(t, executorTemplate, "Executor template should not be nil")

		})
	}

}

func TestContainerDriverTemplate_UsesRequestContext(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	c := newCompilerWithCustomTokenAudience("custom.pipelines.example.org")
	name, err := c.addContainerDriverTemplate()
	require.NoError(t, err)
	require.Equal(t, "system-container-driver", name)
	args := requireDriverPluginArgs(t, c.templates[name])
	assert.Equal(t, "CONTAINER", args["type"])
	assert.Equal(t, "{{workflow.namespace}}", args["namespace"])
	assert.Equal(t, inputValue(paramParentDagTaskID), args["parent_task_id"])
	assert.Equal(t, inputValue(paramKubernetesConfig), args["kubernetes_config"])
}

func TestAddContainerExecutorTemplate_IncludesDebugMetadata(t *testing.T) {
	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
	}

	name := c.addContainerExecutorTemplate(
		&pipelinespec.PipelineTaskSpec{ComponentRef: &pipelinespec.ComponentRef{Name: "comp-test-ref"}},
		&kubernetesplatform.KubernetesExecutorConfig{},
	)
	require.Equal(t, "system-container-executor", name)

	tmpl, exists := c.templates["system-container-impl"]
	require.True(t, exists, "system-container-impl template should exist")
	assert.Equal(t, "container-executor", tmpl.Metadata.Labels[systemPodRoleLabelKey])
	assert.Equal(t, "system-container-impl", tmpl.Metadata.Annotations[systemTemplateNameAnnotationKey])
}

func TestAddContainerExecutorTemplate_MountsProjectedTokenInUserContainer(t *testing.T) {
	const customAudience = "custom.pipelines.example.org"
	c := &workflowCompiler{
		templates:           make(map[string]*wfapi.Template),
		tokenReviewAudience: customAudience,
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
	}

	c.addContainerExecutorTemplate(
		&pipelinespec.PipelineTaskSpec{ComponentRef: &pipelinespec.ComponentRef{Name: "comp-test-ref"}},
		&kubernetesplatform.KubernetesExecutorConfig{},
	)

	tmpl := c.templates["system-container-impl"]
	require.NotNil(t, tmpl)
	require.NotNil(t, tmpl.Container)
	require.Len(t, tmpl.InitContainers, 1)

	foundUserTokenMount := false
	for _, volumeMount := range tmpl.Container.VolumeMounts {
		if volumeMount.Name == kfpTokenVolumeName && volumeMount.MountPath == kfpTokenMountPath {
			foundUserTokenMount = true
			break
		}
	}
	assert.True(t, foundUserTokenMount, "user container should mount the projected KFP token volume directly")

	expectedAudience := customAudience + backendcommon.TokenAudienceRunPrefix + runID()
	assertProjectedTokenAudience(t, tmpl, expectedAudience)

	foundLauncherConfigMount := false
	for _, volumeMount := range tmpl.Container.VolumeMounts {
		if volumeMount.Name == launcherConfigVolumeName && volumeMount.MountPath == config.LauncherConfigMountPath {
			foundLauncherConfigMount = true
			break
		}
	}
	assert.True(t, foundLauncherConfigMount, "user container should optionally mount kfp-launcher config")

	for _, env := range tmpl.Container.Env {
		assert.NotEqual(t, "KFP_TOKEN_PATH", env.Name, "user container should not rely on a staged token path")
	}
}

func TestProjectedTokenAudience_UsesCustomAudienceAcrossTemplates(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	const customAudience = "custom.pipelines.example.org"
	expectedAudience := customAudience + backendcommon.TokenAudienceRunPrefix + runID()

	t.Run("importer", func(t *testing.T) {
		c := newCompilerWithCustomTokenAudience(customAudience)
		name := c.addImporterTemplate(false)
		assertProjectedTokenAudience(t, c.templates[name], expectedAudience)
	})
	t.Run("container-executor", func(t *testing.T) {
		c := newCompilerWithCustomTokenAudience(customAudience)
		c.addContainerExecutorTemplate(
			&pipelinespec.PipelineTaskSpec{ComponentRef: &pipelinespec.ComponentRef{Name: "comp-test-ref"}},
			&kubernetesplatform.KubernetesExecutorConfig{},
		)
		assertProjectedTokenAudience(t, c.templates["system-container-impl"], expectedAudience)
	})
}

func newCompilerWithCustomTokenAudience(audience string) *workflowCompiler {
	return &workflowCompiler{
		templates:           make(map[string]*wfapi.Template),
		tokenReviewAudience: audience,
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
		spec: &pipelinespec.PipelineSpec{
			PipelineInfo: &pipelinespec.PipelineInfo{Name: "test-pipeline"},
		},
		job: &pipelinespec.PipelineJob{DisplayName: "test-pipeline-run"},
	}
}

func assertProjectedTokenAudience(t *testing.T, tmpl *wfapi.Template, expectedAudience string) {
	t.Helper()
	require.NotNil(t, tmpl)
	foundRunScopedAudience := false
	for _, volume := range tmpl.Volumes {
		if volume.Name != kfpTokenVolumeName || volume.Projected == nil {
			continue
		}
		for _, source := range volume.Projected.Sources {
			if source.ServiceAccountToken == nil {
				continue
			}
			assert.Equal(t, expectedAudience, source.ServiceAccountToken.Audience)
			foundRunScopedAudience = true
		}
	}
	assert.True(t, foundRunScopedAudience, "projected token should use a run-scoped custom audience")
}

func TestAddContainerExecutorTemplate_DefaultsIterationIndex(t *testing.T) {
	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
	}

	name := c.addContainerExecutorTemplate(
		&pipelinespec.PipelineTaskSpec{ComponentRef: &pipelinespec.ComponentRef{Name: "comp-test-ref"}},
		&kubernetesplatform.KubernetesExecutorConfig{},
	)
	require.Equal(t, "system-container-executor", name)

	tmpl, exists := c.templates[name]
	require.True(t, exists, "system-container-executor template should exist")

	var iterationIndex *wfapi.Parameter
	for i := range tmpl.Inputs.Parameters {
		if tmpl.Inputs.Parameters[i].Name == paramIterationIndex {
			iterationIndex = &tmpl.Inputs.Parameters[i]
			break
		}
	}

	require.NotNil(t, iterationIndex, "system-container-executor must accept iteration-index")
	require.NotNil(t, iterationIndex.Default, "iteration-index should default for non-loop callers")
	assert.Equal(t, "-1", iterationIndex.Default.String())
}

func TestAddContainerExecutorTemplate_PropagatesGRPCBackoffEnv(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set(backendcommon.MLPipelineGRPCMinConnectTimeout, "30s")

	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
	}

	c.addContainerExecutorTemplate(
		&pipelinespec.PipelineTaskSpec{ComponentRef: &pipelinespec.ComponentRef{Name: "comp-test-ref"}},
		&kubernetesplatform.KubernetesExecutorConfig{},
	)

	tmpl := c.templates["system-container-impl"]
	require.NotNil(t, tmpl)
	require.NotNil(t, tmpl.Container)

	found := false
	for _, env := range tmpl.Container.Env {
		if env.Name == apiclient.KFPAPIGRPCMinConnectTimeoutEnvVar && env.Value == "30s" {
			found = true
			break
		}
	}
	assert.True(t, found, "expected container executor to include configured gRPC backoff env")
}

func TestContainerDriverTemplate_OmitsPipelineJobTimeArgs(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
		spec: &pipelinespec.PipelineSpec{
			PipelineInfo: &pipelinespec.PipelineInfo{Name: "test-pipeline"},
		},
		job: &pipelinespec.PipelineJob{},
	}

	name, err := c.addContainerDriverTemplate()
	require.NoError(t, err)
	tmpl, exists := c.templates[name]
	require.True(t, exists, "system-container-driver template should exist")
	args := requireDriverPluginArgs(t, tmpl)
	assert.NotContains(t, args, "pipeline_job_create_time_utc")
	assert.NotContains(t, args, "pipeline_job_schedule_time_epoch_seconds")
}

func TestCompileReusesPodMetadata(t *testing.T) {
	job, platform := sharedExecutorJob(t)
	// Repeating this annotation on every call would add over 4 MiB to the workflow.
	description := strings.Repeat("x", 128<<10)
	config, err := structpb.NewStruct(map[string]any{
		"podMetadata": map[string]any{
			"annotations": map[string]any{"description": description},
			"labels":      map[string]any{"team": "first"},
		},
	})
	require.NoError(t, err)
	platform.DeploymentSpec.Executors["worker"] = config
	calls := job.PipelineSpec.Fields["root"].GetStructValue().Fields["dag"].GetStructValue().Fields["tasks"].GetStructValue().Fields
	for i := range 32 {
		calls["copy-"+strconv.Itoa(i)] = calls["a"]
	}
	wf, err := Compile(job, platform, nil)
	require.NoError(t, err)
	require.NoError(t, util.NewWorkflow(wf).Validate(false, false))
	raw, err := json.Marshal(wf)
	require.NoError(t, err)
	// The shared Kubernetes specification, original call and shared wrapper
	// are the only places that need the annotation.
	require.LessOrEqual(t, bytes.Count(raw, []byte(description)), 3)
	root := wf.GetTemplateByName("root")
	require.NotNil(t, root)
	found := 0
	for _, call := range root.DAG.Tasks {
		if !strings.HasPrefix(call.Name, "copy-") || strings.HasSuffix(call.Name, "-driver") {
			continue
		}
		found++
		p := call.Arguments.GetParameterByName(paramPodAnnotationVal)
		if p == nil {
			wrapper := wf.GetTemplateByName(call.Template)
			require.NotNil(t, wrapper)
			p = wrapper.DAG.Tasks[0].Arguments.GetParameterByName(paramPodAnnotationVal)
		}
		require.NotNil(t, p)
		require.True(t, p.Value.String() == description)
	}
	require.Equal(t, 32, found)
}

func TestSharedPodMetadataKeepsCallerScopeAndRetries(t *testing.T) {
	metadata := &kubernetesplatform.PodMetadata{
		Annotations: map[string]string{"attempt": "{{inputs.parameters.attempt}}"},
		Labels:      map[string]string{"team": "ml"},
	}
	c := &workflowCompiler{wf: &wfapi.Workflow{}, templates: make(map[string]*wfapi.Template),
		spec:              &pipelinespec.PipelineSpec{Components: map[string]*pipelinespec.ComponentSpec{"worker": {}}},
		kubernetesConfigs: map[string]*kubernetesplatform.KubernetesExecutorConfig{"worker": {PodMetadata: metadata}},
	}
	task := &pipelinespec.PipelineTaskSpec{ComponentRef: &pipelinespec.ComponentRef{Name: "worker"}}
	for _, retries := range []int32{0, 0, 2, 3, 4} {
		if retries > 0 {
			task.RetryPolicy = &pipelinespec.PipelineTaskSpec_RetryPolicy{MaxRetryCount: retries}
		}
		call, err := c.containerExecutorTask("task", containerExecutorInputs{}, task)
		require.NoError(t, err)
		ref := call.Arguments.GetParameterByName(paramPodAnnotationVal)
		require.NotNil(t, ref)
		require.Equal(t, "{{inputs.parameters.attempt}}", ref.Value.String())
		wrapper := c.templates[call.Template]
		require.NotNil(t, wrapper)
		inner := wrapper.DAG.Tasks[0]
		require.Equal(t, inputParameter(paramPodAnnotationVal), inner.Arguments.GetParameterByName(paramPodAnnotationVal).Value.String())
		if retries > 0 {
			require.NotNil(t, wrapper.RetryStrategy)
			require.Equal(t, strconv.Itoa(int(retries)), call.Arguments.GetParameterByName(paramRetryMaxCount).Value.String())
		} else {
			require.Nil(t, wrapper.RetryStrategy)
		}
	}
}

func TestExtendPodMetadataUpdatesExistingMaps(t *testing.T) {
	labels := map[string]string{inputParameter(paramPodLabelKey + "-2"): "admin-label"}
	annotations := map[string]string{inputParameter(paramPodAnnotationKey + "-1"): "admin-annotation"}
	metadata := &wfapi.Metadata{Labels: labels, Annotations: annotations}
	extendPodMetadata(metadata, &kubernetesplatform.KubernetesExecutorConfig{
		PodMetadata: &kubernetesplatform.PodMetadata{
			Labels:      map[string]string{"team": "ml", "name": "test"},
			Annotations: map[string]string{"priority": "normal", "owner": "ml"},
		},
	})
	assert.Equal(t, inputParameter(paramPodLabelVal+"-1"), labels[inputParameter(paramPodLabelKey+"-1")])
	assert.Equal(t, "admin-label", metadata.Labels[inputParameter(paramPodLabelKey+"-2")])
	assert.Equal(t, "admin-annotation", metadata.Annotations[inputParameter(paramPodAnnotationKey+"-1")])
	assert.Equal(t, inputParameter(paramPodAnnotationVal+"-2"), annotations[inputParameter(paramPodAnnotationKey+"-2")])
}

func Test_extendPodMetadata(t *testing.T) {
	tests := []struct {
		name                     string
		podMetadata              *wfapi.Metadata
		kubernetesExecutorConfig *kubernetesplatform.KubernetesExecutorConfig
		expected                 *wfapi.Metadata
	}{
		{
			"Valid - add pod labels and annotations",
			&wfapi.Metadata{},
			&kubernetesplatform.KubernetesExecutorConfig{
				PodMetadata: &kubernetesplatform.PodMetadata{
					Annotations: map[string]string{
						"run_id": "123456",
					},
					Labels: map[string]string{
						"kubeflow.com/kfp": "pipeline-node",
					},
				},
			},
			&wfapi.Metadata{
				Annotations: map[string]string{
					"{{inputs.parameters.pod-metadata-annotation-key}}": "{{inputs.parameters.pod-metadata-annotation-val}}",
				},
				Labels: map[string]string{
					"{{inputs.parameters.pod-metadata-label-key}}": "{{inputs.parameters.pod-metadata-label-val}}",
				},
			},
		},
		{
			"Valid - try overwrite default pod labels and annotations",
			&wfapi.Metadata{
				Annotations: map[string]string{
					"run_id": "654321",
				},
				Labels: map[string]string{
					"kubeflow.com/kfp": "default-node",
				},
			},
			&kubernetesplatform.KubernetesExecutorConfig{
				PodMetadata: &kubernetesplatform.PodMetadata{
					Annotations: map[string]string{
						"run_id": "123456",
					},
					Labels: map[string]string{
						"kubeflow.com/kfp": "pipeline-node",
					},
				},
			},
			&wfapi.Metadata{
				Annotations: map[string]string{
					"{{inputs.parameters.pod-metadata-annotation-key}}": "{{inputs.parameters.pod-metadata-annotation-val}}",
					"run_id": "654321",
				},
				Labels: map[string]string{
					"{{inputs.parameters.pod-metadata-label-key}}": "{{inputs.parameters.pod-metadata-label-val}}",
					"kubeflow.com/kfp": "default-node",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extendPodMetadata(tt.podMetadata, tt.kubernetesExecutorConfig)
			assert.Equal(t, tt.expected, tt.podMetadata)
		})
	}
}

func TestAddContainerExecutorTemplate_PropagatesRuntimeRPCRetryEnv(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set(backendcommon.KFPRuntimeRPCTotalTimeout, "20s")
	viper.Set(backendcommon.KFPRuntimeRPCMaxAttempts, "5")
	viper.Set(backendcommon.KFPRuntimeRPCWriteTimeout, "45s")

	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
	}

	c.addContainerExecutorTemplate(
		&pipelinespec.PipelineTaskSpec{ComponentRef: &pipelinespec.ComponentRef{Name: "comp-test-ref"}},
		&kubernetesplatform.KubernetesExecutorConfig{},
	)

	tmpl := c.templates["system-container-impl"]
	require.NotNil(t, tmpl)
	require.NotNil(t, tmpl.Container)

	got := map[string]string{}
	for _, env := range tmpl.Container.Env {
		got[env.Name] = env.Value
	}
	assert.Equal(t, "20s", got[apiclient.KFPRuntimeRPCTotalTimeoutEnvVar])
	assert.Equal(t, "5", got[apiclient.KFPRuntimeRPCMaxAttemptsEnvVar])
	assert.Equal(t, "45s", got[apiclient.KFPRuntimeRPCWriteTimeoutEnvVar])
	assert.NotContains(t, got, apiclient.KFPRuntimeRPCAttemptTimeoutEnvVar, "unset settings must keep launcher defaults")
}

func TestRuntimeRPCRetryEnvVars_UnsetAndPluginSeparation(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)

	assert.Empty(t, runtimeRPCRetryEnvVars())

	viper.Set(backendcommon.KFPRuntimeRPCInitialBackoff, "50ms")
	assert.Equal(t, []k8score.EnvVar{
		{Name: apiclient.KFPRuntimeRPCInitialBackoffEnvVar, Value: "50ms"},
	}, runtimeRPCRetryEnvVars())

	// The driver plugin arguments have a fixed schema, so the retry settings
	// must never be added to the shared API client env list.
	for _, env := range mlPipelineAPIClientEnvVars() {
		assert.NotContains(t, env.Name, "KFP_RUNTIME_RPC_")
	}
}
