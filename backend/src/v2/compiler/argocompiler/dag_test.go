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
	"strings"
	"testing"

	wfapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddImplicitDependenciesForInputLists(t *testing.T) {
	dag := &pipelinespec.DagSpec{
		Tasks: map[string]*pipelinespec.PipelineTaskSpec{
			"parameter-producer": {},
			"artifact-producer":  {},
			"consumer": {
				Inputs: &pipelinespec.TaskInputsSpec{
					Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
						"parameters": {
							Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterList{
								ParameterList: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListSpec{
									Items: []*pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec{
										{
											Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_TaskOutputParameter{
												TaskOutputParameter: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskOutputParameterSpec{
													ProducerTask: "parameter-producer",
												},
											},
										},
									},
								},
							},
						},
					},
					Artifacts: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
						"artifacts": {
							Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
								ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{
									Items: []*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
										{
											Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact{
												TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
													ProducerTask: "artifact-producer",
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
		},
	}

	err := addImplicitDependencies(dag)

	require.NoError(t, err)
	assert.Equal(t, []string{"artifact-producer", "parameter-producer"}, dag.GetTasks()["consumer"].GetDependentTasks())
}

func TestDAGTaskDependencies(t *testing.T) {
	dag := &pipelinespec.DagSpec{Tasks: map[string]*pipelinespec.PipelineTaskSpec{
		"build":    {},
		"test":     {},
		"consumer": {DependentTasks: []string{"test", "build", "test", "build"}},
	}}
	require.NoError(t, addImplicitDependencies(dag))
	assert.Equal(t, []string{"build", "test"}, dag.Tasks["consumer"].DependentTasks)

	dag.Tasks["consumer"].DependentTasks = []string{"missing"}
	require.ErrorContains(t, addImplicitDependencies(dag), "unknown producer task")
}

func TestDagDriverTask_WithTaskName(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()

	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
		spec: &pipelinespec.PipelineSpec{
			PipelineInfo: &pipelinespec.PipelineInfo{
				Name: "test-pipeline",
			},
		},
		job: &pipelinespec.PipelineJob{
			DisplayName: "test-pipeline-run",
		},
	}

	tests := []struct {
		name         string
		inputs       dagDriverInputs
		expectedTask string
		checkParam   bool
	}{
		{
			name: "With custom taskName",
			inputs: dagDriverInputs{
				parentTaskID: "parent-1",
				taskName:     "simple-loop",
			},
			expectedTask: "simple-loop",
			checkParam:   true,
		},
		{
			name: "Without taskName",
			inputs: dagDriverInputs{
				parentTaskID: "parent-1",
				taskName:     "",
			},
			expectedTask: "",
			checkParam:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driverTask, outputs, err := c.dagDriverTask("test-driver", tt.inputs)
			require.NoError(t, err)
			require.NotNil(t, driverTask)
			require.NotNil(t, outputs)

			if tt.checkParam {
				foundTaskName := false
				for _, param := range driverTask.Arguments.Parameters {
					if param.Name == paramTaskName {
						foundTaskName = true
						actualValue := ""
						if param.Value != nil {
							actualValue = param.Value.String()
						}

						assert.Equal(t, tt.expectedTask, actualValue, "task-name parameter should match provided taskName")
						break
					}
				}
				assert.True(t, foundTaskName, "task-name parameter should be present when taskName is provided")
			} else {
				for _, param := range driverTask.Arguments.Parameters {
					if param.Name == paramTaskName {
						t.Errorf("task-name parameter should not be present when taskName is empty")
					}
				}
			}
		})
	}
}

func TestDagDriverTask_TaskNameIncludedInArguments(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()

	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
		spec: &pipelinespec.PipelineSpec{
			PipelineInfo: &pipelinespec.PipelineInfo{
				Name: "test-pipeline",
			},
		},
		job: &pipelinespec.PipelineJob{
			DisplayName: "test-pipeline-run",
		},
	}

	inputs := dagDriverInputs{
		parentTaskID: "parent-dag-123",
		taskName:     "simple-loop",
	}

	driverTask, _, err := c.dagDriverTask("iteration-driver", inputs)
	require.NoError(t, err)
	require.NotNil(t, driverTask)

	paramMap := make(map[string]string)
	for _, param := range driverTask.Arguments.Parameters {
		if param.Value != nil {
			paramMap[param.Name] = param.Value.String()
		}
	}

	require.Contains(t, paramMap, paramTaskName, "Driver task must include task-name parameter")
	assert.Equal(t, "simple-loop", paramMap[paramTaskName], "task-name parameter should match provided taskName")
	assert.Equal(t, "parent-dag-123", paramMap[paramParentDagTaskID])
	assert.NotContains(t, paramMap, paramTask)
}

func TestAddDAGDriverTemplate_UsesNativeTaskOutputs(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()

	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
		spec: &pipelinespec.PipelineSpec{
			PipelineInfo: &pipelinespec.PipelineInfo{
				Name: "test-pipeline",
			},
		},
		job: &pipelinespec.PipelineJob{
			DisplayName: "test-pipeline-run",
		},
	}

	name, err := c.addDAGDriverTemplate()
	require.NoError(t, err)
	require.Equal(t, "system-dag-driver", name)

	tmpl, exists := c.templates[name]
	require.True(t, exists, "system-dag-driver template should exist")
	args := requireDriverPluginArgs(t, tmpl)
	assert.Equal(t, inputValue(paramDriverType), args["type"])
	assert.Equal(t, "{{workflow.namespace}}", args["namespace"])
	assert.Equal(t, inputValue(paramParentDagTaskID), args["parent_task_id"])
	assert.Equal(t, inputValue(paramRuntimeConfig), args["runtime_config"])
	require.Len(t, tmpl.Outputs.Parameters, 3)
	assert.Equal(t, "task-id", tmpl.Outputs.Parameters[0].Name)
	assert.Equal(t, "$.task-id", tmpl.Outputs.Parameters[0].ValueFrom.JSONPath)
	for _, output := range tmpl.Outputs.Parameters {
		assert.Empty(t, output.ValueFrom.Path)
	}

}

func TestPropagateIterationIndexToNestedDAGTemplates_DefaultsTemplateInput(t *testing.T) {
	c := &workflowCompiler{
		templates: map[string]*wfapi.Template{
			"nested-dag": {
				Name: "nested-dag",
				DAG:  &wfapi.DAGTemplate{},
			},
		},
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
	}

	require.NoError(t, c.propagateIterationIndexToNestedDAGTemplates("nested-dag", map[string]bool{}))
	template := c.templates["nested-dag"]
	require.Len(t, template.Inputs.Parameters, 1)
	require.Equal(t, paramIterationIndex, template.Inputs.Parameters[0].Name)
	require.NotNil(t, template.Inputs.Parameters[0].Default)
	assert.Equal(t, "-1", template.Inputs.Parameters[0].Default.String())
}

func TestPropagateIterationIndexToNestedDAGTemplates(t *testing.T) {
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
		job: &pipelinespec.PipelineJob{DisplayName: "test-pipeline-run"},
	}

	driverTemplate, err := c.addDAGDriverTemplate()
	require.NoError(t, err)
	containerDriverTemplate, err := c.addContainerDriverTemplate()
	require.NoError(t, err)

	inner := &wfapi.Template{
		Name: "comp-inner",
		Inputs: wfapi.Inputs{
			Parameters: []wfapi.Parameter{{Name: paramParentDagTaskID}},
		},
		DAG: &wfapi.DAGTemplate{
			Tasks: []wfapi.DAGTask{
				{
					Name:     "inner-driver",
					Template: driverTemplate,
					Arguments: wfapi.Arguments{Parameters: []wfapi.Parameter{
						{Name: paramParentDagTaskID, Value: wfapi.AnyStringPtr(inputParameter(paramParentDagTaskID))},
					}},
				},
				{
					Name:     "inner-container-driver",
					Template: containerDriverTemplate,
					Arguments: wfapi.Arguments{Parameters: []wfapi.Parameter{
						{Name: paramParentDagTaskID, Value: wfapi.AnyStringPtr(inputParameter(paramParentDagTaskID))},
					}},
				},
			},
		},
	}
	outer := &wfapi.Template{
		Name: "comp-outer",
		Inputs: wfapi.Inputs{
			Parameters: []wfapi.Parameter{{Name: paramParentDagTaskID}},
		},
		DAG: &wfapi.DAGTemplate{
			Tasks: []wfapi.DAGTask{
				{
					Name:     "nested",
					Template: "comp-inner",
					Arguments: wfapi.Arguments{Parameters: []wfapi.Parameter{
						{Name: paramParentDagTaskID, Value: wfapi.AnyStringPtr(inputParameter(paramParentDagTaskID))},
					}},
				},
			},
		},
	}
	c.templates[inner.Name] = inner
	c.templates[outer.Name] = outer
	c.wf.Spec.Templates = append(c.wf.Spec.Templates, *inner, *outer)

	require.NoError(t, c.propagateIterationIndexToNestedDAGTemplates("comp-outer", map[string]bool{}))

	require.Contains(t, parameterNames(c.templates["comp-outer"].Inputs.Parameters), paramIterationIndex)
	require.Contains(t, parameterNames(c.templates["comp-inner"].Inputs.Parameters), paramIterationIndex)
	require.Contains(t, parameterNames(c.templates["comp-outer"].DAG.Tasks[0].Arguments.Parameters), paramIterationIndex)
	require.Contains(t, parameterNames(c.templates["comp-inner"].DAG.Tasks[0].Arguments.Parameters), paramIterationIndex)
	require.Contains(t, parameterNames(c.templates["comp-inner"].DAG.Tasks[1].Arguments.Parameters), paramIterationIndex)
}

