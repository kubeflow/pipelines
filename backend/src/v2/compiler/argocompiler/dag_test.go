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
	"fmt"
	"strings"
	"testing"

	wfapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/structpb"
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

// Compile real driver and executor calls outside the validation benchmark.
func validationJob(tb testing.TB, n int, chain bool) *pipelinespec.PipelineJob {
	tb.Helper()
	proxy.InitializeConfigWithEmptyForTests()
	tasks := make(map[string]any, n)
	previous := ""
	for i := range n {
		name := fmt.Sprintf("resize-%04d", i)
		task := map[string]any{"componentRef": map[string]any{"name": "comp-resize"}}
		if chain && previous != "" {
			task["dependentTasks"] = []any{previous}
		}
		tasks[name] = task
		previous = name
	}
	spec, err := structpb.NewStruct(map[string]any{
		"pipelineInfo": map[string]any{"name": "daily-image-preparation"},
		"components":   map[string]any{"comp-resize": map[string]any{"executorLabel": "resize"}},
		"deploymentSpec": map[string]any{"executors": map[string]any{
			"resize": map[string]any{"container": map[string]any{"image": "busybox"}},
		}},
		"root": map[string]any{"dag": map[string]any{"tasks": tasks}},
	})
	require.NoError(tb, err)
	return &pipelinespec.PipelineJob{PipelineSpec: spec}
}

func compiledValidationDAG(tb testing.TB, n int, chain bool) *wfapi.Workflow {
	tb.Helper()
	wf, err := Compile(validationJob(tb, n, chain), nil, nil)
	require.NoError(tb, err)
	return wf
}

func TestValidateLargeCompiledDAG(t *testing.T) {
	wf := compiledValidationDAG(t, 500, true)
	before := wf.DeepCopy()
	w := util.NewWorkflow(wf)

	require.NoError(t, w.Validate(false, false))
	require.Equal(t, before, wf)

	// The first driver now depends on the very last executor.
	wf.GetTemplateByName("root").DAG.Tasks[0].Depends = "resize-0499.Succeeded"
	require.ErrorContains(t, w.Validate(false, false), "cycle")
}

// Compare decisions to Argo on the entire graph, including errors and
// references outside the first group of tasks.
func TestValidateCompiledDAGDependencies(t *testing.T) {
	base := compiledValidationDAG(t, 40, true)
	for _, tc := range []struct {
		name   string
		change func([]wfapi.DAGTask)
		valid  bool
	}{
		{"fan in", func(tasks []wfapi.DAGTask) {
			tasks[78].Depends = "resize-0000.Succeeded && resize-0038.Succeeded"
		}, true},
		{"duplicate name", func(tasks []wfapi.DAGTask) { tasks[79].Name = tasks[1].Name }, false},
		{"missing predecessor", func(tasks []wfapi.DAGTask) { tasks[78].Depends = "missing.Succeeded" }, false},
		{"missing template", func(tasks []wfapi.DAGTask) { tasks[79].Template = "missing" }, false},
		{"missing argument", func(tasks []wfapi.DAGTask) { tasks[79].Arguments.Parameters[0].Value = nil }, false},
		{"unknown output", func(tasks []wfapi.DAGTask) {
			tasks[79].Arguments.Parameters[0].Value = wfapi.AnyStringPtr("{{tasks.resize-0039-driver.outputs.parameters.unknown}}")
		}, false},
		{"ancestor output", func(tasks []wfapi.DAGTask) {
			tasks[79].Arguments.Parameters[0].Value = wfapi.AnyStringPtr("{{tasks.resize-0000-driver.outputs.parameters.condition}}")
		}, true},
		{"unrelated output", func(tasks []wfapi.DAGTask) {
			tasks[78].Depends = ""
			tasks[79].Arguments.Parameters[0].Value = wfapi.AnyStringPtr("{{tasks.resize-0000-driver.outputs.parameters.condition}}")
		}, false},
		{"ancestor status", func(tasks []wfapi.DAGTask) {
			tasks[78].When = "{{tasks.resize-0000.status}} == Succeeded"
		}, true},
		{"different dependency expression", func(tasks []wfapi.DAGTask) {
			tasks[78].Depends = "resize-0000.Failed || resize-0038.Succeeded"
		}, true},
		{"invalid result", func(tasks []wfapi.DAGTask) { tasks[78].Depends = "resize-0038.Unknown" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := base.DeepCopy()
			tc.change(wf.GetTemplateByName("root").DAG.Tasks)
			before := wf.DeepCopy()
			full := validate.Workflow(util.ArgoContext(), nil, nil, wf.DeepCopy(), nil, validate.Opts{})
			require.Equal(t, tc.valid, full == nil, "original DAG: %v", full)
			err := util.NewWorkflow(wf).Validate(false, false)
			require.Equal(t, tc.valid, err == nil, "validation copy: %v", err)
			require.Equal(t, before, wf)
		})
	}
}

