// Copyright 2025 The Kubeflow Authors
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
	"testing"

	wfapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/kubeflow/pipelines/kubernetes_platform/go/kubernetesplatform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func sharedExecutorJob(t *testing.T) (*pipelinespec.PipelineJob, *pipelinespec.SinglePlatformSpec) {
	t.Helper()
	proxy.InitializeConfigWithEmptyForTests()
	job := &pipelinespec.PipelineJob{PipelineSpec: &structpb.Struct{}}
	require.NoError(t, protojson.Unmarshal([]byte(`{
        "pipelineInfo": {"name": "shared-executors"},
        "components": {
            "comp-a": {"executorLabel": "worker"},
            "comp-b": {"executorLabel": "worker"},
            "comp-c": {"executorLabel": "import"},
            "comp-d": {"executorLabel": "import"},
            "comp-e": {"executorLabel": "other"}
        },
        "deploymentSpec": {"executors": {
            "worker": {"container": {"image": "busybox"}},
            "import": {"importer": {"reimport": true}},
            "other": {"container": {"image": "busybox"}}
        }},
        "root": {"dag": {"tasks": {
            "a": {"componentRef": {"name": "comp-a"}},
            "b": {"componentRef": {"name": "comp-b"}},
            "c": {"componentRef": {"name": "comp-c"}},
            "d": {"componentRef": {"name": "comp-d"}},
            "e": {"componentRef": {"name": "comp-e"}}
        }}}
    }`), job.PipelineSpec))
	platform := &pipelinespec.SinglePlatformSpec{}
	require.NoError(t, protojson.Unmarshal([]byte(`{"deploymentSpec":{"executors":{
        "worker": {"podMetadata":{"labels":{"team":"first"}}},
        "other": {"podMetadata":{"labels":{"team":"second"}}}
    }}}`), platform))
	return job, platform
}

func TestCompileSharedExecutorArguments(t *testing.T) {
	job, platform := sharedExecutorJob(t)
	wf, err := Compile(job, platform, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"kubernetes-comp-a", "implementations-comp-c", "kubernetes-comp-e"},
		parameterNames(wf.Spec.Arguments.Parameters))

	root := wf.GetTemplateByName("root")
	require.NotNil(t, root)
	require.NotNil(t, root.DAG)
	tasks := map[string]wfapi.DAGTask{}
	for _, task := range root.DAG.Tasks {
		tasks[task.Name] = task
	}
	for _, tc := range []struct{ task, parameter, want string }{
		{"a-driver", paramKubernetesConfig, workflowParameter("kubernetes-comp-a")},
		{"b-driver", paramKubernetesConfig, workflowParameter("kubernetes-comp-a")},
		{"a", paramPodLabelVal, "first"},
		{"b", paramPodLabelVal, "first"},
		{"c", paramImporter, workflowParameter("implementations-comp-c")},
		{"d", paramImporter, workflowParameter("implementations-comp-c")},
		{"e-driver", paramKubernetesConfig, workflowParameter("kubernetes-comp-e")},
		{"e", paramPodLabelVal, "second"},
	} {
		call := tasks[tc.task]
		p := call.Arguments.GetParameterByName(tc.parameter)
		if p == nil && tc.parameter == paramPodLabelVal {
			wrapper := wf.GetTemplateByName(call.Template)
			require.NotNil(t, wrapper)
			p = wrapper.DAG.Tasks[0].Arguments.GetParameterByName(tc.parameter)
		}
		require.NotNil(t, p, "%s.%s", tc.task, tc.parameter)
		require.NotNil(t, p.Value)
		assert.Equal(t, tc.want, p.Value.String(), "%s.%s", tc.task, tc.parameter)
	}
}