func parameterNames(parameters []wfapi.Parameter) []string {
	names := make([]string, 0, len(parameters))
	for _, parameter := range parameters {
		names = append(names, parameter.Name)
	}
	return names
}

func TestDAGDriverTemplate_OmitsPipelineJobTimeArgs(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()

	c := &workflowCompiler{
		templates: make(map[string]*wfapi.Template),
		wf: &wfapi.Workflow{
			Spec: wfapi.WorkflowSpec{
				Templates: []wfapi.Template{},
			},
		},
		spec: &pipelinespec.PipelineSpec{
			PipelineInfo: &pipelinespec.PipelineInfo{
				Name: "test-pipeline",
			},
		},
		job: &pipelinespec.PipelineJob{
			DisplayName: "test-pipeline-run",
		},
	}

	name, err := c.addDAGDriverTemplate()
	require.NoError(t, err)
	var tmpl *wfapi.Template
	for index := range c.wf.Spec.Templates {
		if c.wf.Spec.Templates[index].Name == name {
			tmpl = &c.wf.Spec.Templates[index]
			break
		}
	}
	require.NotNil(t, tmpl, "system-dag-driver template should exist")
	args := requireDriverPluginArgs(t, tmpl)
	assert.NotContains(t, args, "pipeline_job_create_time_utc")
	assert.NotContains(t, args, "pipeline_job_schedule_time_epoch_seconds")
}

