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
	"fmt"
	"path/filepath"
	"strings"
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

// exitTask describes an exit task, i.e. one the SDK marks with
// ALL_UPSTREAM_TASKS_COMPLETED. dsl.ExitHandler exit tasks and
// .ignore_upstream_failure() tasks both compile to that trigger strategy.
type exitTask struct {
	name string
	deps []string
}

// compileExitHookPipeline compiles a pipeline with the given plain producers and
// exit tasks, mirroring the IR the SDK emits for them.
func compileExitHookPipeline(t *testing.T, producers []string, exitTasks []exitTask, enableCache bool) *wfapi.Workflow {
	t.Helper()
	proxy.InitializeConfigWithEmptyForTests()

	tasks := map[string]*pipelinespec.PipelineTaskSpec{}
	components := map[string]*pipelinespec.ComponentSpec{}
	executors := map[string]any{}

	addComponent := func(name string) {
		components["comp-"+name] = &pipelinespec.ComponentSpec{
			Implementation: &pipelinespec.ComponentSpec_ExecutorLabel{ExecutorLabel: "exec-" + name},
		}
		executors["exec-"+name] = map[string]any{
			"container": map[string]any{
				"image":   "python:3.11",
				"command": []any{"echo", name},
			},
		}
	}

	for _, p := range producers {
		addComponent(p)
		tasks[p] = &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: p},
			ComponentRef:   &pipelinespec.ComponentRef{Name: "comp-" + p},
			CachingOptions: &pipelinespec.PipelineTaskSpec_CachingOptions{EnableCache: enableCache},
		}
	}
	for _, e := range exitTasks {
		addComponent(e.name)
		tasks[e.name] = &pipelinespec.PipelineTaskSpec{
			TaskInfo:       &pipelinespec.PipelineTaskInfo{Name: e.name},
			ComponentRef:   &pipelinespec.ComponentRef{Name: "comp-" + e.name},
			CachingOptions: &pipelinespec.PipelineTaskSpec_CachingOptions{EnableCache: enableCache},
			DependentTasks: e.deps,
			TriggerPolicy: &pipelinespec.PipelineTaskSpec_TriggerPolicy{
				Strategy: pipelinespec.PipelineTaskSpec_TriggerPolicy_ALL_UPSTREAM_TASKS_COMPLETED,
			},
		}
	}

	deployment, err := structpb.NewStruct(map[string]any{"executors": executors})
	require.NoError(t, err)

	spec := &pipelinespec.PipelineSpec{
		PipelineInfo:   &pipelinespec.PipelineInfo{Name: "exit-hook-test"},
		SchemaVersion:  "2.1.0",
		SdkVersion:     "kfp-2.17.0",
		DeploymentSpec: deployment,
		Components:     components,
		Root: &pipelinespec.ComponentSpec{
			Implementation: &pipelinespec.ComponentSpec_Dag{
				Dag: &pipelinespec.DagSpec{Tasks: tasks},
			},
		},
	}

	raw, err := protojson.Marshal(spec)
	require.NoError(t, err)
	specStruct := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(raw, specStruct))

	wf, err := argocompiler.Compile(
		&pipelinespec.PipelineJob{PipelineSpec: specStruct}, nil, &argocompiler.Options{},
	)
	require.NoError(t, err)
	return wf
}

// hookAttachments maps each hooked template to the "<template>/<task>" sites
// that attach it as an exit hook.
func hookAttachments(wf *wfapi.Workflow) map[string][]string {
	attachments := map[string][]string{}
	for _, tmpl := range wf.Spec.Templates {
		if tmpl.DAG == nil {
			continue
		}
		for _, task := range tmpl.DAG.Tasks {
			for event, hook := range task.Hooks {
				attachments[hook.Template] = append(attachments[hook.Template],
					fmt.Sprintf("%s/%s[%s]", tmpl.Name, task.Name, event))
			}
		}
	}
	return attachments
}

