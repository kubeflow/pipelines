// Copyright 2021-2023 The Kubeflow Authors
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

// Package compiler is the backend compiler package for Kubeflow Pipelines v2.
//
// KFP pipeline DSL in python are first compiled by KFP SDK (the frontend compiler)
// to pipeline spec in JSON format. KFP SDK / frontend compiler is not part of
// this package.
// Then, the backend compiler (this package) compiles pipeline spec into argo
// workflow spec, so that it can be run.
package compiler

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"google.golang.org/protobuf/types/known/structpb"
)

// Visitor interface is called when each component is visited.
// The specific method called depends on the component's type.
type Visitor interface {
	Container(name string, component *pipelinespec.ComponentSpec, container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec) error
	Importer(name string, component *pipelinespec.ComponentSpec, importer *pipelinespec.PipelineDeploymentConfig_ImporterSpec) error
	Resolver(name string, component *pipelinespec.ComponentSpec, resolver *pipelinespec.PipelineDeploymentConfig_ResolverSpec) error
	DAG(name string, component *pipelinespec.ComponentSpec, dag *pipelinespec.DagSpec) error
	AddKubernetesSpec(name string, kubernetesSpec *structpb.Struct) error
}

const (
	RootComponentName = "root"
)

// Accept a pipeline spec and a visitor, iterate through components and call
// corresponding visitor methods for each component.
//
// Iteration rules:
// * Components are visited in "bottom-up" order -- leaf container components are
// visited first, then DAG components. When a DAG component is visited, it's
// guaranteed that all the components used in it have already been visited.
// * Each component is visited exactly once.
func Accept(job *pipelinespec.PipelineJob, kubernetesSpec *pipelinespec.SinglePlatformSpec, v Visitor) error {
	if job == nil {
		return nil
	}
	spec, err := GetPipelineSpec(job)
	if err != nil {
		return err
	}
	// The root DAG is visited under this name, so a user component with the
	// same name would be mistaken for it.
	if _, ok := spec.GetComponents()[RootComponentName]; ok {
		return fmt.Errorf("component name %q is reserved for the pipeline's root DAG. Rename the component", RootComponentName)
	}
	deploy, err := GetDeploymentConfig(spec)
	if err != nil {
		return err
	}
	state := &pipelineDFS{
		spec:           spec,
		deploy:         deploy,
		kubernetesSpec: kubernetesSpec,
		visitor:        v,
		visited:        make(map[string]bool),
	}
	return state.dfs(RootComponentName, spec.GetRoot(), "", nil)
}

type pipelineDFS struct {
	spec           *pipelinespec.PipelineSpec
	deploy         *pipelinespec.PipelineDeploymentConfig
	kubernetesSpec *pipelinespec.SinglePlatformSpec
	visitor        Visitor
	// Records which DAG components are visited, map key is component name.
	visited map[string]bool
	// Component names from the root to the component being visited.
	path []string
}

// describeTask names a task by its key in the DAG's tasks map, which is what
// locates it in the spec, adding the display name when it differs.
func describeTask(taskKey string, task *pipelinespec.PipelineTaskSpec) string {
	displayName := task.GetTaskInfo().GetName()
	if displayName == "" || displayName == taskKey {
		return fmt.Sprintf("%q", taskKey)
	}
	return fmt.Sprintf("%q (display name %q)", taskKey, displayName)
}