// Generated names derive from user task names, so they can need both shortening
// and a collision suffix. Neither may push them past Argo's 128-character limit
// for template and DAG task names, and every allocated name must stay unique.
func TestGeneratedNamesStayWithinArgoLimitWithCollisionSuffix(t *testing.T) {
	base := strings.Repeat("n", 140)
	c := &workflowCompiler{templates: map[string]*wfapi.Template{}}
	usedTasks := map[string]bool{}
	seenTemplates := map[string]bool{}
	seenTasks := map[string]bool{}
	// Twelve allocations reach two-digit suffixes.
	for i := 0; i < 12; i++ {
		tmpl := c.uniqueTemplateName(base, "-group")
		assert.LessOrEqual(t, len(tmpl), 128, "template name %q", tmpl)
		assert.Contains(t, tmpl, "-group", "shortening must keep the generated tail")
		assert.False(t, seenTemplates[tmpl], "duplicate template name %q", tmpl)
		seenTemplates[tmpl] = true
		c.templates[tmpl] = &wfapi.Template{Name: tmpl}

		task := uniqueSuffixedName(base, "-upstream-status", usedTasks)
		assert.LessOrEqual(t, len(task), 128, "task name %q", task)
		assert.Contains(t, task, "-upstream-status", "shortening must keep the generated tail")
		assert.False(t, seenTasks[task], "duplicate task name %q", task)
		seenTasks[task] = true
	}
}