// exitHookInvocations maps each "exit-hook-*" template to every site that
// invokes it, whether attached as a lifecycle hook or run as a task of an
// aggregating wrapper. A template invoked from two sites runs twice.
func exitHookInvocations(wf *wfapi.Workflow) map[string][]string {
	invocations := map[string][]string{}
	record := func(template, site string) {
		if strings.HasPrefix(template, "exit-hook-") {
			invocations[template] = append(invocations[template], site)
		}
	}
	for _, tmpl := range wf.Spec.Templates {
		if tmpl.DAG == nil {
			continue
		}
		for _, task := range tmpl.DAG.Tasks {
			record(task.Template, fmt.Sprintf("%s/%s", tmpl.Name, task.Name))
			for event, hook := range task.Hooks {
				record(hook.Template, fmt.Sprintf("%s/%s[%s]", tmpl.Name, task.Name, event))
			}
		}
	}
	return invocations
}

// unreachableTemplates returns templates that nothing in the workflow can reach,
// so a generated exit hook that is never invoked fails loudly.
func unreachableTemplates(wf *wfapi.Workflow) []string {
	reachable := map[string]bool{wf.Spec.Entrypoint: true}
	if wf.Spec.OnExit != "" {
		reachable[wf.Spec.OnExit] = true
	}
	for _, tmpl := range wf.Spec.Templates {
		if tmpl.DAG == nil {
			continue
		}
		for _, task := range tmpl.DAG.Tasks {
			if task.Template != "" {
				reachable[task.Template] = true
			}
			for _, hook := range task.Hooks {
				reachable[hook.Template] = true
			}
		}
	}
	var unreachable []string
	for _, tmpl := range wf.Spec.Templates {
		if !reachable[tmpl.Name] {
			unreachable = append(unreachable, tmpl.Name)
		}
	}
	return unreachable
}

func dagTask(t *testing.T, wf *wfapi.Workflow, tmplName, taskName string) wfapi.DAGTask {
	t.Helper()
	for _, tmpl := range wf.Spec.Templates {
		if tmpl.Name != tmplName || tmpl.DAG == nil {
			continue
		}
		for _, task := range tmpl.DAG.Tasks {
			if task.Name == taskName {
				return task
			}
		}
	}
	t.Fatalf("task %q not found in template %q", taskName, tmplName)
	return wfapi.DAGTask{}
}

// TestExitHookInvokedExactlyOnce locks in the two invariants the exit-hook
// compiler must hold for every pipeline shape:
//
//  1. Every generated exit-hook template is reachable. Keying the upstream ->
//     template mapping by upstream task name used to let a second exit task
//     naming the same upstream replace the first, leaving a template that
//     nothing invoked, so that exit task silently never ran.
//  2. Every exit-hook template is attached exactly once. Argo evaluates an exit
//     hook per task it is attached to, so attaching one template to several
//     upstream tasks ran the exit task once per upstream.
func TestExitHookInvokedExactlyOnce(t *testing.T) {
	tests := []struct {
		name      string
		producers []string
		exitTasks []exitTask
	}{
		{
			name:      "single upstream",
			producers: []string{"produce"},
			exitTasks: []exitTask{{name: "cleanup", deps: []string{"produce"}}},
		},
		{
			name:      "two upstream tasks",
			producers: []string{"produce", "produce-2"},
			exitTasks: []exitTask{{name: "cleanup", deps: []string{"produce", "produce-2"}}},
		},
		{
			name:      "three upstream tasks",
			producers: []string{"produce", "produce-2", "produce-3"},
			exitTasks: []exitTask{{name: "cleanup", deps: []string{"produce", "produce-2", "produce-3"}}},
		},
		{
			name:      "two exit tasks sharing one upstream",
			producers: []string{"produce"},
			exitTasks: []exitTask{
				{name: "cleanup", deps: []string{"produce"}},
				{name: "cleanup-2", deps: []string{"produce"}},
			},
		},
		{
			name:      "three exit tasks sharing one upstream",
			producers: []string{"produce"},
			exitTasks: []exitTask{
				{name: "cleanup", deps: []string{"produce"}},
				{name: "cleanup-2", deps: []string{"produce"}},
				{name: "cleanup-3", deps: []string{"produce"}},
			},
		},
		{
			name:      "exit tasks on different upstream tasks",
			producers: []string{"produce", "produce-2"},
			exitTasks: []exitTask{
				{name: "cleanup", deps: []string{"produce"}},
				{name: "cleanup-2", deps: []string{"produce-2"}},
			},
		},
		{
			name:      "shared upstream mixed with multi upstream",
			producers: []string{"produce", "produce-2"},
			exitTasks: []exitTask{
				{name: "cleanup", deps: []string{"produce"}},
				{name: "cleanup-2", deps: []string{"produce"}},
				{name: "cleanup-3", deps: []string{"produce", "produce-2"}},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wf := compileExitHookPipeline(t, test.producers, test.exitTasks, true)

			assert.Empty(t, unreachableTemplates(wf),
				"every generated template must be reachable; an unreachable exit hook never runs")

			invocations := exitHookInvocations(wf)
			for _, e := range test.exitTasks {
				tmpl := fmt.Sprintf("exit-hook-root-%s", e.name)
				require.Contains(t, invocations, tmpl,
					"exit task %q produced no reachable invocation site", e.name)
			}
			for tmpl, sites := range invocations {
				assert.Len(t, sites, 1,
					"exit-hook template %q is invoked from %d sites, so the exit task runs once per site: %v",
					tmpl, len(sites), sites)
			}
		})
	}
}

