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

package argocompiler_test

import (
	"testing"

	wfapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/compiler/argocompiler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"sigs.k8s.io/yaml"
)

// exitHookInParallelForIR is the IR for:
//
//	with dsl.ParallelFor(['A', 'B']) as item:
//	    p = produce(x=item)
//	    cleanup(msg=item).after(p).ignore_upstream_failure()
//
// .ignore_upstream_failure() sets ALL_UPSTREAM_TASKS_COMPLETED, which the Argo
// compiler turns into an exit lifecycle hook on the producer's task.
const exitHookInParallelForIR = `
components:
  comp-cleanup:
    executorLabel: exec-cleanup
    inputDefinitions:
      parameters:
        msg:
          parameterType: STRING
  comp-for-loop-1:
    dag:
      tasks:
        cleanup:
          componentRef:
            name: comp-cleanup
          dependentTasks:
          - produce
          inputs:
            parameters:
              msg:
                componentInputParameter: pipelinechannel--loop-item-param-1
          taskInfo:
            name: cleanup
          triggerPolicy:
            strategy: ALL_UPSTREAM_TASKS_COMPLETED
        produce:
          componentRef:
            name: comp-produce
          inputs:
            parameters:
              x:
                componentInputParameter: pipelinechannel--loop-item-param-1
          taskInfo:
            name: produce
    inputDefinitions:
      parameters:
        pipelinechannel--loop-item-param-1:
          parameterType: STRING
  comp-produce:
    executorLabel: exec-produce
    inputDefinitions:
      parameters:
        x:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-cleanup:
      container:
        image: busybox
    exec-produce:
      container:
        image: busybox
pipelineInfo:
  name: exit-hook-in-parallelfor
root:
  dag:
    tasks:
      for-loop-1:
        componentRef:
          name: comp-for-loop-1
        parameterIterator:
          itemInput: pipelinechannel--loop-item-param-1
          items:
            raw: '["A", "B"]'
        taskInfo:
          name: for-loop-1
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

// exitHookInNestedParallelForIR nests the loop above inside an outer
// ParallelFor, so the hook must pick up the inner loop's iteration index.
const exitHookInNestedParallelForIR = `
components:
  comp-cleanup:
    executorLabel: exec-cleanup
    inputDefinitions:
      parameters:
        msg:
          parameterType: STRING
  comp-for-loop-outer:
    dag:
      tasks:
        for-loop-1:
          componentRef:
            name: comp-for-loop-1
          parameterIterator:
            itemInput: pipelinechannel--loop-item-param-1
            items:
              raw: '["1", "2"]'
          taskInfo:
            name: for-loop-1
    inputDefinitions:
      parameters:
        pipelinechannel--loop-item-param-outer:
          parameterType: STRING
  comp-for-loop-1:
    dag:
      tasks:
        cleanup:
          componentRef:
            name: comp-cleanup
          dependentTasks:
          - produce
          inputs:
            parameters:
              msg:
                componentInputParameter: pipelinechannel--loop-item-param-1
          taskInfo:
            name: cleanup
          triggerPolicy:
            strategy: ALL_UPSTREAM_TASKS_COMPLETED
        produce:
          componentRef:
            name: comp-produce
          inputs:
            parameters:
              x:
                componentInputParameter: pipelinechannel--loop-item-param-1
          taskInfo:
            name: produce
    inputDefinitions:
      parameters:
        pipelinechannel--loop-item-param-1:
          parameterType: STRING
  comp-produce:
    executorLabel: exec-produce
    inputDefinitions:
      parameters:
        x:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-cleanup:
      container:
        image: busybox
    exec-produce:
      container:
        image: busybox
pipelineInfo:
  name: exit-hook-nested-parallelfor
root:
  dag:
    tasks:
      for-loop-outer:
        componentRef:
          name: comp-for-loop-outer
        parameterIterator:
          itemInput: pipelinechannel--loop-item-param-outer
          items:
            raw: '["A", "B"]'
        taskInfo:
          name: for-loop-outer
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

const paramIterationIndexName = "iteration-index"

