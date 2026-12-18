// Copyright 2021-2023 The Kubeflow Authors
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
package argocompiler

import (
	"fmt"
	"sort"
	"strings"

	wfapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/compiler"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func (c *workflowCompiler) DAG(name string, componentSpec *pipelinespec.ComponentSpec, dagSpec *pipelinespec.DagSpec) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("compiling DAG %q: %w", name, err)
		}
	}()
	err = addImplicitDependencies(dagSpec)
	if err != nil {
		return err
	}
	tasks := dagSpec.GetTasks()
	// Iterate through tasks in deterministic order to facilitate testing.
	// Note, order doesn't affect compiler with real effect right now.
	// In the future, we may consider using topology sort when building local
	// executor that runs on pipeline spec directly.
	keys := make([]string, 0, len(tasks))
	for key := range tasks {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, taskName := range keys {
		kfpTask := tasks[taskName]
		if kfpTask.GetParameterIterator() != nil && kfpTask.GetArtifactIterator() != nil {
			return fmt.Errorf("invalid task %q: parameterIterator and artifactIterator cannot be specified at the same time", taskName)
		}
		if kfpTask.GetArtifactIterator() != nil {
			return fmt.Errorf("artifact iterator not implemented yet")
		}
	}

	hooks, err := planExitHooks(name, dagSpec, keys)
	if err != nil {
		return err
	}
	// Hook template names are built from the DAG's and its tasks' names, which can spell the name of another
	// template, so make each one unique before any task refers to it.
	reserved := map[string]bool{}
	for _, hook := range hooks.templates {
		reserved[hook.name] = true
	}
	for i := range hooks.templates {
		planned := hooks.templates[i].name
		delete(reserved, planned)
		unique := c.unusedTemplateName(planned, reserved)
		reserved[unique] = true
		if unique == planned {
			continue
		}
		hooks.templates[i].name = unique
		for taskName, hookName := range hooks.anchoredOn {
			if hookName == planned {
				hooks.anchoredOn[taskName] = unique
			}
		}
		if hooks.afterBody == planned {
			hooks.afterBody = unique
		}
	}

	// Exit hook templates come first, in the order of their first task, so that a DAG with one exit task per upstream
	// task compiles as it always has.
	for _, hook := range hooks.templates {
		var hookTasks []wfapi.DAGTask
		for _, taskName := range hook.tasks {
			compiled, err := c.task(taskName, tasks[taskName], taskInputs{
				parentDagID:  inputParameter(paramParentDagTaskID),
				exitTemplate: hooks.anchoredOn[taskName],
			})
			if err != nil {
				return err
			}
			hookTasks = append(hookTasks, compiled...)
		}
		exitDag := &wfapi.Template{
			Inputs: wfapi.Inputs{
				Parameters: []wfapi.Parameter{
					{Name: paramParentDagTaskID},
				},
			},
			DAG: &wfapi.DAGTemplate{
				Tasks: hookTasks,
			},
		}
		if _, err := c.addTemplate(exitDag, hook.name); err != nil {
			return fmt.Errorf("DAG: %w", err)
		}
	}

	dag := &wfapi.Template{
		Inputs: wfapi.Inputs{
			Parameters: []wfapi.Parameter{
				{Name: paramParentDagTaskID},
			},
		},
		DAG: &wfapi.DAGTemplate{},
	}

	for _, taskName := range keys {
		if hooks.exitTask[taskName] {
			continue
		}
		compiled, err := c.task(
			taskName, tasks[taskName], taskInputs{parentDagID: inputParameter(paramParentDagTaskID), exitTemplate: hooks.anchoredOn[taskName]},
		)
		if err != nil {
			return err
		}
		dag.DAG.Tasks = append(dag.DAG.Tasks, compiled...)
	}

	// The compilation should fail before this point, but add it as an extra precaution to guard against an orphaned
	// exit task.
	if len(dag.DAG.Tasks) == 0 {
		return fmt.Errorf("DAG %s must contain one or more non-exit tasks", name)
	}

	if hooks.afterBody == "" {
		if _, err := c.addTemplate(dag, name); err != nil {
			return fmt.Errorf("DAG: %w", err)
		}
	} else {
		// The DAG's tasks run in a body template, and the exit tasks that wait for more than one upstream task, or
		// for a loop, run in the exit hook of the body's task. The hook runs once, after every task of the body has
		// finished, and its outcome does not change the DAG's phase: a failed upstream task still fails the run.
		bodyName, err := c.addTemplate(dag, c.unusedTemplateName(name+"-body", nil))
		if err != nil {
			return fmt.Errorf("DAG: %w", err)
		}
		body := wfapi.DAGTask{
			Name:     "body",
			Template: bodyName,
			Arguments: wfapi.Arguments{Parameters: []wfapi.Parameter{
				{Name: paramParentDagTaskID, Value: wfapi.AnyStringPtr(inputParameter(paramParentDagTaskID))},
			}},
		}
		addExitTask(&body, hooks.afterBody, inputParameter(paramParentDagTaskID))
		wrapper := &wfapi.Template{
			Inputs: wfapi.Inputs{
				Parameters: []wfapi.Parameter{
					{Name: paramParentDagTaskID},
				},
			},
			DAG: &wfapi.DAGTemplate{Tasks: []wfapi.DAGTask{body}},
		}
		if _, err := c.addTemplate(wrapper, name); err != nil {
			return fmt.Errorf("DAG: %w", err)
		}
	}
	if name == compiler.RootComponentName {
		// Create template for entrypoint
		// TODO(Bobgy): consider moving the logic below into c.task()
		// runtime config is input to the entire pipeline (root DAG)
		runtimeConfig := c.job.GetRuntimeConfig()
		driverTaskName := name + "-driver"
		driver, driverOutputs, err := c.dagDriverTask(driverTaskName, dagDriverInputs{
			runtimeConfig: runtimeConfig,
		})
		if err != nil {
			return err
		}
		dag := c.dagTask("root", name, dagInputs{
			parentTaskID: driverOutputs.taskID,
		})
		dag.Depends = depends([]string{driverTaskName})
		entrypoint := &wfapi.Template{
			Name: tmplEntrypoint,
			DAG: &wfapi.DAGTemplate{
				Tasks: []wfapi.DAGTask{*driver, *dag},
			},
		}
		_, err = c.addTemplate(entrypoint, tmplEntrypoint)
		if err != nil {
			return err
		}
	}
	return nil
}