// TestMultiUpstreamExitTaskIsGated checks the structure that makes a
// multi-upstream exit task run once: the hook moves onto a gate task that waits
// for every upstream task to reach a final state, and a companion status task
// keeps an upstream failure visible in the DAG phase.
func TestMultiUpstreamExitTaskIsGated(t *testing.T) {
	wf := compileExitHookPipeline(t,
		[]string{"produce", "produce-2"},
		[]exitTask{{name: "cleanup", deps: []string{"produce", "produce-2"}}},
		true,
	)

	// The upstream tasks themselves must not carry the hook any more.
	for _, producer := range []string{"produce", "produce-2"} {
		assert.Empty(t, dagTask(t, wf, "root", producer).Hooks,
			"upstream task %q must not carry the exit hook, or the exit task runs once per upstream", producer)
	}

	gate := dagTask(t, wf, "root", "cleanup-upstream-gate")
	require.NotNil(t, gate.Hooks.GetExitHook(), "the gate must carry the exit hook")
	assert.Equal(t, "exit-hook-root-cleanup", gate.Hooks.GetExitHook().Template)
	// The gate waits for both upstream tasks, in any final state, so that
	// .ignore_upstream_failure() still runs the exit task when one fails.
	for _, producer := range []string{"produce", "produce-2"} {
		for _, state := range []string{"Succeeded", "Failed", "Errored", "Skipped", "Omitted"} {
			assert.Contains(t, gate.Depends, producer+"."+state)
		}
	}
	assert.Equal(t, 1, strings.Count(gate.Depends, "&&"),
		"the gate must require both upstream tasks, not either one: %q", gate.Depends)

	// The gate succeeds even when an upstream task fails, and depending on the
	// upstream tasks stops them being DAG leaves. Without the status task the
	// DAG would then report success despite the failure.
	status := dagTask(t, wf, "root", "cleanup-upstream-status")
	assert.Equal(t, "produce.Succeeded && produce-2.Succeeded", status.Depends)
	assert.Empty(t, status.Hooks, "the status task must not duplicate the hook")

	// Neither gate task should schedule a pod.
	for _, tmpl := range wf.Spec.Templates {
		if tmpl.Name == gate.Template {
			require.NotNil(t, tmpl.Suspend, "gate template must be a suspend template, not a pod")
			assert.Equal(t, "0s", tmpl.Suspend.Duration)
		}
	}
	assert.Equal(t, gate.Template, status.Template, "both gate tasks share one no-op template")
}

// TestSingleUpstreamExitHookUnchanged keeps the single-upstream shape, which is
// what dsl.ExitHandler and the common .ignore_upstream_failure() case compile
// to, attached directly to its upstream task with no added tasks.
func TestSingleUpstreamExitHookUnchanged(t *testing.T) {
	wf := compileExitHookPipeline(t,
		[]string{"produce"},
		[]exitTask{{name: "cleanup", deps: []string{"produce"}}},
		true,
	)

	produce := dagTask(t, wf, "root", "produce")
	require.NotNil(t, produce.Hooks.GetExitHook())
	assert.Equal(t, "exit-hook-root-cleanup", produce.Hooks.GetExitHook().Template,
		"a single upstream task keeps the hook directly, with no wrapper")

	for _, tmpl := range wf.Spec.Templates {
		assert.NotContains(t, tmpl.Name, "-group", "no aggregation wrapper is needed for one exit task")
		assert.Nil(t, tmpl.Suspend, "no gate is needed for a single upstream task")
	}
	for _, task := range dagTemplate(t, wf, "root").DAG.Tasks {
		assert.NotContains(t, task.Name, "-upstream-gate")
		assert.NotContains(t, task.Name, "-upstream-status")
	}
}