func TestExecutorArgumentsRetainExistingParameters(t *testing.T) {
	c := &workflowCompiler{wf: &wfapi.Workflow{}}
	c.wf.Spec.Arguments.Parameters = []wfapi.Parameter{
		{Name: "implementations-import", Value: wfapi.AnyStringPtr("existing")},
	}
	require.NoError(t, c.Importer("import", nil, &pipelinespec.PipelineDeploymentConfig_ImporterSpec{}))
	require.Len(t, c.wf.Spec.Arguments.Parameters, 1)
	assert.Equal(t, "existing", c.wf.Spec.Arguments.Parameters[0].Value.String())
	placeholder, err := c.useComponentImpl("import")
	require.NoError(t, err)
	assert.Equal(t, workflowParameter("implementations-import"), placeholder)
	_, err = c.useComponentImpl("missing")
	require.ErrorContains(t, err, "failed to find workflow parameter")
}

func TestApplyWorkflowSpecPatch(t *testing.T) {
	tests := []struct {
		name         string
		patchJSON    string
		expectError  bool
		validateFunc func(t *testing.T, wf *wfapi.Workflow)
	}{
		{
			name:        "empty patch should skip patching",
			patchJSON:   "{}",
			expectError: false,
			validateFunc: func(t *testing.T, wf *wfapi.Workflow) {
				// Should remain unchanged
				assert.Equal(t, "original-sa", wf.Spec.ServiceAccountName)
			},
		},
		{
			name:        "empty string should skip patching",
			patchJSON:   "",
			expectError: false,
			validateFunc: func(t *testing.T, wf *wfapi.Workflow) {
				// Should remain unchanged
				assert.Equal(t, "original-sa", wf.Spec.ServiceAccountName)
			},
		},
		{
			name:        "patch service account name",
			patchJSON:   `{"serviceAccountName": "custom-sa"}`,
			expectError: false,
			validateFunc: func(t *testing.T, wf *wfapi.Workflow) {
				assert.Equal(t, "custom-sa", wf.Spec.ServiceAccountName)
			},
		},
		{
			name:        "patch node selector",
			patchJSON:   `{"nodeSelector": {"node-type": "gpu", "zone": "us-west1"}}`,
			expectError: false,
			validateFunc: func(t *testing.T, wf *wfapi.Workflow) {
				assert.Equal(t, "gpu", wf.Spec.NodeSelector["node-type"])
				assert.Equal(t, "us-west1", wf.Spec.NodeSelector["zone"])
			},
		},
		{
			name: "patch multiple fields",
			patchJSON: `{
				"serviceAccountName": "gpu-runner",
				"nodeSelector": {"accelerator": "nvidia-tesla-k80"},
				"tolerations": [
					{"key": "nvidia.com/gpu", "operator": "Exists", "effect": "NoSchedule"}
				]
			}`,
			expectError: false,
			validateFunc: func(t *testing.T, wf *wfapi.Workflow) {
				assert.Equal(t, "gpu-runner", wf.Spec.ServiceAccountName)
				assert.Equal(t, "nvidia-tesla-k80", wf.Spec.NodeSelector["accelerator"])
				assert.Len(t, wf.Spec.Tolerations, 1)
				assert.Equal(t, "nvidia.com/gpu", wf.Spec.Tolerations[0].Key)
				assert.Equal(t, corev1.TolerationOperator("Exists"), wf.Spec.Tolerations[0].Operator)
				assert.Equal(t, corev1.TaintEffectNoSchedule, wf.Spec.Tolerations[0].Effect)
			},
		},
		{
			name: "patch pod metadata",
			patchJSON: `{
				"podMetadata": {
					"labels": {"env": "prod", "team": "ml"},
					"annotations": {"monitoring": "enabled"}
				}
			}`,
			expectError: false,
			validateFunc: func(t *testing.T, wf *wfapi.Workflow) {
				assert.NotNil(t, wf.Spec.PodMetadata)
				assert.Equal(t, "prod", wf.Spec.PodMetadata.Labels["env"])
				assert.Equal(t, "ml", wf.Spec.PodMetadata.Labels["team"])
				assert.Equal(t, "enabled", wf.Spec.PodMetadata.Annotations["monitoring"])
			},
		},
		{
			name: "merge with existing pod metadata",
			patchJSON: `{
				"podMetadata": {
					"labels": {"new-label": "new-value"}
				}
			}`,
			expectError: false,
			validateFunc: func(t *testing.T, wf *wfapi.Workflow) {
				assert.NotNil(t, wf.Spec.PodMetadata)
				// Should merge with existing labels
				assert.Equal(t, "existing-value", wf.Spec.PodMetadata.Labels["existing-label"])
				assert.Equal(t, "new-value", wf.Spec.PodMetadata.Labels["new-label"])
			},
		},
		{
			name:        "invalid JSON should return error",
			patchJSON:   `{"invalid": json}`,
			expectError: true,
			validateFunc: func(t *testing.T, wf *wfapi.Workflow) {
				// Should remain unchanged
				assert.Equal(t, "original-sa", wf.Spec.ServiceAccountName)
			},
		},
		{
			name:        "malformed JSON should return error",
			patchJSON:   `{incomplete`,
			expectError: true,
			validateFunc: func(t *testing.T, wf *wfapi.Workflow) {
				// Should remain unchanged
				assert.Equal(t, "original-sa", wf.Spec.ServiceAccountName)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a test workflow with some initial values
			wf := &wfapi.Workflow{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-workflow",
				},
				Spec: wfapi.WorkflowSpec{
					ServiceAccountName: "original-sa",
					PodMetadata: &wfapi.Metadata{
						Labels: map[string]string{
							"existing-label": "existing-value",
						},
					},
				},
			}

			// Create a workflow compiler with the test workflow
			compiler := &workflowCompiler{
				wf: wf,
			}

			// Apply the patch
			err := compiler.ApplyWorkflowSpecPatch(tt.patchJSON)

			// Check error expectation
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			// Run validation function
			if tt.validateFunc != nil {
				tt.validateFunc(t, wf)
			}
		})
	}
}

