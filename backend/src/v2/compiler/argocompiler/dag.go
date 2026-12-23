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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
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

	// An upstream task may be named by more than one exit task, and a single
	// exit task may name more than one upstream task. Both are many-to-one, so
	// the templates are collected per upstream rather than overwritten.
	taskToExitTemplates := map[string][]string{}
	// Exit tasks naming several upstream tasks cannot be hooked onto each of
	// them, or the hook runs once per upstream. They are gated instead.
	var gatedExitTasks []gatedExitTask

	// First process exit tasks since those need to be set as lifecycle hooks on the exit handler sub DAG.
	for _, taskName := range keys {
		kfpTask := dagSpec.GetTasks()[taskName]
		if kfpTask.GetParameterIterator() != nil && kfpTask.GetArtifactIterator() != nil {
			return fmt.Errorf("invalid task %q: parameterIterator and artifactIterator cannot be specified at the same time", taskName)
		}
		if kfpTask.GetArtifactIterator() != nil {
			return fmt.Errorf("artifact iterator not implemented yet")
		}

		if !isExitTask(kfpTask) {
			// Skip tasks that aren't exit tasks.
			continue
		}

		tasks, err := c.task(taskName, kfpTask, taskInputs{
			parentDagID: inputParameter(paramParentDagTaskID),
		})
		if err != nil {
			return err
		}

		// Generate the template name in the format of "exit-hook-<DAG name>-<task name>"
		// (e.g. exit-hook-root-print-op).
		name := fmt.Sprintf("exit-hook-%s-%s", name, taskName)

		// Exit tasks are compiled into their own templates rather than tasks of
		// this DAG, so a dependency on one cannot be named from here. Argo
		// rejects a depends expression that names a task the DAG does not
		// define, so drop those dependencies, which is what happened before
		// they could reach a depends expression at all.
		deps := dagLocalDeps(dagSpec, kfpTask.GetDependentTasks())

		if len(deps) > 1 {
			// Argo evaluates an exit hook once per task it is attached to, so
			// attaching this template to every upstream task would run the exit
			// task once per upstream. Gate it on all of them instead.
			gatedExitTasks = append(gatedExitTasks, gatedExitTask{
				taskName: taskName,
				template: name,
				deps:     deps,
			})
		} else {
			for _, dep := range deps {
				taskToExitTemplates[dep] = append(taskToExitTemplates[dep], name)
			}
		}

		exitDag := &wfapi.Template{
			Name: name,
			Inputs: wfapi.Inputs{
				Parameters: []wfapi.Parameter{
					{Name: paramParentDagTaskID},
				},
			},
			DAG: &wfapi.DAGTemplate{
				Tasks: tasks,
			},
		}

		_, err = c.addTemplate(exitDag, name)
		if err != nil {
			return fmt.Errorf("DAG: %w", err)
		}
	}

	dag := &wfapi.Template{
		Name: c.templateName(name),
		Inputs: wfapi.Inputs{
			Parameters: []wfapi.Parameter{
				{Name: paramParentDagTaskID},
			},
		},
		DAG: &wfapi.DAGTemplate{},
	}

	for _, taskName := range keys {
		kfpTask := dagSpec.GetTasks()[taskName]
		if isExitTask(kfpTask) {
			// Skip already processed exit tasks.
			continue
		}

		exitTemplate, err := c.exitHookTemplate(name, taskName, taskToExitTemplates[taskName])
		if err != nil {
			return err
		}

		tasks, err := c.task(
			taskName, kfpTask, taskInputs{parentDagID: inputParameter(paramParentDagTaskID), exitTemplate: exitTemplate},
		)
		if err != nil {
			return err
		}
		dag.DAG.Tasks = append(dag.DAG.Tasks, tasks...)
	}

	// The compilation should fail before this point, but add it as an extra precaution to guard against an orphaned
	// exit task.
	if len(dag.DAG.Tasks) == 0 {
		return fmt.Errorf("DAG %s must contain one or more non-exit tasks", name)
	}

	if len(gatedExitTasks) > 0 {
		// The gate task names derive from a user-chosen task name, so the DAG may
		// already contain a task holding the name a gate would take.
		usedTaskNames := make(map[string]bool, len(dag.DAG.Tasks))
		for _, task := range dag.DAG.Tasks {
			usedTaskNames[task.Name] = true
		}
		for _, gated := range gatedExitTasks {
			gateTasks, err := c.upstreamGateTasks(gated, usedTaskNames)
			if err != nil {
				return err
			}
			dag.DAG.Tasks = append(dag.DAG.Tasks, gateTasks...)
		}
	}

	_, err = c.addTemplate(dag, name)
	if err != nil {
		return fmt.Errorf("DAG: %w", err)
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
		tasks, err := c.iteratorTask(name, task, inputs.parentDagID)
		if err != nil {
			return nil, err
		}
		// The loop's one task in this DAG finishes after every iteration, so
		// an exit task waiting for the loop hangs off it.
		addExitTask(&tasks[0], inputs.exitTemplate, inputs.parentDagID)
		return tasks, nil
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
	tasks := dagSpec.GetTasks()
	for name, task := range tasks {
		wrap := func(err error) error {
			return fmt.Errorf("failed to add implicit deps: %w", err)
		}
		// Multiple inputs can come from the same producer. Each dependency
		// contributes just one edge, including dependencies declared explicitly.
		dependencies := make(map[string]struct{}, len(task.GetDependentTasks()))
		addDep := func(producer string) error {
			if _, ok := tasks[producer]; !ok {
				return fmt.Errorf("unknown producer task %q in DAG", producer)
			}
			dependencies[producer] = struct{}{}
			return nil
		}
		for _, dep := range task.GetDependentTasks() {
			if err := addDep(dep); err != nil {
				return fmt.Errorf("invalid dependency for task %q: %w", name, err)
			}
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
		task.DependentTasks = slices.Sorted(maps.Keys(dependencies))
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

// isExitTask reports whether task runs as the exit hook of its upstream
// tasks: it ignores their failure, and it has some. A task that ignores
// upstream failure but has no upstream task has nothing to hang a hook off,
// so it compiles as an ordinary task of its DAG.
func isExitTask(task *pipelinespec.PipelineTaskSpec) bool {
	return task.GetTriggerPolicy().GetStrategy().String() == "ALL_UPSTREAM_TASKS_COMPLETED" &&
		len(task.GetDependentTasks()) > 0
}

// dagLocalDeps drops the dependencies that are exit tasks of dagSpec, keeping
// the ones that become tasks of the DAG being compiled. Only those can be
// named from that DAG's depends expressions.
//
// An exit task that depends solely on other exit tasks therefore has no
// upstream left to hang its hook on, which is the behavior before gating was
// introduced. Representing exit-task completion inside the parent DAG would be
// needed to chain them, and that is beyond what this change sets out to fix.
func dagLocalDeps(dagSpec *pipelinespec.DagSpec, deps []string) []string {
	local := make([]string, 0, len(deps))
	for _, dep := range deps {
		depTask, ok := dagSpec.GetTasks()[dep]
		if ok && isExitTask(depTask) {
			continue
		}
		local = append(local, dep)
	}
	return local
}

// gatedExitTask is an exit task that names more than one upstream task.
type gatedExitTask struct {
	// taskName is the KFP task name of the exit task.
	taskName string
	// template is its generated exit-hook template.
	template string
	// deps are the upstream task names it waits on.
	deps []string
}

// exitHookTemplate returns the single template to attach to upstreamTask as its
// Argo exit hook.
//
// Argo's LifecycleHooks is keyed by lifecycle event, so a task can carry only
// one "exit" hook. When several exit tasks name the same upstream task, their
// templates are wrapped in one aggregating DAG so that every exit task still
// runs; previously the later template simply replaced the earlier one in the
// mapping and the replaced template became unreachable.
func (c *workflowCompiler) exitHookTemplate(dagName string, upstreamTask string, templates []string) (string, error) {
	switch len(templates) {
	case 0:
		return "", nil
	case 1:
		return templates[0], nil
	}

	// An exit task may itself be named "<upstreamTask>-group", in which case the
	// first pass already registered a template under this name.
	wrapperName := c.uniqueTemplateName(fmt.Sprintf("exit-hook-%s-%s", dagName, upstreamTask), "-group")
	wrapper := &wfapi.Template{
		Name: wrapperName,
		Inputs: wfapi.Inputs{
			Parameters: []wfapi.Parameter{
				{Name: paramParentDagTaskID},
			},
		},
		DAG: &wfapi.DAGTemplate{},
	}
	for _, template := range templates {
		wrapper.DAG.Tasks = append(wrapper.DAG.Tasks, wfapi.DAGTask{
			Name:     template,
			Template: template,
			Arguments: wfapi.Arguments{Parameters: []wfapi.Parameter{
				{Name: paramParentDagTaskID, Value: wfapi.AnyStringPtr(inputParameter(paramParentDagTaskID))},
			}},
		})
	}
	if _, err := c.addTemplate(wrapper, wrapperName); err != nil {
		return "", fmt.Errorf("DAG: %w", err)
	}
	return wrapperName, nil
}

// upstreamGateTasks returns the Argo tasks that run a multi-upstream exit task
// exactly once, after every upstream task has reached a final state.
//
// Two tasks are needed:
//
//   - The gate carries the exit hook and depends on all upstream tasks in any
//     final state, so the exit task runs once rather than once per upstream.
//   - The status task depends on the same upstream tasks succeeding. Because the
//     gate depends on the upstream tasks, they are no longer DAG leaves, and a
//     succeeding gate would otherwise report the DAG as successful even when an
//     upstream task failed. The status task is omitted when an upstream task
//     does not succeed, which keeps that failure visible in the DAG phase.
//
// Both use a zero-duration suspend template, so neither creates a pod.
func (c *workflowCompiler) upstreamGateTasks(gated gatedExitTask, usedTaskNames map[string]bool) ([]wfapi.DAGTask, error) {
	noop, err := c.exitHookNoOpTemplate()
	if err != nil {
		return nil, err
	}
	gate := wfapi.DAGTask{
		Name:     uniqueSuffixedName(gated.taskName, "-upstream-gate", usedTaskNames),
		Template: noop,
		Depends:  dependsAnyFinalState(gated.deps),
	}
	addExitTask(&gate, gated.template, inputParameter(paramParentDagTaskID))
	status := wfapi.DAGTask{
		Name:     uniqueSuffixedName(gated.taskName, "-upstream-status", usedTaskNames),
		Template: noop,
		Depends:  depends(gated.deps),
	}
	return []wfapi.DAGTask{gate, status}, nil
}

// maxArgoNameLength is the longest template or DAG task name Argo accepts.
const maxArgoNameLength = 128

// boundedName returns base followed by suffix. When that would exceed
// maxArgoNameLength, base is shortened first and ends in a hash of the full
// base, so distinct long names stay distinct and the suffix always fits.
func boundedName(base, suffix string) string {
	if len(base)+len(suffix) <= maxArgoNameLength {
		return base + suffix
	}
	sum := sha256.Sum256([]byte(base))
	hash := hex.EncodeToString(sum[:4])
	return base[:maxArgoNameLength-len(suffix)-len(hash)-1] + "-" + hash + suffix
}

// uniqueSuffixedName returns base+tail, or that with the smallest numeric
// suffix that used does not already hold, bounded by boundedName so that only
// base is shortened, and records the result in used.
func uniqueSuffixedName(base, tail string, used map[string]bool) string {
	name := boundedName(base, tail)
	for i := 2; used[name]; i++ {
		name = boundedName(base, fmt.Sprintf("%s-%d", tail, i))
	}
	used[name] = true
	return name
}

// uniqueTemplateName returns base+tail, or that with the smallest numeric
// suffix free in both components and templates, bounded by boundedName so that
// only base is shortened. Generated template names derive from user-chosen
// task names, which can collide and can be long enough that an appended part
// exceeds Argo's limit.
func (c *workflowCompiler) uniqueTemplateName(base, tail string) string {
	name := boundedName(base, tail)
	for i := 2; ; i++ {
		// Parent DAGs are registered after their children have been compiled.
		_, declared := c.spec.GetComponents()[name]
		_, registered := c.templates[c.templateName(name)]
		if !declared && !registered {
			return name
		}
		name = boundedName(base, fmt.Sprintf("%s-%d", tail, i))
	}
}

// exitHookNoOpTemplate adds, once per workflow, a template that completes
// immediately without scheduling a pod.
func (c *workflowCompiler) exitHookNoOpTemplate() (string, error) {
	name := c.templateName(tmplExitHookNoOp)
	if _, ok := c.templates[name]; ok {
		return name, nil
	}
	noop := &wfapi.Template{
		Name:    tmplExitHookNoOp,
		Suspend: &wfapi.SuspendTemplate{Duration: "0s"},
	}
	if _, err := c.addTemplate(noop, tmplExitHookNoOp); err != nil {
		return "", fmt.Errorf("DAG: %w", err)
	}
	return name, nil
}

// dependsAnyFinalState builds an Argo depends expression that is met once every
// dep has reached a final state, whatever that state is. This is what
// .ignore_upstream_failure() and dsl.ExitHandler ask for: the exit task runs
// after its upstream tasks finish, including when they fail.
func dependsAnyFinalState(deps []string) string {
	if len(deps) == 0 {
		return ""
	}
	finalStates := []string{"Succeeded", "Failed", "Errored", "Skipped", "Omitted"}
	clauses := make([]string, 0, len(deps))
	for _, dep := range deps {
		states := make([]string, 0, len(finalStates))
		for _, state := range finalStates {
			states = append(states, dep+"."+state)
		}
		clauses = append(clauses, "("+strings.Join(states, " || ")+")")
	}
	return strings.Join(clauses, " && ")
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