// exitHookTemplate is a template of exit tasks that run in the exit lifecycle hook of one Argo task.
type exitHookTemplate struct {
	name  string
	tasks []string
}

// exitHookPlan says where the exit tasks of a DAG run. An exit task is a task with the ALL_UPSTREAM_TASKS_COMPLETED
// trigger strategy and at least one upstream task: it runs once all of them have finished, whatever their outcome.
type exitHookPlan struct {
	// exitTask holds the exit tasks, which are compiled into exit hook templates and not into the DAG itself.
	exitTask map[string]bool
	// anchoredOn maps a task to the exit hook template that runs when it finishes.
	anchoredOn map[string]string
	// afterBody is the exit hook template that runs when all other tasks of the DAG have finished, or "".
	afterBody string
	templates []exitHookTemplate
}

// unusedTemplateName returns base, or base with the first numeric suffix that makes it unused, so that a template the
// compiler adds cannot take the name of another template, of a component (templates take their component's name),
// whether that component has been compiled yet or not, or of one of the reserved names.
func (c *workflowCompiler) unusedTemplateName(base string, reserved map[string]bool) string {
	taken := func(name string) bool {
		if _, found := c.templates[name]; found {
			return true
		}
		if _, found := c.spec.GetComponents()[name]; found {
			return true
		}
		return reserved[name]
	}
	name := base
	for suffix := 2; taken(name); suffix++ {
		name = fmt.Sprintf("%s-%d", base, suffix)
	}
	return name
}