func compileIRString(t *testing.T, ir string) map[string]wfapi.Template {
	t.Helper()
	jsonSpec, err := yaml.YAMLToJSON([]byte(ir))
	require.NoError(t, err)
	spec := &pipelinespec.PipelineSpec{}
	require.NoError(t, protojson.Unmarshal(jsonSpec, spec))
	specJSON, err := protojson.Marshal(spec)
	require.NoError(t, err)
	specStruct := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(specJSON, specStruct))

	workflow, err := argocompiler.Compile(
		&pipelinespec.PipelineJob{PipelineSpec: specStruct},
		nil,
		&argocompiler.Options{},
	)
	require.NoError(t, err)
	return templatesByName(workflow)
}

func templatesByName(workflow *wfapi.Workflow) map[string]wfapi.Template {
	templates := make(map[string]wfapi.Template, len(workflow.Spec.Templates))
	for _, template := range workflow.Spec.Templates {
		templates[template.Name] = template
	}
	return templates
}

func findParameter(parameters []wfapi.Parameter, name string) *wfapi.Parameter {
	for i := range parameters {
		if parameters[i].Name == name {
			return &parameters[i]
		}
	}
	return nil
}

func exitHookOf(t *testing.T, template wfapi.Template, taskName string) wfapi.LifecycleHook {
	t.Helper()
	for _, task := range template.DAG.Tasks {
		if task.Name != taskName {
			continue
		}
		hook, found := task.Hooks[wfapi.ExitLifecycleEvent]
		require.True(t, found, "task %q in template %q has no exit hook", taskName, template.Name)
		return hook
	}
	t.Fatalf("task %q not found in template %q", taskName, template.Name)
	return wfapi.LifecycleHook{}
}

// An exit hook attached inside a loop body runs once per iteration, so its
// driver needs the enclosing iteration index to resolve iteration-scoped
// inputs. Without it the driver falls back to "-1" and resolves against the
// wrong iteration.
func TestCompileExitHookInParallelFor_PropagatesIterationIndex(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileIRString(t, exitHookInParallelForIR)

	loopBody, found := templates["comp-for-loop-1"]
	require.True(t, found, "loop body template missing")

	hook := exitHookOf(t, loopBody, "produce")
	assert.Equal(t, "exit-hook-comp-for-loop-1-cleanup", hook.Template)
	hookArg := findParameter(hook.Arguments.Parameters, paramIterationIndexName)
	require.NotNil(t, hookArg, "exit hook must forward iteration-index")
	require.NotNil(t, hookArg.Value)
	assert.Equal(t, "{{inputs.parameters.iteration-index}}", hookArg.Value.String())

	hookTemplate, found := templates[hook.Template]
	require.True(t, found, "exit hook template missing")
	hookInput := findParameter(hookTemplate.Inputs.Parameters, paramIterationIndexName)
	require.NotNil(t, hookInput, "exit hook template must declare iteration-index")
	require.NotNil(t, hookInput.Default)
	assert.Equal(t, "-1", hookInput.Default.String())

	// The driver inside the hook is what resolves inputs, so it must receive
	// the index rather than fall back to the template default.
	var driverFound bool
	for _, task := range hookTemplate.DAG.Tasks {
		if task.Template != "system-container-driver" {
			continue
		}
		driverFound = true
		arg := findParameter(task.Arguments.Parameters, paramIterationIndexName)
		require.NotNil(t, arg, "hook driver task %q must receive iteration-index", task.Name)
		require.NotNil(t, arg.Value)
		assert.Equal(t, "{{inputs.parameters.iteration-index}}", arg.Value.String())
	}
	require.True(t, driverFound, "exit hook template has no container driver task")

	// Ordinary tasks in the same loop body keep their existing propagation.
	for _, task := range loopBody.DAG.Tasks {
		if task.Template != "system-container-driver" {
			continue
		}
		arg := findParameter(task.Arguments.Parameters, paramIterationIndexName)
		require.NotNil(t, arg, "loop task %q lost iteration-index", task.Name)
	}

	// Templates outside any loop must not gain the parameter.
	for _, name := range []string{"root", "comp-for-loop-1-for-loop-1-iterator"} {
		template, found := templates[name]
		require.True(t, found, "template %q missing", name)
		assert.Nil(t, findParameter(template.Inputs.Parameters, paramIterationIndexName),
			"template %q should not declare iteration-index", name)
	}

	assertNoDuplicateParameters(t, templates)
}