func TestApplyWorkflowSpecPatch_NilWorkflow(t *testing.T) {
	compiler := &workflowCompiler{
		wf: nil,
	}

	err := compiler.ApplyWorkflowSpecPatch(`{"serviceAccountName": "test"}`)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "workflow is nil")
}

func TestApplyWorkflowSpecPatch_ComplexPatch(t *testing.T) {
	// Test a more complex patch with various field types
	wf := &wfapi.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name: "complex-test-workflow",
		},
		Spec: wfapi.WorkflowSpec{
			ServiceAccountName: "default",
		},
	}

	compiler := &workflowCompiler{
		wf: wf,
	}
	// Match the actual compiler behavior: only SeccompProfile at workflow level
	wf.Spec.SecurityContext = &corev1.PodSecurityContext{
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
	}

	complexPatch := `{
		"serviceAccountName": "complex-sa",
		"activeDeadlineSeconds": 3600,
		"parallelism": 5,
		"nodeSelector": {
			"kubernetes.io/arch": "amd64",
			"node-pool": "compute"
		},
		"tolerations": [
			{
				"key": "dedicated",
				"operator": "Equal",
				"value": "ml-workload",
				"effect": "NoSchedule"
			}
		],
		"securityContext": {
			"runAsUser": 1000,
			"runAsGroup": 1000,
			"fsGroup": 1000
		},
		"hostNetwork": false,
		"dnsPolicy": "ClusterFirst"
	}`

	err := compiler.ApplyWorkflowSpecPatch(complexPatch)
	assert.NoError(t, err)

	// Validate all patched fields
	assert.Equal(t, "complex-sa", wf.Spec.ServiceAccountName)
	assert.Equal(t, int64(3600), *wf.Spec.ActiveDeadlineSeconds)
	assert.Equal(t, int64(5), *wf.Spec.Parallelism)
	assert.Equal(t, "amd64", wf.Spec.NodeSelector["kubernetes.io/arch"])
	assert.Equal(t, "compute", wf.Spec.NodeSelector["node-pool"])
	assert.Len(t, wf.Spec.Tolerations, 1)
	assert.Equal(t, "dedicated", wf.Spec.Tolerations[0].Key)
	assert.Equal(t, corev1.TolerationOperator("Equal"), wf.Spec.Tolerations[0].Operator)
	assert.Equal(t, "ml-workload", wf.Spec.Tolerations[0].Value)
	assert.Equal(t, corev1.TaintEffectNoSchedule, wf.Spec.Tolerations[0].Effect)
	assert.NotNil(t, wf.Spec.SecurityContext)
	assert.Equal(t, int64(1000), *wf.Spec.SecurityContext.RunAsUser)
	assert.Equal(t, int64(1000), *wf.Spec.SecurityContext.RunAsGroup)
	assert.Equal(t, int64(1000), *wf.Spec.SecurityContext.FSGroup)
	assert.NotNil(t, wf.Spec.SecurityContext.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, wf.Spec.SecurityContext.SeccompProfile.Type)
	assert.Equal(t, false, *wf.Spec.HostNetwork)
	assert.Equal(t, corev1.DNSClusterFirst, *wf.Spec.DNSPolicy)
}