// TestSharedUpstreamExitTemplatesAreAggregated covers two exit tasks naming the
// same upstream task. Argo's lifecycle hooks are keyed by event, so one task can
// hold only one "exit" hook; both exit tasks therefore run through a single
// aggregating template rather than one replacing the other.
func TestSharedUpstreamExitTemplatesAreAggregated(t *testing.T) {
	wf := compileExitHookPipeline(t,
		[]string{"produce"},
		[]exitTask{
			{name: "cleanup", deps: []string{"produce"}},
			{name: "cleanup-2", deps: []string{"produce"}},
		},
		true,
	)

	produce := dagTask(t, wf, "root", "produce")
	require.NotNil(t, produce.Hooks.GetExitHook())
	wrapper := produce.Hooks.GetExitHook().Template
	assert.Equal(t, "exit-hook-root-produce-group", wrapper)

	invoked := map[string]bool{}
	for _, task := range dagTemplate(t, wf, wrapper).DAG.Tasks {
		invoked[task.Template] = true
	}
	assert.True(t, invoked["exit-hook-root-cleanup"], "first exit task must still run")
	assert.True(t, invoked["exit-hook-root-cleanup-2"], "second exit task must still run")
	assert.Empty(t, unreachableTemplates(wf))
}

// TestExitHookGatingIndependentOfCaching checks that running a multi-upstream
// exit task once comes from the generated topology rather than from a cache hit
// suppressing a second execution.
func TestExitHookGatingIndependentOfCaching(t *testing.T) {
	for _, enableCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("enableCache=%v", enableCache), func(t *testing.T) {
			wf := compileExitHookPipeline(t,
				[]string{"produce", "produce-2"},
				[]exitTask{{name: "cleanup", deps: []string{"produce", "produce-2"}}},
				enableCache,
			)
			require.Len(t, exitHookInvocations(wf)["exit-hook-root-cleanup"], 1)
			require.Len(t, hookAttachments(wf)["exit-hook-root-cleanup"], 1)
			assert.Empty(t, dagTask(t, wf, "root", "produce").Hooks)
			assert.Empty(t, dagTask(t, wf, "root", "produce-2").Hooks)
		})
	}
}

// TestCompiledFixturesHaveNoUnreachableExitHooks applies the same invariants to
// the SDK-compiled fixtures, including nested DAGs and dsl.ExitHandler.
func TestCompiledFixturesHaveNoUnreachableExitHooks(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	fixtures := []string{
		"essential/exit_tasks_sharing_producer.yaml",
		"critical/pipeline_with_ignore_upstream_failure_after_several_tasks.yaml",
		"essential/multi_upstream_ignore_upstream_failure.yaml",
		"failing/multi_upstream_ignore_upstream_failure_with_failing_producer.yaml",
		"failing/pipeline_with_ignore_upstream_failure_after_failed_tasks.yaml",
		"failing/pipeline_with_exit_handler.yaml",
		"failing/pipeline_with_multiple_exit_handlers.yaml",
		"pipeline_as_exit_task.yaml",
		"pipeline_with_task_using_ignore_upstream_failure.yaml",
	}
	for _, fixture := range fixtures {
		t.Run(fixture, func(t *testing.T) {
			spec, platform, err := util.LoadPipelineAndPlatformSpec(filepath.Join(
				"../../../../../test_data/sdk_compiled_pipelines/valid", fixture))
			require.NoError(t, err)
			raw, err := protojson.Marshal(spec)
			require.NoError(t, err)
			specStruct := &structpb.Struct{}
			require.NoError(t, protojson.Unmarshal(raw, specStruct))
			wf, err := argocompiler.Compile(&pipelinespec.PipelineJob{PipelineSpec: specStruct},
				platform.GetPlatforms()["kubernetes"], &argocompiler.Options{})
			require.NoError(t, err)

			assert.Empty(t, unreachableTemplates(wf))
			for tmpl, sites := range exitHookInvocations(wf) {
				assert.Len(t, sites, 1, "exit-hook template %q invoked from %d sites: %v",
					tmpl, len(sites), sites)
			}
		})
	}
}