// planExitHooks decides which Argo task each exit task of a DAG is a lifecycle hook of. An exit lifecycle hook is
// used rather than a dependency that accepts every outcome, because Argo treats a failure that a dependent task accepts
// as handled, and the run would then succeed.
//
// An exit task with exactly one upstream task runs in the hook of that task, as soon as it finishes. Exit tasks that
// share that upstream task share its hook template, since an Argo task has a single exit hook. An exit task that waits
// for several upstream tasks, or for a loop, cannot run in the hook of any one of them: a hook runs when its own task
// finishes, and a loop task's hook would run once per iteration. Such exit tasks run in the hook of the DAG's body,
// once every other task of the DAG has finished.
func planExitHooks(dagName string, dagSpec *pipelinespec.DagSpec, sortedTaskNames []string) (*exitHookPlan, error) {
	tasks := dagSpec.GetTasks()
	plan := &exitHookPlan{exitTask: map[string]bool{}, anchoredOn: map[string]string{}}
	for _, taskName := range sortedTaskNames {
		task := tasks[taskName]
		if task.GetTriggerPolicy().GetStrategy() == pipelinespec.PipelineTaskSpec_TriggerPolicy_ALL_UPSTREAM_TASKS_COMPLETED &&
			len(task.GetDependentTasks()) > 0 {
			plan.exitTask[taskName] = true
		}
	}

	byAnchor := map[string]*exitHookTemplate{}
	// Upstream tasks with a hook, in the order of their first exit task.
	var anchors []string
	var afterBody []string
	for _, taskName := range sortedTaskNames {
		if !plan.exitTask[taskName] {
			continue
		}
		deps := tasks[taskName].GetDependentTasks()
		if len(deps) == 1 {
			upstream, found := tasks[deps[0]]
			if !found {
				return nil, fmt.Errorf("task %q depends on task %q, which is not in DAG %q", taskName, deps[0], dagName)
			}
			if upstream.GetParameterIterator() == nil && upstream.GetArtifactIterator() == nil {
				hook, found := byAnchor[deps[0]]
				if !found {
					// Named after the first exit task, as it was when each upstream task had at most one.
					hook = &exitHookTemplate{name: fmt.Sprintf("exit-hook-%s-%s", dagName, taskName)}
					byAnchor[deps[0]] = hook
					anchors = append(anchors, deps[0])
				}
				hook.tasks = append(hook.tasks, taskName)
				continue
			}
		}
		for _, dep := range deps {
			if plan.exitTask[dep] {
				return nil, fmt.Errorf("task %q runs after all of its upstream tasks %v have finished, which include exit task %q. This is only supported when the exit task is its only upstream task. Make %q depend on the tasks before %q instead",
					taskName, deps, dep, taskName, dep)
			}
		}
		afterBody = append(afterBody, taskName)
	}

	for _, anchor := range anchors {
		plan.templates = append(plan.templates, *byAnchor[anchor])
		plan.anchoredOn[anchor] = byAnchor[anchor].name
	}
	if len(afterBody) > 0 {
		plan.afterBody = fmt.Sprintf("exit-hook-%s", dagName)
		plan.templates = append(plan.templates, exitHookTemplate{name: plan.afterBody, tasks: afterBody})
	}
	return plan, nil
}

type dagInputs struct {
	// placeholder for parent DAG task ID
	parentTaskID string
	// if provided along with exitTemplate, this will be provided as the parent-dag-id input to the Argo Workflow exit
	// lifecycle hook.
	hookParentDagID string
	// this will be provided as the parent-dag-id input to the Argo Workflow exit lifecycle hook.
	exitTemplate string
	condition    string
}

// dagTask generates task for a DAG component.
// name: task name
// componentName: DAG component name
func (c *workflowCompiler) dagTask(name string, componentName string, inputs dagInputs) *wfapi.DAGTask {
	task := &wfapi.DAGTask{
		Name:     name,
		Template: c.templateName(componentName),
		Arguments: wfapi.Arguments{Parameters: []wfapi.Parameter{
			{Name: paramParentDagTaskID, Value: wfapi.AnyStringPtr(inputs.parentTaskID)},
			{Name: paramCondition, Value: wfapi.AnyStringPtr(inputs.condition)},
		}},
	}

	addExitTask(task, inputs.exitTemplate, inputs.hookParentDagID)

	return task
}