func kubernetesExecutorConfigToStruct(t *testing.T, config *kubernetesplatform.KubernetesExecutorConfig) *structpb.Struct {
	t.Helper()
	jsonBytes, err := protojson.Marshal(config)
	require.NoError(t, err)
	s := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(jsonBytes, s))
	return s
}

func TestKubernetesExecutorConfigRoundTrip(t *testing.T) {
	original := &kubernetesplatform.KubernetesExecutorConfig{
		SecurityContext: &kubernetesplatform.SecurityContext{
			RunAsUser:  int64Ptr(1000),
			RunAsGroup: int64Ptr(2000),
		},
	}

	s := kubernetesExecutorConfigToStruct(t, original)
	result, err := unmarshalKubernetesExecutorConfig("comp-test", s)

	require.NoError(t, err)
	assert.Equal(t, int64(1000), *result.GetSecurityContext().RunAsUser)
	assert.Equal(t, int64(2000), *result.GetSecurityContext().RunAsGroup)
}

func TestAddKubernetesSpec_RejectsRootRunAsUser(t *testing.T) {
	tests := []struct {
		name                string
		componentName       string
		defaultRunAsUser    *int64
		defaultRunAsNonRoot *bool
		config              *kubernetesplatform.KubernetesExecutorConfig
		expectError         bool
		errorContains       string
	}{
		{
			name:          "runAsUser=0 allowed without runAsNonRoot enforcement",
			componentName: "comp-train",
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser: int64Ptr(0),
				},
			},
			expectError: false,
		},
		{
			name:                "runAsUser=0 rejected with admin runAsNonRoot",
			componentName:       "comp-train",
			defaultRunAsNonRoot: new(true),
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser: int64Ptr(0),
				},
			},
			expectError:   true,
			errorContains: "runAsUser=0 (root) is not allowed",
		},
		{
			name:             "runAsUser=0 allowed when admin sets defaultRunAsUser",
			componentName:    "comp-train",
			defaultRunAsUser: int64Ptr(1000),
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser: int64Ptr(0),
				},
			},
			expectError: false,
		},
		{
			name:          "non-root runAsUser=1000 allowed",
			componentName: "comp-train",
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser: int64Ptr(1000),
				},
			},
			expectError: false,
		},
		{
			name:                "non-root allowed with admin runAsNonRoot",
			componentName:       "comp-train",
			defaultRunAsNonRoot: new(true),
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser: int64Ptr(1000),
				},
			},
			expectError: false,
		},
		{
			name:          "no security context",
			componentName: "comp-train",
			config:        &kubernetesplatform.KubernetesExecutorConfig{},
			expectError:   false,
		},
		{
			name:          "security context without runAsUser",
			componentName: "comp-train",
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsGroup: int64Ptr(1000),
				},
			},
			expectError: false,
		},
		{
			name:             "runAsUser=0 allowed when admin defaultRunAsUser is zero",
			componentName:    "comp-train",
			defaultRunAsUser: int64Ptr(0),
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser: int64Ptr(0),
				},
			},
			expectError: false,
		},
		{
			name:                "admin defaultRunAsNonRoot=false overrides component runAsNonRoot=true",
			componentName:       "comp-train",
			defaultRunAsNonRoot: new(false),
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser:    int64Ptr(0),
					RunAsNonRoot: new(true),
				},
			},
			expectError: false,
		},
		{
			name:                "runAsUser=0 allowed when admin defaultRunAsNonRoot is false",
			componentName:       "comp-train",
			defaultRunAsNonRoot: new(false),
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser: int64Ptr(0),
				},
			},
			expectError: false,
		},
		{
			name:          "nil kubernetes spec",
			componentName: "comp-train",
			config:        nil,
			expectError:   false,
		},
		{
			name:                "error includes component name",
			componentName:       "my-custom-component",
			defaultRunAsNonRoot: new(true),
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser: int64Ptr(0),
				},
			},
			expectError:   true,
			errorContains: "my-custom-component",
		},
		{
			name:          "runAsUser=0 rejected with component runAsNonRoot=true",
			componentName: "comp-train",
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser:    int64Ptr(0),
					RunAsNonRoot: new(true),
				},
			},
			expectError:   true,
			errorContains: "runAsUser=0 (root) is not allowed",
		},
		{
			name:          "runAsUser=0 allowed with component runAsNonRoot=false",
			componentName: "comp-train",
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser:    int64Ptr(0),
					RunAsNonRoot: new(false),
				},
			},
			expectError: false,
		},
		{
			name:             "component runAsNonRoot=true overridden by admin defaultRunAsUser",
			componentName:    "comp-train",
			defaultRunAsUser: int64Ptr(1000),
			config: &kubernetesplatform.KubernetesExecutorConfig{
				SecurityContext: &kubernetesplatform.SecurityContext{
					RunAsUser:    int64Ptr(0),
					RunAsNonRoot: new(true),
				},
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compiler := &workflowCompiler{
				wf: &wfapi.Workflow{
					Spec: wfapi.WorkflowSpec{
						Arguments: wfapi.Arguments{
							Parameters: []wfapi.Parameter{},
						},
					},
				},
				kubernetesConfigs:   make(map[string]*kubernetesplatform.KubernetesExecutorConfig),
				defaultRunAsUser:    tt.defaultRunAsUser,
				defaultRunAsNonRoot: tt.defaultRunAsNonRoot,
			}

			var kubernetesSpec *structpb.Struct
			if tt.config != nil {
				kubernetesSpec = kubernetesExecutorConfigToStruct(t, tt.config)
			}
			err := compiler.AddKubernetesSpec(tt.componentName, kubernetesSpec)

			if tt.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorContains)
				assert.Empty(t, compiler.kubernetesConfigs, "rejected config must not be cached")
			} else {
				require.NoError(t, err)
				assert.NotNil(t, compiler.kubernetesConfigs[tt.componentName])
			}
		})
	}
}