// A gate and an aggregating wrapper inside a ParallelFor body run once per
// iteration, so the iteration index must reach every exit-hook driver through
// both the hook attachment and the wrapper, or the drivers resolve inputs
// against the wrong iteration.
func TestExitHookGateAndWrapperInParallelForForwardIterationIndex(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	spec, platform, err := util.LoadPipelineAndPlatformSpec("testdata/exit_hooks_in_parallel_for.yaml")
	require.NoError(t, err)
	raw, err := protojson.Marshal(spec)
	require.NoError(t, err)
	specStruct := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(raw, specStruct))
	wf, err := argocompiler.Compile(&pipelinespec.PipelineJob{PipelineSpec: specStruct},
		platform.GetPlatforms()["kubernetes"], &argocompiler.Options{})
	require.NoError(t, err)
	require.NoError(t, util.NewWorkflow(wf).Validate(false, false))

	assert.Empty(t, unreachableTemplates(wf))
	for tmpl, sites := range exitHookInvocations(wf) {
		assert.Len(t, sites, 1, "exit-hook template %q invoked from %d sites: %v", tmpl, len(sites), sites)
	}

	loopBody := dagTemplate(t, wf, "comp-for-loop-2")
	gate := dagTask(t, wf, "comp-for-loop-2", "cleanup-upstream-gate")
	assert.Equal(t, "exit-hook-comp-for-loop-2-cleanup", gate.Hooks.GetExitHook().Template)
	wrapper := dagTask(t, wf, "comp-for-loop-2", "succeed").Hooks.GetExitHook().Template
	assert.True(t, strings.HasSuffix(wrapper, "-group"), "succeed carries the aggregating wrapper, got %q", wrapper)

	forwarded := inputParameterRef(paramIterationIndexName)
	// The loop body hands the index to every hook it attaches.
	for _, task := range loopBody.DAG.Tasks {
		hook := task.Hooks.GetExitHook()
		if hook == nil {
			continue
		}
		arg := findParameter(hook.Arguments.Parameters, paramIterationIndexName)
		require.NotNil(t, arg, "hook on %q must forward iteration-index", task.Name)
		assert.Equal(t, forwarded, arg.Value.String(), "hook on %q", task.Name)
	}
	// Every exit-hook template, including the wrapper, declares the index and
	// passes it to the drivers and nested exit hooks it invokes.
	var drivers int
	for _, tmpl := range wf.Spec.Templates {
		if !strings.HasPrefix(tmpl.Name, "exit-hook-") {
			continue
		}
		require.NotNil(t, findParameter(tmpl.Inputs.Parameters, paramIterationIndexName),
			"template %q must declare iteration-index", tmpl.Name)
		for _, task := range tmpl.DAG.Tasks {
			if task.Template != "system-container-driver" && !strings.HasPrefix(task.Template, "exit-hook-") {
				continue
			}
			if task.Template == "system-container-driver" {
				drivers++
			}
			arg := findParameter(task.Arguments.Parameters, paramIterationIndexName)
			require.NotNil(t, arg, "template %q task %q must receive iteration-index", tmpl.Name, task.Name)
			assert.Equal(t, forwarded, arg.Value.String(), "template %q task %q", tmpl.Name, task.Name)
		}
	}
	assert.Equal(t, 3, drivers, "each of the three cleanup tasks has one driver")
}

func inputParameterRef(name string) string {
	return "{{inputs.parameters." + name + "}}"
}

func dagTemplate(t *testing.T, wf *wfapi.Workflow, name string) wfapi.Template {
	t.Helper()
	for _, tmpl := range wf.Spec.Templates {
		if tmpl.Name == name {
			require.NotNil(t, tmpl.DAG, "template %q is not a DAG", name)
			return tmpl
		}
	}
	t.Fatalf("template %q not found", name)
	return wfapi.Template{}
}