// In a nested loop the hook lives in the inner loop body, so it must receive
// the inner iteration index. The outer loop's propagation must not overwrite
// the inner loop's {{item}} binding.
func TestCompileExitHookInNestedParallelFor_UsesInnerIterationIndex(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileIRString(t, exitHookInNestedParallelForIR)

	innerBody, found := templates["comp-for-loop-1"]
	require.True(t, found, "inner loop body template missing")
	hook := exitHookOf(t, innerBody, "produce")
	hookArg := findParameter(hook.Arguments.Parameters, paramIterationIndexName)
	require.NotNil(t, hookArg, "nested exit hook must forward iteration-index")
	require.NotNil(t, hookArg.Value)
	assert.Equal(t, "{{inputs.parameters.iteration-index}}", hookArg.Value.String())

	// comp-for-loop-1 is instantiated by the inner iterator, which binds
	// iteration-index to {{item}}. That binding is the inner index, so the hook
	// expression above resolves to the inner iteration and not the outer one.
	innerIterator, found := templates["comp-for-loop-1-for-loop-1-iterator"]
	require.True(t, found, "inner iterator template missing")
	var iterationsTaskChecked bool
	for _, task := range innerIterator.DAG.Tasks {
		if task.Template != "comp-for-loop-1" {
			continue
		}
		iterationsTaskChecked = true
		arg := findParameter(task.Arguments.Parameters, paramIterationIndexName)
		require.NotNil(t, arg)
		require.NotNil(t, arg.Value)
		assert.Equal(t, "{{item}}", arg.Value.String(),
			"inner loop body must keep its own {{item}} binding")
	}
	require.True(t, iterationsTaskChecked, "inner iterations task not found")

	// The inner loop's coordinator driver still receives the outer index, which
	// is what makes the inner parent-dag-task-id distinct per outer iteration.
	for _, task := range innerIterator.DAG.Tasks {
		if task.Template != "system-dag-driver" {
			continue
		}
		arg := findParameter(task.Arguments.Parameters, paramIterationIndexName)
		require.NotNil(t, arg, "inner coordinator driver must receive the outer index")
		require.NotNil(t, arg.Value)
		assert.Equal(t, "{{inputs.parameters.iteration-index}}", arg.Value.String())
	}

	assertNoDuplicateParameters(t, templates)
}

// A root-level dsl.ExitHandler is not inside a loop, so its enclosing template
// declares no iteration-index. Forwarding the parameter there would produce an
// unresolvable placeholder at submission time.
func TestCompileRootExitHandler_OmitsIterationIndex(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	pipelineSpec, platformSpec, err := util.LoadPipelineAndPlatformSpec(
		"../../../../../test_data/sdk_compiled_pipelines/valid/failing/pipeline_with_exit_handler.yaml")
	require.NoError(t, err)
	pipelineJSON, err := protojson.Marshal(pipelineSpec)
	require.NoError(t, err)
	pipelineStruct := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(pipelineJSON, pipelineStruct))
	workflow, err := argocompiler.Compile(
		&pipelinespec.PipelineJob{PipelineSpec: pipelineStruct},
		platformSpec.GetPlatforms()["kubernetes"],
		&argocompiler.Options{},
	)
	require.NoError(t, err)
	templates := templatesByName(workflow)

	var hookTemplates []string
	for name, template := range templates {
		if template.DAG == nil {
			continue
		}
		for _, task := range template.DAG.Tasks {
			hook, found := task.Hooks[wfapi.ExitLifecycleEvent]
			if !found {
				continue
			}
			hookTemplates = append(hookTemplates, hook.Template)
			assert.Nil(t, findParameter(hook.Arguments.Parameters, paramIterationIndexName),
				"root-level exit hook on %q/%q must not forward iteration-index", name, task.Name)
			assert.Nil(t, findParameter(template.Inputs.Parameters, paramIterationIndexName),
				"template %q enclosing a root-level hook must not declare iteration-index", name)
		}
	}
	require.NotEmpty(t, hookTemplates, "fixture should compile at least one exit hook")

	for _, name := range hookTemplates {
		template, found := templates[name]
		require.True(t, found, "exit hook template %q missing", name)
		assert.Nil(t, findParameter(template.Inputs.Parameters, paramIterationIndexName),
			"root-level exit hook template %q must not declare iteration-index", name)
	}

	assertNoDuplicateParameters(t, templates)
}