func TestPodMetadataReservesEnclosingDAGName(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	job := &pipelinespec.PipelineJob{PipelineSpec: &structpb.Struct{}}
	// The enclosing DAG is registered only after its two children.
	require.NoError(t, protojson.Unmarshal([]byte(`{
        "pipelineInfo": {"name": "reserved-dag"},
        "components": {
            "system-pod-metadata-3": {"dag": {"tasks": {
                "first": {"componentRef": {"name": "worker"}},
                "second": {"componentRef": {"name": "worker"}}
            }}},
            "worker": {"executorLabel": "worker"}
        },
        "deploymentSpec": {"executors": {
            "worker": {"container": {"image": "busybox"}}
        }},
        "root": {"dag": {"tasks": {
            "group": {"componentRef": {"name": "system-pod-metadata-3"}}
        }}}
    }`), job.PipelineSpec))
	platform := &pipelinespec.SinglePlatformSpec{}
	require.NoError(t, protojson.Unmarshal([]byte(`{"deploymentSpec":{"executors":{
        "worker": {"podMetadata":{"labels":{"team":"example"}}}
    }}}`), platform))
	wf, err := Compile(job, platform, nil)
	require.NoError(t, err)
	group := wf.GetTemplateByName("system-pod-metadata-3")
	require.NotNil(t, group)
	require.NotNil(t, group.DAG)
	require.Len(t, group.DAG.Tasks, 4)
}