// assertNoDuplicateTaskNames checks that every DAG template names each of its
// tasks once. Argo validation rejects a workflow that repeats a task name.
func assertNoDuplicateTaskNames(t *testing.T, wf *wfapi.Workflow) {
	t.Helper()
	for _, tmpl := range wf.Spec.Templates {
		if tmpl.DAG == nil {
			continue
		}
		seen := map[string]bool{}
		for _, task := range tmpl.DAG.Tasks {
			assert.False(t, seen[task.Name],
				"template %q names task %q more than once", tmpl.Name, task.Name)
			seen[task.Name] = true
		}
	}
}

// An exit task may legitimately be named "<upstream>-group", which collides
// with the name of the wrapper that aggregates several exit tasks sharing that
// upstream. The wrapper must pick another name rather than fail compilation.
func TestSharedUpstreamWrapperAvoidsExitTemplateName(t *testing.T) {
	wf := compileExitHookPipeline(t,
		[]string{"produce"},
		[]exitTask{
			{name: "cleanup", deps: []string{"produce"}},
			{name: "produce-group", deps: []string{"produce"}},
		},
		true,
	)

	assert.Empty(t, unreachableTemplates(wf),
		"both exit hooks must stay reachable through the aggregating wrapper")
	assertNoDuplicateTaskNames(t, wf)
	for _, name := range []string{"exit-hook-root-cleanup", "exit-hook-root-produce-group"} {
		invocations := exitHookInvocations(wf)[name]
		assert.Len(t, invocations, 1, "%q must run exactly once, invoked from %v", name, invocations)
	}
}

// A pipeline may already contain tasks named "<exit task>-upstream-gate" or
// "-upstream-status", which are the names used for the synthetic tasks that
// gate a multi-upstream exit task. The synthetic tasks must not collide.
func TestMultiUpstreamGateAvoidsExistingTaskNames(t *testing.T) {
	wf := compileExitHookPipeline(t,
		[]string{"produce", "produce-2", "cleanup-upstream-gate", "cleanup-upstream-status"},
		[]exitTask{{name: "cleanup", deps: []string{"produce", "produce-2"}}},
		true,
	)

	assertNoDuplicateTaskNames(t, wf)
	assert.Empty(t, unreachableTemplates(wf))
	invocations := exitHookInvocations(wf)["exit-hook-root-cleanup"]
	assert.Len(t, invocations, 1, "the exit task must run exactly once, invoked from %v", invocations)
}