// Templates are shared and traversed more than once, so parameter insertion
// must stay idempotent.
func assertNoDuplicateParameters(t *testing.T, templates map[string]wfapi.Template) {
	t.Helper()
	for name, template := range templates {
		seen := make(map[string]bool, len(template.Inputs.Parameters))
		for _, parameter := range template.Inputs.Parameters {
			require.False(t, seen[parameter.Name],
				"template %q declares input parameter %q twice", name, parameter.Name)
			seen[parameter.Name] = true
		}
		if template.DAG == nil {
			continue
		}
		for _, task := range template.DAG.Tasks {
			seenArgs := make(map[string]bool, len(task.Arguments.Parameters))
			for _, parameter := range task.Arguments.Parameters {
				require.False(t, seenArgs[parameter.Name],
					"task %q/%q passes argument %q twice", name, task.Name, parameter.Name)
				seenArgs[parameter.Name] = true
			}
			for event, hook := range task.Hooks {
				seenHookArgs := make(map[string]bool, len(hook.Arguments.Parameters))
				for _, parameter := range hook.Arguments.Parameters {
					require.False(t, seenHookArgs[parameter.Name],
						"hook %q on %q/%q passes argument %q twice", event, name, task.Name, parameter.Name)
					seenHookArgs[parameter.Name] = true
				}
			}
		}
	}
}

func compileFixture(t *testing.T, fixture string) map[string]wfapi.Template {
	t.Helper()
	pipelineSpec, platformSpec, err := util.LoadPipelineAndPlatformSpec(
		"../../../../../test_data/sdk_compiled_pipelines/valid/" + fixture)
	require.NoError(t, err)
	return compileSpec(t, pipelineSpec, platformSpec.GetPlatforms()["kubernetes"])
}

func compileSpec(t *testing.T, pipelineSpec *pipelinespec.PipelineSpec, kubernetesSpec *pipelinespec.SinglePlatformSpec) map[string]wfapi.Template {
	t.Helper()
	pipelineJSON, err := protojson.Marshal(pipelineSpec)
	require.NoError(t, err)
	pipelineStruct := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(pipelineJSON, pipelineStruct))
	workflow, err := argocompiler.Compile(
		&pipelinespec.PipelineJob{PipelineSpec: pipelineStruct},
		kubernetesSpec,
		&argocompiler.Options{},
	)
	require.NoError(t, err)
	return templatesByName(workflow)
}

// executorTasks counts, per task name, the executor tasks that the workflow runs: those of templates reachable from
// the entrypoint through DAG tasks and exit hooks. A template that nothing reaches never runs.
// executorTasks counts, for each task name, the executor tasks reachable from the entrypoint through DAG tasks and
// their lifecycle hooks. A template referenced from several places is counted once per reference, as Argo runs it once
// per reference: an exit task whose hook template hangs off two upstream tasks counts 2.
func executorTasks(templates map[string]wfapi.Template) map[string]int {
	counts := map[string]int{}
	onPath := map[string]bool{}
	var visit func(name string)
	visit = func(name string) {
		template, found := templates[name]
		if onPath[name] || !found || template.DAG == nil {
			return
		}
		onPath[name] = true
		defer delete(onPath, name)
		for _, task := range template.DAG.Tasks {
			if task.Template == "system-container-executor" {
				counts[task.Name]++
			}
			visit(task.Template)
			for _, hook := range task.Hooks {
				visit(hook.Template)
			}
		}
	}
	visit("entrypoint")
	return counts
}