func BenchmarkWorkflowValidation(b *testing.B) {
	for _, n := range []int{50, 200, 500} {
		for _, shape := range []string{"parallel", "chain"} {
			b.Run(fmt.Sprintf("%s-%d", shape, n), func(b *testing.B) {
				w := util.NewWorkflow(compiledValidationDAG(b, n, shape == "chain"))
				b.ReportAllocs()
				for b.Loop() {
					if err := w.Validate(false, false); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func TestCompileRejectsTemplateSyntaxInNames(t *testing.T) {
	for _, tc := range []struct{ pipeline, display, field string }{
		{"train-{{workflow.name}}", "training run", "pipelineInfo.name"},
		{"train", "training {{workflow.name}}", "run display name"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			job := validationJob(t, 1, false)
			job.DisplayName = tc.display
			job.PipelineSpec.Fields["pipelineInfo"].GetStructValue().Fields["name"] = structpb.NewStringValue(tc.pipeline)
			_, err := Compile(job, nil, nil)
			require.ErrorContains(t, err, tc.field)
			require.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument))
		})
	}
}

func TestCompilePreservesRuntimeValuesThroughValidation(t *testing.T) {
	job := validationJob(t, 1, false)
	job.DisplayName = "training {v2}"
	job.RuntimeConfig = &pipelinespec.PipelineJob_RuntimeConfig{
		GcsOutputDirectory: "gs://bucket/{{workflow.uid}}",
		ParameterValues: map[string]*structpb.Value{
			"text": structpb.NewStringValue("{{=1 + 1}}"),
		},
	}
	wf, err := Compile(job, nil, nil)
	require.NoError(t, err)
	before := wf.DeepCopy()
	require.NoError(t, util.NewWorkflow(wf).Validate(false, false))
	require.Equal(t, before, wf)
}

func TestCompileRuntimeReferenceValidation(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"ordinary data", true},
		{"{{workflow.uid}}", true},
		{"{{inputs.parameters.missing}}", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			job := validationJob(t, 1, false)
			job.RuntimeConfig = &pipelinespec.PipelineJob_RuntimeConfig{
				ParameterValues: map[string]*structpb.Value{"text": structpb.NewStringValue(tc.value)},
			}
			wf, err := Compile(job, nil, nil)
			require.NoError(t, err)
			// Argo validates the submitted workflow, including references
			// nested inside the serialized runtime configuration.
			full := validate.Workflow(util.ArgoContext(), nil, nil, wf.DeepCopy(), nil, validate.Opts{})
			require.Equal(t, tc.valid, full == nil, "submitted workflow: %v", full)
			before := wf.DeepCopy()
			err = util.NewWorkflow(wf).Validate(false, false)
			require.Equal(t, tc.valid, err == nil, "API validation: %v", err)
			require.Equal(t, before, wf)
		})
	}
}

func compiledExitGateDAG(tb testing.TB, n int) *wfapi.Workflow {
	tb.Helper()
	job := validationJob(tb, n, true)
	root := job.PipelineSpec.Fields["root"].GetStructValue()
	tasks := root.Fields["dag"].GetStructValue().Fields["tasks"].GetStructValue()
	cleanup, err := structpb.NewValue(map[string]any{
		"componentRef":   map[string]any{"name": "comp-resize"},
		"triggerPolicy":  map[string]any{"strategy": "ALL_UPSTREAM_TASKS_COMPLETED"},
		"dependentTasks": []any{"resize-0000", fmt.Sprintf("resize-%04d", n-1)},
	})
	require.NoError(tb, err)
	tasks.Fields["cleanup"] = cleanup
	wf, err := Compile(job, nil, nil)
	require.NoError(tb, err)
	return wf
}

func TestValidateCompiledExitGate(t *testing.T) {
	base := compiledExitGateDAG(t, 40)
	for _, tc := range []struct {
		name   string
		change func(*wfapi.DAGTask)
		valid  bool
	}{
		{"valid", func(*wfapi.DAGTask) {}, true},
		{"cycle", func(g *wfapi.DAGTask) { g.Depends = dependsAnyFinalState([]string{"resize-0000", g.Name}) }, false},
		{"unknown predecessor", func(g *wfapi.DAGTask) { g.Depends = dependsAnyFinalState([]string{"missing", "resize-0039"}) }, false},
		{"unknown result", func(g *wfapi.DAGTask) { g.Depends = strings.Replace(g.Depends, ".Failed", ".Unknown", 1) }, false},
		{"custom expression", func(g *wfapi.DAGTask) { g.Depends = "resize-0000.Failed || resize-0039.Succeeded" }, true},
		{"missing template", func(g *wfapi.DAGTask) { g.Template = "missing" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := base.DeepCopy()
			tasks := wf.GetTemplateByName("root").DAG.Tasks
			gate := &tasks[len(tasks)-2]
			require.Equal(t, "cleanup-upstream-gate", gate.Name)
			tc.change(gate)
			before := wf.DeepCopy()
			full := validate.Workflow(util.ArgoContext(), nil, nil, wf.DeepCopy(), nil, validate.Opts{})
			require.Equal(t, tc.valid, full == nil, "full Argo validation: %v", full)
			err := util.NewWorkflow(wf).Validate(false, false)
			require.Equal(t, tc.valid, err == nil, "API validation: %v", err)
			require.Equal(t, before, wf)
		})
	}
}

func BenchmarkWorkflowValidationExitGate(b *testing.B) {
	for _, n := range []int{50, 200, 500} {
		b.Run(fmt.Sprintf("cleanup-%d", n), func(b *testing.B) {
			w := util.NewWorkflow(compiledExitGateDAG(b, n))
			b.ReportAllocs()
			for b.Loop() {
				require.NoError(b, w.Validate(false, false))
			}
		})
	}
}