type taskInputs struct {
	parentDagID    string
	iterationIndex string
	// if provided, this will be the template the Argo Workflow exit lifecycle hook will execute.
	exitTemplate string
}

// parentTaskID: placeholder for parent DAG task ID
func (c *workflowCompiler) task(name string, task *pipelinespec.PipelineTaskSpec, inputs taskInputs) (tasks []wfapi.DAGTask, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("compiling task %q: %w", name, err)
		}
	}()
	componentName := task.GetComponentRef().GetName()
	componentSpec, found := c.spec.Components[componentName]
	if !found {
		return nil, fmt.Errorf("component spec for %q not found", componentName)
	}
	// For iterator task, we need to use argo withSequence to iterate.
	isIteratorTask := inputs.iterationIndex == "" &&
		(task.GetParameterIterator() != nil || task.GetArtifactIterator() != nil)
	if isIteratorTask {
		return c.iteratorTask(name, task, inputs.parentDagID)
	}
	switch impl := componentSpec.GetImplementation().(type) {
	case *pipelinespec.ComponentSpec_Dag:
		driverTaskName := name + "-driver"
		driver, driverOutputs, err := c.dagDriverTask(driverTaskName, dagDriverInputs{
			parentTaskID:   inputs.parentDagID,
			iterationIndex: inputs.iterationIndex,
			taskName:       name,
		})
		if err != nil {
			return nil, err
		}
		// iterations belong to a sub-DAG, no need to add dependent tasks
		// Also skip adding dependencies when it's an exit hook
		if inputs.iterationIndex == "" && task.GetTriggerPolicy().GetStrategy().String() != "ALL_UPSTREAM_TASKS_COMPLETED" {
			driver.Depends = depends(task.GetDependentTasks())
		}
		dag := c.dagTask(name, componentName, dagInputs{
			parentTaskID:    driverOutputs.taskID,
			exitTemplate:    inputs.exitTemplate,
			hookParentDagID: inputs.parentDagID,
			condition:       driverOutputs.condition,
		})
		dag.Depends = depends([]string{driverTaskName})
		if task.GetTriggerPolicy().GetCondition() != "" {
			dag.When = driverOutputs.condition + " != false"
		}
		return []wfapi.DAGTask{*driver, *dag}, nil
	case *pipelinespec.ComponentSpec_ExecutorLabel:
		executor, found := c.executors[impl.ExecutorLabel]
		if !found {
			return nil, fmt.Errorf("executor with label %q not found", impl.ExecutorLabel)
		}
		switch e := executor.GetSpec().(type) {
		case *pipelinespec.PipelineDeploymentConfig_ExecutorSpec_Container:
			driverTaskName := name + "-driver"
			// The following call will return an empty string for tasks without kubernetes-specific annotation.
			kubernetesConfigPlaceholder, _ := c.useKubernetesImpl(componentName)
			driver, driverOutputs, err := c.containerDriverTask(driverTaskName, containerDriverInputs{
				parentDagID:      inputs.parentDagID,
				iterationIndex:   inputs.iterationIndex,
				kubernetesConfig: kubernetesConfigPlaceholder,
				taskName:         name,
			})
			if err != nil {
				return nil, err
			}
			if task.GetTriggerPolicy().GetCondition() == "" {
				driverOutputs.condition = ""
			}
			// iterations belong to a sub-DAG, no need to add dependent tasks
			// Also skip adding dependencies when it's an exit hook
			if inputs.iterationIndex == "" && task.GetTriggerPolicy().GetStrategy().String() != "ALL_UPSTREAM_TASKS_COMPLETED" {
				driver.Depends = depends(task.GetDependentTasks())
			}

			// When using a dummy image, this means this task is for Kubernetes configs.
			// In this case skip executor(launcher).
			if dummyImages[e.Container.GetImage()] {
				driver.Name = name
				addExitTask(driver, inputs.exitTemplate, inputs.parentDagID)
				return []wfapi.DAGTask{*driver}, nil
			}
			executor, err := c.containerExecutorTask(name, containerExecutorInputs{
				podSpecPatch:    driverOutputs.podSpecPatch,
				cachedDecision:  driverOutputs.cached,
				condition:       driverOutputs.condition,
				exitTemplate:    inputs.exitTemplate,
				hookParentDagID: inputs.parentDagID,
			}, task)
			if err != nil {
				return nil, fmt.Errorf("error creating executor for %q: %v", name, err)
			}
			executor.Depends = depends([]string{driverTaskName})
			return []wfapi.DAGTask{*driver, *executor}, nil
		case *pipelinespec.PipelineDeploymentConfig_ExecutorSpec_Importer:
			if task.GetTriggerPolicy().GetCondition() != "" {
				// Note, because importer task has only one container which runs both the driver and importer,
				// it's impossible to add a when condition based on driver outputs.
				return nil, fmt.Errorf("triggerPolicy.condition on importer task is not supported")
			}
			importer, err := c.importerTask(name, task, name, inputs.parentDagID, e.Importer.GetDownloadToWorkspace())
			if err != nil {
				return nil, err
			}
			addExitTask(importer, inputs.exitTemplate, inputs.parentDagID)
			return []wfapi.DAGTask{*importer}, nil
		case *pipelinespec.PipelineDeploymentConfig_ExecutorSpec_Resolver:
			return nil, fmt.Errorf("resolver executors not implemented")
		case *pipelinespec.PipelineDeploymentConfig_ExecutorSpec_CustomJob:
			return nil, fmt.Errorf("custom job executors is Google Cloud only, it's not supported")
		default:
			return nil, fmt.Errorf("unknown executor spec type: %T", e)
		}
	default:
		return nil, fmt.Errorf("unsupported component implementation kind: %T", impl)
	}
}