// Argo rejects template and DAG task names longer than 128 characters. The
// wrapper and gate names are built by appending to user task names, so a name
// the compiler accepts for an ordinary exit hook must not push the generated
// names past that limit.
func TestGeneratedExitHookNamesStayWithinArgoLimit(t *testing.T) {
	const maxArgoNameLength = 128
	// Two 110-character producers that differ only in their last characters,
	// so their wrapper names can only stay distinct if shortening keeps them so.
	producerA := strings.Repeat("p", 108) + "-a"
	producerB := strings.Repeat("p", 108) + "-b"
	// The longest exit task name an ordinary "exit-hook-root-<name>" fits.
	longCleanup := strings.Repeat("c", maxArgoNameLength-len("exit-hook-root-"))

	wf := compileExitHookPipeline(t,
		[]string{producerA, producerB},
		[]exitTask{
			{name: "cleanup-a1", deps: []string{producerA}},
			{name: "cleanup-a2", deps: []string{producerA}},
			{name: "cleanup-b1", deps: []string{producerB}},
			{name: "cleanup-b2", deps: []string{producerB}},
			{name: longCleanup, deps: []string{producerA, producerB}},
		},
		true,
	)

	require.NoError(t, util.NewWorkflow(wf).Validate(false, false),
		"the compiled workflow must pass the Argo validation the API server runs")
	for _, tmpl := range wf.Spec.Templates {
		assert.LessOrEqual(t, len(tmpl.Name), maxArgoNameLength, "template name %q", tmpl.Name)
		if tmpl.DAG == nil {
			continue
		}
		for _, task := range tmpl.DAG.Tasks {
			assert.LessOrEqual(t, len(task.Name), maxArgoNameLength,
				"template %q task name %q", tmpl.Name, task.Name)
		}
	}
	assertNoDuplicateTaskNames(t, wf)
	assert.Empty(t, unreachableTemplates(wf))

	wrapperA := dagTask(t, wf, "root", producerA).Hooks.GetExitHook().Template
	wrapperB := dagTask(t, wf, "root", producerB).Hooks.GetExitHook().Template
	assert.NotEqual(t, wrapperA, wrapperB, "each producer needs its own wrapper")
	for _, name := range []string{
		"exit-hook-root-cleanup-a1", "exit-hook-root-cleanup-a2",
		"exit-hook-root-cleanup-b1", "exit-hook-root-cleanup-b2",
		"exit-hook-root-" + longCleanup,
	} {
		invocations := exitHookInvocations(wf)[name]
		assert.Len(t, invocations, 1, "%q must run exactly once, invoked from %v", name, invocations)
	}
	assert.True(t, strings.HasSuffix(wrapperA, "-group"), "wrapper %q keeps its tail", wrapperA)
	assert.True(t, strings.HasSuffix(wrapperB, "-group"), "wrapper %q keeps its tail", wrapperB)
	var gate, status string
	for _, task := range dagTemplate(t, wf, "root").DAG.Tasks {
		switch {
		case strings.HasSuffix(task.Name, "-upstream-gate"):
			gate = task.Name
		case strings.HasSuffix(task.Name, "-upstream-status"):
			status = task.Name
		}
	}
	require.NotEmpty(t, gate, "a shortened gate task keeps its -upstream-gate tail")
	require.NotEmpty(t, status, "a shortened status task keeps its -upstream-status tail")
	assert.Equal(t, "exit-hook-root-"+longCleanup,
		dagTask(t, wf, "root", gate).Hooks.GetExitHook().Template)
	assert.ElementsMatch(t,
		[]string{"exit-hook-root-cleanup-a1", "exit-hook-root-cleanup-a2"},
		dagTaskTemplates(t, wf, wrapperA))
	assert.ElementsMatch(t,
		[]string{"exit-hook-root-cleanup-b1", "exit-hook-root-cleanup-b2"},
		dagTaskTemplates(t, wf, wrapperB))
}

// dagTaskTemplates returns the templates invoked by the tasks of a DAG template.
func dagTaskTemplates(t *testing.T, wf *wfapi.Workflow, name string) []string {
	t.Helper()
	var templates []string
	for _, task := range dagTemplate(t, wf, name).DAG.Tasks {
		templates = append(templates, task.Template)
	}
	return templates
}

// dependsReferences returns the task names a depends expression refers to.
func dependsReferences(expr string) []string {
	var refs []string
	for _, token := range strings.FieldsFunc(expr, func(r rune) bool {
		return r == ' ' || r == '(' || r == ')' || r == '&' || r == '|' || r == '!'
	}) {
		if name, _, found := strings.Cut(token, "."); found && name != "" {
			refs = append(refs, name)
		}
	}
	return refs
}

// assertDependsResolveWithinDAG checks that every depends reference names a
// task defined in the same DAG. Argo rejects a workflow whose depends names a
// task the DAG does not define.
func assertDependsResolveWithinDAG(t *testing.T, wf *wfapi.Workflow) {
	t.Helper()
	for _, tmpl := range wf.Spec.Templates {
		if tmpl.DAG == nil {
			continue
		}
		defined := map[string]bool{}
		for _, task := range tmpl.DAG.Tasks {
			defined[task.Name] = true
		}
		for _, task := range tmpl.DAG.Tasks {
			for _, ref := range dependsReferences(task.Depends) {
				assert.True(t, defined[ref],
					"template %q task %q depends on %q, which the template does not define: %q",
					tmpl.Name, task.Name, ref, task.Depends)
			}
		}
	}
}