func TestExecutorTasks_CountsAHookTemplateOncePerReference(t *testing.T) {
	executor := func(name string, hook string) wfapi.DAGTask {
		task := wfapi.DAGTask{Name: name, Template: "system-container-executor"}
		if hook != "" {
			task.Hooks = wfapi.LifecycleHooks{wfapi.ExitLifecycleEvent: {Template: hook}}
		}
		return task
	}
	templates := map[string]wfapi.Template{
		"entrypoint": {DAG: &wfapi.DAGTemplate{Tasks: []wfapi.DAGTask{
			executor("first", "exit-hook"), executor("second", "exit-hook"),
		}}},
		"exit-hook": {DAG: &wfapi.DAGTemplate{Tasks: []wfapi.DAGTask{executor("cleanup", "")}}},
	}
	assert.Equal(t, map[string]int{"first": 1, "second": 1, "cleanup": 2}, executorTasks(templates))
}

func hookedTasks(template wfapi.Template) map[string]string {
	hooked := map[string]string{}
	for _, task := range template.DAG.Tasks {
		if hook, found := task.Hooks[wfapi.ExitLifecycleEvent]; found {
			hooked[task.Name] = hook.Template
		}
	}
	return hooked
}

// GH-16245. An exit task, one that uses .ignore_upstream_failure(), runs exactly once after all of its upstream
// tasks: also when it has several, when one of them is a loop, and when another exit task shares its upstream task.
func TestCompileExitTasks_EveryExitTaskRunsOnce(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	for fixture, exitTasks := range map[string][]string{
		"critical/pipeline_with_ignore_upstream_failure_after_several_tasks.yaml": {
			"check-both", "check-collected", "check-value", "check-value-2", "check-positive", "check-positive-2",
		},
		"failing/pipeline_with_ignore_upstream_failure_after_failed_tasks.yaml": {
			"cleanup", "cleanup-2", "cleanup-3", "cleanup-4",
		},
		"pipeline_with_task_using_ignore_upstream_failure.yaml": {"print-op"},
	} {
		t.Run(fixture, func(t *testing.T) {
			counts := executorTasks(compileFixture(t, fixture))
			for _, name := range exitTasks {
				assert.Equal(t, 1, counts[name], "exit task %q must be compiled into exactly one reachable template", name)
			}
		})
	}
}

// An exit task after several upstream tasks, or after a loop, cannot be the hook of any one of them. It runs in the
// hook of the DAG's body, which Argo starts once every task of the body has finished. The hook does not count toward
// the DAG's phase, so a failed upstream task still fails the run.
func TestCompileExitTaskAfterSeveralTasks_RunsWhenTheDAGBodyFinishes(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileFixture(t, "critical/pipeline_with_ignore_upstream_failure_after_several_tasks.yaml")

	root := templates["root"]
	require.NotNil(t, root.DAG)
	require.Len(t, root.DAG.Tasks, 1, "the root DAG must only run its body")
	body := root.DAG.Tasks[0]
	assert.Equal(t, "root-body", body.Template)
	hook := exitHookOf(t, root, body.Name)
	assert.Equal(t, "exit-hook-root", hook.Template)
	parentDag := findParameter(hook.Arguments.Parameters, "parent-dag-task-id")
	require.NotNil(t, parentDag, "the hook must receive the DAG's own task ID, which its exit tasks resolve inputs against")
	assert.Equal(t, "{{inputs.parameters.parent-dag-task-id}}", parentDag.Value.String())

	rootBody := templates["root-body"]
	assert.Equal(t, map[string]string{"produce-3": "exit-hook-root-check-value"}, hookedTasks(rootBody),
		"only the upstream task of exactly one exit task's dependencies may carry a hook; produce, produce-2 and the loop must not")

	exitHook := templates["exit-hook-root"]
	var names []string
	for _, task := range exitHook.DAG.Tasks {
		names = append(names, task.Name)
	}
	assert.ElementsMatch(t, []string{"check-both-driver", "check-both", "check-collected-driver", "check-collected"}, names)
}