func (c *workflowCompiler) iteratorTask(name string, task *pipelinespec.PipelineTaskSpec, parentDagID string) (tasks []wfapi.DAGTask, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("iterator task: %w", err)
		}
	}()
	componentName := task.GetComponentRef().GetName()
	// Set up Loop Control Template
	iteratorTasks, err := c.iterationItemTask("iteration", task, parentDagID, name)
	if err != nil {
		return nil, err
	}
	loopTmpl := &wfapi.Template{
		Inputs: wfapi.Inputs{
			Parameters: []wfapi.Parameter{
				{Name: paramParentDagTaskID},
			},
		},
		DAG: &wfapi.DAGTemplate{
			Tasks: iteratorTasks,
		},
	}
	parallelismLimit := int64(task.GetIteratorPolicy().GetParallelismLimit())
	if parallelismLimit > 0 {
		loopTmpl.Parallelism = &parallelismLimit
	}

	loopTmplName, err := c.addTemplate(loopTmpl, fmt.Sprintf("%s-%s-iterator", componentName, name))
	if err != nil {
		return nil, err
	}

	tasks = []wfapi.DAGTask{
		{
			Name:     name,
			Template: loopTmplName,
			Depends:  depends(task.GetDependentTasks()),
			Arguments: wfapi.Arguments{
				Parameters: []wfapi.Parameter{
					{
						Name:  paramParentDagTaskID,
						Value: wfapi.AnyStringPtr(parentDagID),
					},
				},
			},
		},
	}
	return tasks, nil
}