// An exit task may depend on another exit task. Exit tasks are compiled into
// their own templates rather than tasks of the parent DAG, so the gate for a
// multi-upstream exit task must not emit a depends reference to one.
func TestChainedExitTasksKeepDependsResolvable(t *testing.T) {
	wf := compileExitHookPipeline(t,
		[]string{"produce", "other"},
		[]exitTask{
			{name: "first", deps: []string{"produce"}},
			{name: "second", deps: []string{"first", "other"}},
		},
		true,
	)

	assertDependsResolveWithinDAG(t, wf)
	assertNoDuplicateTaskNames(t, wf)

	// "second" is left with one dependency this DAG defines, so it keeps the
	// direct single-upstream shape and no gate is generated for it.
	assert.Equal(t, "exit-hook-root-second",
		dagTask(t, wf, "root", "other").Hooks.GetExitHook().Template)
	assert.Equal(t, "exit-hook-root-first",
		dagTask(t, wf, "root", "produce").Hooks.GetExitHook().Template)
	for _, task := range dagTemplate(t, wf, "root").DAG.Tasks {
		assert.NotContains(t, task.Name, "-upstream-gate",
			"no gate is needed once the exit-task dependency is dropped")
		assert.NotContains(t, task.Name, "-upstream-status")
	}

	// Both exit hooks still run exactly once.
	for _, name := range []string{"exit-hook-root-first", "exit-hook-root-second"} {
		assert.Len(t, exitHookInvocations(wf)[name], 1,
			"%q must run exactly once, invoked from %v", name, exitHookInvocations(wf)[name])
	}
	assert.Empty(t, unreachableTemplates(wf))
}

// exitTaskAfterSingleTaskIR is a pipeline whose print-uri task ignores the
// failure of its one upstream task, upstream, of component comp-upstream.
const exitTaskAfterSingleTaskIR = `
components:
  comp-upstream:
    executorLabel: exec-upstream
  comp-print-uri:
    executorLabel: exec-print-uri
deploymentSpec:
  executors:
    exec-upstream: %s
    exec-print-uri:
      container:
        command:
        - sh
        - -c
        - echo done
        image: alpine
pipelineInfo:
  name: exit-task-after-single-task
root:
  dag:
    tasks:
      upstream:
        componentRef:
          name: comp-upstream
        taskInfo:
          name: upstream
      print-uri:
        componentRef:
          name: comp-print-uri
        dependentTasks:
        - upstream
        taskInfo:
          name: print-uri
        triggerPolicy:
          strategy: ALL_UPSTREAM_TASKS_COMPLETED
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

// GH-16245. An upstream task that compiles to a single Argo task, an importer
// or a Kubernetes-only task such as CreatePVC, carries the exit hook of a task
// that ignores its failure, so that task runs after it.
func TestExitHookAttachedToSingleArgoTaskUpstreams(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	for name, executor := range map[string]string{
		"importer":   `{importer: {artifactUri: {constant: gs://bucket/dataset}, typeSchema: {schemaTitle: system.Dataset, schemaVersion: 0.0.1}}}`,
		"create pvc": `{container: {image: argostub/createpvc}}`,
	} {
		t.Run(name, func(t *testing.T) {
			templates := compileIRString(t, fmt.Sprintf(exitTaskAfterSingleTaskIR, executor))
			hooked := map[string]string{}
			for _, task := range templates["root"].DAG.Tasks {
				if hook, found := task.Hooks[wfapi.ExitLifecycleEvent]; found {
					hooked[task.Name] = hook.Template
				}
			}
			assert.Equal(t, map[string]string{"upstream": "exit-hook-root-print-uri"}, hooked)
		})
	}
}

// GH-16245. A task that ignores upstream failure but has no upstream task is
// not an exit task: there is nothing to hang its hook off, so it compiles as
// an ordinary task of its DAG and runs.
func TestIgnoreUpstreamFailureWithoutUpstreamRuns(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileIRString(t, `
components:
  comp-hello:
    executorLabel: exec-hello
deploymentSpec:
  executors:
    exec-hello:
      container:
        command: [sh, -c, echo hello]
        image: alpine
pipelineInfo:
  name: ignore-upstream-failure-without-upstream
root:
  dag:
    tasks:
      hello:
        componentRef:
          name: comp-hello
        taskInfo:
          name: hello
        triggerPolicy:
          strategy: ALL_UPSTREAM_TASKS_COMPLETED
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`)
	_, hookTemplate := templates["exit-hook-root-hello"]
	assert.False(t, hookTemplate, "a task with no upstream task must not compile to an exit hook")
	var rootTasks []string
	for _, task := range templates["root"].DAG.Tasks {
		rootTasks = append(rootTasks, task.Name)
	}
	assert.ElementsMatch(t, []string{"hello-driver", "hello"}, rootTasks)
}