// Argo runs one exit hook per task, so exit tasks with the same single upstream task share its hook template.
func TestCompileExitTasksAfterTheSameTask_ShareItsHook(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileFixture(t, "critical/pipeline_with_ignore_upstream_failure_after_several_tasks.yaml")

	for template, expected := range map[string][]string{
		"exit-hook-root-check-value":               {"check-value", "check-value-2"},
		"exit-hook-comp-for-loop-2-check-positive": {"check-positive", "check-positive-2"},
	} {
		var executors []string
		for _, task := range templates[template].DAG.Tasks {
			if task.Template == "system-container-executor" {
				executors = append(executors, task.Name)
			}
		}
		assert.ElementsMatch(t, expected, executors, "exit hook template %q", template)
	}

	// Inside a loop the shared hook still resolves inputs against its own iteration.
	loopBody := templates["comp-for-loop-2"]
	hook := exitHookOf(t, loopBody, "double")
	assert.Equal(t, "exit-hook-comp-for-loop-2-check-positive", hook.Template)
	require.NotNil(t, findParameter(hook.Arguments.Parameters, paramIterationIndexName))
	for _, task := range templates[hook.Template].DAG.Tasks {
		if task.Template == "system-container-driver" {
			require.NotNil(t, findParameter(task.Arguments.Parameters, paramIterationIndexName),
				"driver %q in the shared hook must receive iteration-index", task.Name)
		}
	}
	assertNoDuplicateParameters(t, templates)
}

// A DAG whose exit tasks each have one upstream task compiles as before: no body, and the hooks on those tasks.
func TestCompileExitTaskAfterOneTask_KeepsItsHookOnThatTask(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileFixture(t, "pipeline_with_task_using_ignore_upstream_failure.yaml")

	_, found := templates["root-body"]
	assert.False(t, found)
	assert.Equal(t, map[string]string{"fail-op": "exit-hook-root-print-op"}, hookedTasks(templates["root"]))
}

// An importer, or a task that only applies Kubernetes settings, compiles to a single Argo task, which carries the
// hook of its exit task like any other.
func TestCompileExitTaskAfterAnImporter_HooksTheImporter(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileIRString(t, exitTaskAfterImporterIR)
	assert.Equal(t, map[string]string{"importer": "exit-hook-root-print-uri"}, hookedTasks(templates["root"]))
	assert.Equal(t, 1, executorTasks(templates)["print-uri"])
}

// An exit task that waits for several tasks, one of them another exit task, is refused rather than compiled into a
// hook that never runs.
func TestCompileExitTaskAfterSeveralTasksIncludingAnExitTask_IsRefused(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	pipelineSpec, platformSpec, err := util.LoadPipelineAndPlatformSpec(
		"../../../../../test_data/sdk_compiled_pipelines/valid/critical/pipeline_with_ignore_upstream_failure_after_several_tasks.yaml")
	require.NoError(t, err)
	checkBoth := pipelineSpec.GetRoot().GetDag().GetTasks()["check-both"]
	checkBoth.DependentTasks = append(checkBoth.DependentTasks, "check-value")

	pipelineJSON, err := protojson.Marshal(pipelineSpec)
	require.NoError(t, err)
	pipelineStruct := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(pipelineJSON, pipelineStruct))
	_, err = argocompiler.Compile(&pipelinespec.PipelineJob{PipelineSpec: pipelineStruct}, platformSpec.GetPlatforms()["kubernetes"], &argocompiler.Options{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `which include exit task "check-value"`)
}