func (c *workflowCompiler) iterationItemTask(name string, task *pipelinespec.PipelineTaskSpec, parentDagID string, taskName string) (tasks []wfapi.DAGTask, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("iterationItem task: %w", err)
		}
	}()
	componentName := task.GetComponentRef().GetName()
	// Set up Iteration (Single  Task) Template
	driverArgoName := name + "-driver"
	driverInputs := dagDriverInputs{
		parentTaskID: parentDagID,
		taskName:     taskName, // Pass the task key for proper input resolution
	}
	driver, driverOutputs, err := c.dagDriverTask(driverArgoName, driverInputs)
	if err != nil {
		return nil, err
	}

	iterationCount := intstr.FromString(driverOutputs.iterationCount)

	if err := c.propagateIterationIndexToNestedDAGTemplates(componentName, map[string]bool{}); err != nil {
		return nil, err
	}

	when := ""
	if task.GetTriggerPolicy().GetCondition() != "" {
		when = driverOutputs.condition + " != false"
	}

	iteratorTasks := []wfapi.DAGTask{
		*driver,
		{
			Name:     name + "-iterations",
			Template: componentName,
			Depends:  depends([]string{driverArgoName}),
			When:     when,
			Arguments: wfapi.Arguments{
				Parameters: []wfapi.Parameter{{
					Name:  paramParentDagTaskID,
					Value: wfapi.AnyStringPtr(driverOutputs.taskID),
				}, {
					Name:  paramIterationIndex,
					Value: wfapi.AnyStringPtr(loopItem()),
				}},
			},
			WithSequence: &wfapi.Sequence{Count: &iterationCount},
		},
	}
	return iteratorTasks, nil
}

// Nested DAGs inside a loop iteration still resolve inputs relative to that iteration,
// so we must thread iteration-index through every nested DAG/driver boundary, not just the outer loop body.
func (c *workflowCompiler) propagateIterationIndexToNestedDAGTemplates(templateName string, visited map[string]bool) error {
	if visited[templateName] {
		return nil
	}
	visited[templateName] = true

	template, ok := c.templates[templateName]
	if !ok || template == nil || template.DAG == nil {
		return nil
	}

	template.Inputs.Parameters = appendParameterIfMissing(template.Inputs.Parameters, wfapi.Parameter{
		Name:    paramIterationIndex,
		Default: wfapi.AnyStringPtr("-1"),
	})

	for i := range template.DAG.Tasks {
		task := &template.DAG.Tasks[i]
		childTemplate, childExists := c.templates[task.Template]
		shouldPropagate := childExists && childTemplate != nil && childTemplate.DAG != nil

		switch task.Template {
		case "system-dag-driver", "system-container-driver", "system-importer", "system-importer-workspace":
			shouldPropagate = true
		}

		if shouldPropagate {
			task.Arguments.Parameters = appendParameterIfMissing(task.Arguments.Parameters, wfapi.Parameter{
				Name:  paramIterationIndex,
				Value: wfapi.AnyStringPtr(inputParameter(paramIterationIndex)),
			})
		}

		if childExists && childTemplate != nil && childTemplate.DAG != nil {
			if err := c.propagateIterationIndexToNestedDAGTemplates(task.Template, visited); err != nil {
				return err
			}
		}

		// Exit lifecycle hooks are only reachable through task.Hooks, never through
		// DAG.Tasks, so the loop above does not see them. A hook attached inside a
		// loop body runs once per iteration and its driver resolves inputs relative
		// to that iteration, so it needs the same iteration-index as its sibling
		// tasks. Without it the driver falls back to its "-1" default and resolves
		// against the wrong iteration.
		for event, hook := range task.Hooks {
			hookTemplate, hookExists := c.templates[hook.Template]
			if !hookExists || hookTemplate == nil || hookTemplate.DAG == nil {
				continue
			}
			hook.Arguments.Parameters = appendParameterIfMissing(hook.Arguments.Parameters, wfapi.Parameter{
				Name:  paramIterationIndex,
				Value: wfapi.AnyStringPtr(inputParameter(paramIterationIndex)),
			})
			task.Hooks[event] = hook
			if err := c.propagateIterationIndexToNestedDAGTemplates(hook.Template, visited); err != nil {
				return err
			}
		}
	}

	c.syncTemplate(templateName)
	return nil
}

func appendParameterIfMissing(params []wfapi.Parameter, param wfapi.Parameter) []wfapi.Parameter {
	for _, existing := range params {
		if existing.Name == param.Name {
			return params
		}
	}
	return append(params, param)
}

type dagDriverOutputs struct {
	taskID         string
	iterationCount string // only returned for iterator DAG drivers
	condition      string // if false, the DAG is skipped
}