func (state *pipelineDFS) dfs(name string, component *pipelinespec.ComponentSpec, taskKey string, componentTask *pipelinespec.PipelineTaskSpec) error {
	// A component already on the path would make the generated templates call
	// themselves forever, while one visited on another branch is plain reuse.
	if slices.Contains(state.path, name) {
		cycle := strings.Join(append(slices.Clone(state.path), name), " -> ")
		return fmt.Errorf("circular component reference detected: %s. Remove the task that references an enclosing component", cycle)
	}
	// each component is only visited once
	if state.visited[name] {
		return nil
	}
	state.visited[name] = true
	state.path = append(state.path, name)
	defer func() { state.path = state.path[:len(state.path)-1] }()
	if component == nil {
		return nil
	}
	if state == nil {
		return fmt.Errorf("dfs: unexpected value state=nil")
	}
	componentError := func(err error) error {
		return fmt.Errorf("error processing component name=%q: %w", name, err)
	}
	executorLabel := component.GetExecutorLabel()
	if executorLabel != "" {
		executor, ok := state.deploy.GetExecutors()[executorLabel]
		if !ok {
			usage := ""
			// The path ends with this component, so its parent is the one before it.
			if len(state.path) >= 2 {
				usage = fmt.Sprintf(", used by task %s in component %q", describeTask(taskKey, componentTask), state.path[len(state.path)-2])
			}
			return componentError(fmt.Errorf("executor(label=%q) not found in deployment config%s. Add the executor to deploymentSpec.executors or fix the component's executorLabel",
				executorLabel, usage))
		}

		// Add kubernetes spec to annotation
		if state.kubernetesSpec != nil && state.kubernetesSpec.DeploymentSpec != nil {
			if state.kubernetesSpec.DeploymentSpec.Executors != nil {
				kubernetesExecSpec, ok := state.kubernetesSpec.DeploymentSpec.Executors[executorLabel]
				if ok {
					err := state.visitor.AddKubernetesSpec(name, kubernetesExecSpec)
					if err != nil {
						return componentError(fmt.Errorf("failed to add Kubernetes spec for %s: %w", name, err))
					}
				}
			}
		}

		container := executor.GetContainer()
		if container != nil {
			return state.visitor.Container(name, component, container)
		}
		importer := executor.GetImporter()
		if importer != nil {
			return state.visitor.Importer(name, component, importer)
		}

		return componentError(fmt.Errorf("executor(label=%q): non-container and non-importer executor not implemented", executorLabel))
	}
	dag := component.GetDag()
	if dag == nil { // impl can only be executor or dag
		return componentError(fmt.Errorf("unknown component implementation: %s", component))
	}
	tasks := dag.GetTasks()
	// Iterate through tasks in deterministic order to facilitate testing.
	// Note, order doesn't affect compiler with real effect right now.
	// In the future, we may consider using topology sort when building local
	// executor that runs on pipeline spec directly.
	keys := make([]string, 0, len(tasks))
	for key := range tasks {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		task, ok := tasks[key]
		if !ok {
			return componentError(fmt.Errorf("this is a bug: cannot find key %q in tasks", key))
		}
		refName := task.GetComponentRef().GetName()
		if refName == "" {
			return componentError(fmt.Errorf("component ref name is empty for task %s", describeTask(key, task)))
		}
		subComponent, ok := state.spec.Components[refName]
		if !ok {
			return componentError(fmt.Errorf("task %s references component %q, which is not defined in the pipeline spec's components. Add the component or fix the task's componentRef",
				describeTask(key, task), refName))
		}
		if err := validateStaticListInputs(state.spec, component, task, subComponent); err != nil {
			return componentError(fmt.Errorf("task %s: %w", describeTask(key, task), err))
		}
		if task.GetRetryPolicy() == nil && componentTask != nil {
			task.RetryPolicy = componentTask.GetRetryPolicy()
		}
		err := state.dfs(refName, subComponent, key, task)
		if err != nil {
			return err
		}
	}
	// process tasks before DAG component, so that all sub-tasks are already
	// ready by the time the DAG component is visited.
	return state.visitor.DAG(name, component, dag)
}

func GetDeploymentConfig(spec *pipelinespec.PipelineSpec) (*pipelinespec.PipelineDeploymentConfig, error) {
	jsonBytes, err := protojson.Marshal(spec.GetDeploymentSpec())
	if err != nil {
		return nil, err
	}
	deploymentConfig := &pipelinespec.PipelineDeploymentConfig{}
	// Allow unknown '@type' field in the json message.
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(jsonBytes, deploymentConfig); err != nil {
		return nil, err
	}
	return deploymentConfig, nil
}

// FillRootParameterDefaults gives the job a value for every pipeline input the
// run did not set: the input's default, or null for an optional input without
// one. Tasks resolve pipeline inputs from the job, so an engine must do this
// before running any of them.
func FillRootParameterDefaults(job *pipelinespec.PipelineJob, spec *pipelinespec.PipelineSpec) {
	if job.RuntimeConfig == nil {
		job.RuntimeConfig = &pipelinespec.PipelineJob_RuntimeConfig{}
	}
	if job.RuntimeConfig.ParameterValues == nil {
		job.RuntimeConfig.ParameterValues = map[string]*structpb.Value{}
	}
	for name, param := range spec.GetRoot().GetInputDefinitions().GetParameters() {
		if _, ok := job.RuntimeConfig.ParameterValues[name]; ok {
			continue
		}
		if param.GetDefaultValue() != nil {
			job.RuntimeConfig.ParameterValues[name] = param.GetDefaultValue()
		} else if param.IsOptional {
			job.RuntimeConfig.ParameterValues[name] = structpb.NewNullValue()
		}
	}
}

func GetPipelineSpec(job *pipelinespec.PipelineJob) (*pipelinespec.PipelineSpec, error) {
	// The job stores the spec as a google.protobuf.Struct, and protobuf has no
	// direct Struct-to-message conversion, so JSON is the bridge.
	jsonBytes, err := protojson.Marshal(job.GetPipelineSpec())
	if err != nil {
		return nil, fmt.Errorf("failed marshal pipeline spec to json: %w", err)
	}
	spec := &pipelinespec.PipelineSpec{}
	if err := protojson.Unmarshal(jsonBytes, spec); err != nil {
		return nil, fmt.Errorf("failed to parse pipeline spec: %w", err)
	}
	return spec, nil
}