const exitTaskAfterImporterIR = `
components:
  comp-importer:
    executorLabel: exec-importer
    inputDefinitions:
      parameters:
        uri:
          parameterType: STRING
    outputDefinitions:
      artifacts:
        artifact:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
  comp-print-uri:
    executorLabel: exec-print-uri
deploymentSpec:
  executors:
    exec-importer:
      importer:
        artifactUri:
          constant: gs://bucket/dataset
        typeSchema:
          schemaTitle: system.Dataset
          schemaVersion: 0.0.1
    exec-print-uri:
      container:
        command:
        - sh
        - -c
        - echo done
        image: alpine
pipelineInfo:
  name: exit-task-after-importer
root:
  dag:
    tasks:
      importer:
        componentRef:
          name: comp-importer
        inputs:
          parameters:
            uri:
              runtimeValue:
                constant: gs://bucket/dataset
        taskInfo:
          name: importer
      print-uri:
        componentRef:
          name: comp-print-uri
        dependentTasks:
        - importer
        taskInfo:
          name: print-uri
        triggerPolicy:
          strategy: ALL_UPSTREAM_TASKS_COMPLETED
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

// A sub-pipeline can compile to a component whose name is the one the compiler would give another DAG's body template
// or exit hook template. The compiler then picks another name instead of refusing the pipeline.
func TestCompileExitTasks_TemplateNamesDoNotCollideWithComponents(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileIRString(t, templateNameCollisionIR)

	// comp-group's tasks run in a body template, which cannot be named comp-group-body.
	group := templates["comp-group"]
	require.Len(t, group.DAG.Tasks, 1)
	assert.Equal(t, "comp-group-body-2", group.DAG.Tasks[0].Template)
	assert.Equal(t, map[string]string{"body": "exit-hook-comp-group"}, hookedTasks(group))
	// The sub-pipeline named group-body keeps its own template.
	templateOf := map[string]string{}
	for _, task := range templates["root"].DAG.Tasks {
		templateOf[task.Name] = task.Template
	}
	assert.Equal(t, "comp-group-body", templateOf["group-body"])

	// comp-x's hook on p and comp-x-y's hook on its body would both be named exit-hook-comp-x-y.
	xHook := hookedTasks(templates["comp-x"])["p"]
	xyHook := hookedTasks(templates["comp-x-y"])["body"]
	assert.NotEmpty(t, xHook)
	assert.NotEmpty(t, xyHook)
	assert.NotEqual(t, xHook, xyHook)

	counts := executorTasks(templates)
	for _, task := range []string{"a", "b", "c", "cleanup", "p", "y", "q", "r", "z"} {
		assert.Equal(t, 1, counts[task], "task %q must run exactly once", task)
	}
}

const templateNameCollisionIR = `
components:
  comp-echo:
    executorLabel: exec-echo
  comp-group:
    dag:
      tasks:
        a: {componentRef: {name: 'comp-echo'}, taskInfo: {name: 'a'}}
        b: {componentRef: {name: 'comp-echo'}, taskInfo: {name: 'b'}}
        cleanup:
          componentRef: {name: 'comp-echo'}
          dependentTasks: [a, b]
          taskInfo: {name: 'cleanup'}
          triggerPolicy: {strategy: ALL_UPSTREAM_TASKS_COMPLETED}
  comp-group-body:
    dag:
      tasks:
        c: {componentRef: {name: 'comp-echo'}, taskInfo: {name: 'c'}}
  comp-x:
    dag:
      tasks:
        p: {componentRef: {name: 'comp-echo'}, taskInfo: {name: 'p'}}
        "y":
          componentRef: {name: 'comp-echo'}
          dependentTasks: ["p"]
          taskInfo: {name: 'y'}
          triggerPolicy: {strategy: ALL_UPSTREAM_TASKS_COMPLETED}
  comp-x-y:
    dag:
      tasks:
        q: {componentRef: {name: 'comp-echo'}, taskInfo: {name: 'q'}}
        r: {componentRef: {name: 'comp-echo'}, taskInfo: {name: 'r'}}
        z:
          componentRef: {name: 'comp-echo'}
          dependentTasks: [q, r]
          taskInfo: {name: 'z'}
          triggerPolicy: {strategy: ALL_UPSTREAM_TASKS_COMPLETED}
deploymentSpec:
  executors:
    exec-echo:
      container:
        command: [sh, -c, echo done]
        image: alpine
pipelineInfo:
  name: template-name-collision
root:
  dag:
    tasks:
      group: {componentRef: {name: 'comp-group'}, taskInfo: {name: 'group'}}
      group-body: {componentRef: {name: 'comp-group-body'}, taskInfo: {name: 'group-body'}}
      "x": {componentRef: {name: 'comp-x'}, taskInfo: {name: 'x'}}
      x-y: {componentRef: {name: 'comp-x-y'}, taskInfo: {name: 'x-y'}}
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`