type dagDriverInputs struct {
	parentTaskID   string                                  // parent DAG Task ID. optional, the root DAG does not have parent
	taskName       string                                  // optional, the name of the task, used for input resolving
	runtimeConfig  *pipelinespec.PipelineJob_RuntimeConfig // optional, only root DAG needs this
	iterationIndex string                                  // optional, iterator passes iteration index to iteration tasks
}

func (c *workflowCompiler) dagDriverTask(name string, inputs dagDriverInputs) (*wfapi.DAGTask, *dagDriverOutputs, error) {
	params := []wfapi.Parameter{}
	if inputs.iterationIndex != "" {
		params = append(params, wfapi.Parameter{
			Name:  paramIterationIndex,
			Value: wfapi.AnyStringPtr(inputs.iterationIndex),
		})
	}
	if inputs.parentTaskID != "" {
		params = append(params, wfapi.Parameter{
			Name:  paramParentDagTaskID,
			Value: wfapi.AnyStringPtr(inputs.parentTaskID),
		})
	}
	if inputs.runtimeConfig != nil {
		runtimeConfigJson, err := stablyMarshalJSON(inputs.runtimeConfig)
		if err != nil {
			return nil, nil, fmt.Errorf("dagDriverTask: marshaling runtime config to proto JSON failed: %w", err)
		}
		params = append(params, wfapi.Parameter{
			Name:  paramRuntimeConfig,
			Value: wfapi.AnyStringPtr(runtimeConfigJson),
		}, wfapi.Parameter{
			Name:  paramDriverType,
			Value: wfapi.AnyStringPtr("ROOT_DAG"),
		})
	}
	if inputs.taskName != "" {
		params = append(params, wfapi.Parameter{
			Name:  paramTaskName,
			Value: wfapi.AnyStringPtr(inputs.taskName),
		})
	}
	dagTemplate, err := c.addDAGDriverTemplate()
	if err != nil {
		return nil, nil, err
	}
	t := &wfapi.DAGTask{
		Name:     name,
		Template: dagTemplate,
		Arguments: wfapi.Arguments{
			Parameters: params,
		},
	}
	return t, &dagDriverOutputs{
		taskID:         taskOutputParameter(name, paramTaskID),
		iterationCount: taskOutputParameter(name, paramIterationCount),
		condition:      taskOutputParameter(name, paramCondition),
	}, nil
}

// Create the Argo Workflow executor plugin template for the dag driver.
// See https://argo-workflows.readthedocs.io/en/latest/executor_plugins/
func (c *workflowCompiler) addDAGDriverTemplate() (string, error) {
	name := "system-dag-driver"
	_, ok := c.templates[name]
	if ok {
		return name, nil
	}

	args := c.driverPluginArgs(inputValue(paramDriverType))
	args["runtime_config"] = inputValue(paramRuntimeConfig)

	dagPlugin, err := driverPlugin(args)
	if err != nil {
		return "", err
	}

	t := &wfapi.Template{
		Name: name,
		Inputs: wfapi.Inputs{
			Parameters: []wfapi.Parameter{
				{Name: paramRuntimeConfig, Default: wfapi.AnyStringPtr("")},
				{Name: paramTaskName, Default: wfapi.AnyStringPtr("")},
				{Name: paramParentDagTaskID, Default: wfapi.AnyStringPtr("")},
				{Name: paramIterationIndex, Default: wfapi.AnyStringPtr("-1")},
				{Name: paramDriverType, Default: wfapi.AnyStringPtr("DAG")},
			},
		},
		Outputs: wfapi.Outputs{
			Parameters: []wfapi.Parameter{
				{Name: paramTaskID, ValueFrom: &wfapi.ValueFrom{JSONPath: "$.task-id"}},
				{Name: paramIterationCount, ValueFrom: &wfapi.ValueFrom{JSONPath: "$.iteration-count", Default: wfapi.AnyStringPtr("0")}},
				{Name: paramCondition, ValueFrom: &wfapi.ValueFrom{JSONPath: "$.condition", Default: wfapi.AnyStringPtr("true")}},
			},
		},
		Plugin: dagPlugin,
	}

	c.templates[name] = t
	c.wf.Spec.Templates = append(c.wf.Spec.Templates, *t)
	return name, nil
}

func addImplicitDependencies(dagSpec *pipelinespec.DagSpec) error {
	for _, task := range dagSpec.GetTasks() {
		wrap := func(err error) error {
			return fmt.Errorf("failed to add implicit deps: %w", err)
		}
		addDep := func(producer string) error {
			if _, ok := dagSpec.GetTasks()[producer]; !ok {
				return fmt.Errorf("unknown producer task %q in DAG", producer)
			}
			if task.DependentTasks == nil {
				task.DependentTasks = make([]string, 0)
			}
			// add the dependency if it's not already added
			found := false
			for _, dep := range task.DependentTasks {
				if dep == producer {
					found = true
					break
				}
			}
			if !found {
				task.DependentTasks = append(task.DependentTasks, producer)
			}
			return nil
		}
		addParameterInputDeps := func(input *pipelinespec.TaskInputsSpec_InputParameterSpec) error {
			switch input.GetKind().(type) {
			case *pipelinespec.TaskInputsSpec_InputParameterSpec_TaskOutputParameter:
				if err := addDep(input.GetTaskOutputParameter().GetProducerTask()); err != nil {
					return err
				}
			case *pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterList:
				for _, item := range input.GetParameterList().GetItems() {
					if item.GetTaskOutputParameter() == nil {
						continue
					}
					if err := addDep(item.GetTaskOutputParameter().GetProducerTask()); err != nil {
						return err
					}
				}
			default:
				// other parameter input types do not introduce implicit dependencies
			}
			return nil
		}
		for _, input := range task.GetInputs().GetParameters() {
			if err := addParameterInputDeps(input); err != nil {
				return wrap(err)
			}
		}

		addArtifactInputDeps := func(input *pipelinespec.TaskInputsSpec_InputArtifactSpec) error {
			switch input.GetKind().(type) {
			case *pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact:
				if err := addDep(input.GetTaskOutputArtifact().GetProducerTask()); err != nil {
					return err
				}
			case *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList:
				for _, item := range input.GetArtifactList().GetItems() {
					if item.GetTaskOutputArtifact() == nil {
						continue
					}
					if err := addDep(item.GetTaskOutputArtifact().GetProducerTask()); err != nil {
						return err
					}
				}
			default:
				// other artifact input types do not introduce implicit dependencies
			}
			return nil
		}
		for _, input := range task.GetInputs().GetArtifacts() {
			if err := addArtifactInputDeps(input); err != nil {
				return wrap(err)
			}
		}
		// Dependencies are collected by iterating input maps, whose order is not
		// deterministic in Go. Sort so the compiled output is stable across runs;
		// dependentTasks is a set, so ordering is semantically irrelevant.
		sort.Strings(task.DependentTasks)
	}
	return nil
}

// depends builds an enhanced depends string for argo.
// Argo DAG normal dependencies run even when upstream tasks are skipped, which
// is not what we want. Using enhanced depends, we can be strict that upstream
// tasks must be succeeded.
// https://argoproj.github.io/argo-workflows/enhanced-depends-logic/
func depends(deps []string) string {
	if len(deps) == 0 {
		return ""
	}
	var builder strings.Builder
	for index, dep := range deps {
		if index > 0 {
			builder.WriteString(" && ")
		}
		builder.WriteString(dep)
		builder.WriteString(".Succeeded")
	}
	return builder.String()
}

func (c *workflowCompiler) syncTemplate(name string) {
	t, ok := c.templates[name]
	if !ok || t == nil {
		return
	}
	for i := range c.wf.Spec.Templates {
		if c.wf.Spec.Templates[i].Name == name {
			c.wf.Spec.Templates[i] = *t
			return
		}
	}
	// Not found: append it.
	c.wf.Spec.Templates = append(c.wf.Spec.Templates, *t)
}
