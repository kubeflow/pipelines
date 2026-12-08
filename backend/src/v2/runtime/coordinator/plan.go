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

package coordinator

import (
	"fmt"
	"sort"
	"strings"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/driver"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// rootScope is the scope path of the pipeline's root DAG.
const rootScope = "root"

// plannedTask is one task of the root DAG with everything needed to run it.
type plannedTask struct {
	name      string
	spec      *pipelinespec.PipelineTaskSpec
	component *pipelinespec.ComponentSpec
	container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
}

// plan is a run's pipeline with its tasks in an order that satisfies their
// dependencies.
type plan struct {
	spec       *pipelinespec.PipelineSpec
	specStruct *structpb.Struct
	job        *pipelinespec.PipelineJob
	tasks      []plannedTask
}

// unsupported describes a pipeline feature that this runtime cannot execute
// yet. The run is rejected before any task starts, never partly executed.
type unsupported struct {
	task    string
	feature string
}

func (u unsupported) String() string {
	return fmt.Sprintf("task %q uses %s", u.task, u.feature)
}

// Validate reports why the runtime cannot execute the job, or nil. The API
// server calls it when a run is submitted, so that an unsupported pipeline is
// rejected with an explanation instead of failing later.
//
// platform is the pipeline's platform spec, or nil. The job does not carry
// it, so only the submission-time check sees it.
func Validate(job *pipelinespec.PipelineJob, platform *pipelinespec.PlatformSpec) error {
	_, err := newPlan(job, platform)
	return err
}

// newPlan validates that the runtime can execute every task of the job and
// orders them. All unsupported features are reported together.
func newPlan(job *pipelinespec.PipelineJob, platform *pipelinespec.PlatformSpec) (*plan, error) {
	specStruct := job.GetPipelineSpec()
	// A spec submitted with a platform spec nests the pipeline spec.
	if nested, ok := specStruct.GetFields()["pipeline_spec"]; ok {
		specStruct = nested.GetStructValue()
	}
	scope, err := util.NewScopePathFromStruct(specStruct)
	if err != nil {
		return nil, fmt.Errorf("the run's pipeline spec is unreadable: %w", err)
	}
	spec := scope.GetPipelineSpec()

	deployment := &pipelinespec.PipelineDeploymentConfig{}
	if spec.GetDeploymentSpec() != nil {
		encoded, err := spec.GetDeploymentSpec().MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("the pipeline's deployment spec is unreadable: %w", err)
		}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(encoded, deployment); err != nil {
			return nil, fmt.Errorf("the pipeline's deployment spec is unreadable: %w", err)
		}
	}

	planned := map[string]plannedTask{}
	var problems []unsupported
	reject := func(task, feature string) { problems = append(problems, unsupported{task: task, feature: feature}) }
	kubernetes := platform.GetPlatforms()["kubernetes"]
	if kubernetes.GetPipelineConfig() != nil {
		reject("(pipeline)", "pipeline-level Kubernetes settings, such as a workspace")
	}
	for name, taskSpec := range spec.GetRoot().GetDag().GetTasks() {
		component := spec.GetComponents()[taskSpec.GetComponentRef().GetName()]
		if component == nil {
			return nil, fmt.Errorf("task %q references component %q, which the pipeline spec does not define", name, taskSpec.GetComponentRef().GetName())
		}
		if taskSpec.GetIterator() != nil {
			reject(name, "a loop")
		}
		if taskSpec.GetTriggerPolicy() != nil {
			reject(name, "a trigger policy, such as a condition or an exit handler")
		}
		if taskSpec.GetRetryPolicy() != nil {
			reject(name, "a retry policy")
		}
		if component.GetDag() != nil {
			reject(name, "a nested pipeline, condition, loop or exit handler")
			continue
		}
		executor := deployment.GetExecutors()[component.GetExecutorLabel()]
		switch {
		case executor.GetImporter() != nil:
			reject(name, "an importer")
		case executor.GetContainer() == nil:
			reject(name, "a component without a container")
		case driver.IsKubernetesPlatformOp(executor.GetContainer().GetImage()):
			reject(name, "a Kubernetes operation, such as creating or deleting a PVC")
		}
		// These would run without effect on an executor that does not
		// implement them, which is worse than not running.
		if executor.GetContainer().GetResources() != nil {
			reject(name, "resource requests or limits")
		}
		if _, configured := kubernetes.GetDeploymentSpec().GetExecutors()[component.GetExecutorLabel()]; configured {
			reject(name, "Kubernetes-specific settings, such as a Secret, volume or node selector")
		}
		planned[name] = plannedTask{name: name, spec: taskSpec, component: component, container: executor.GetContainer()}
	}
	if len(planned) == 0 && len(problems) == 0 {
		return nil, fmt.Errorf("the pipeline has no tasks")
	}
	if len(problems) > 0 {
		sort.Slice(problems, func(i, j int) bool { return problems[i].String() < problems[j].String() })
		descriptions := make([]string, len(problems))
		for index, problem := range problems {
			descriptions[index] = problem.String()
		}
		return nil, fmt.Errorf("the KFP runtime does not support this pipeline yet: %s. Run it on an Argo Workflows deployment", strings.Join(descriptions, "; "))
	}

	ordered, err := order(planned)
	if err != nil {
		return nil, err
	}
	return &plan{spec: spec, specStruct: specStruct, job: job, tasks: ordered}, nil
}

// dependencies returns the tasks that must finish before task starts: those
// it names explicitly and those whose outputs it consumes.
func dependencies(task *pipelinespec.PipelineTaskSpec) []string {
	names := map[string]bool{}
	for _, name := range task.GetDependentTasks() {
		names[name] = true
	}
	for _, parameter := range task.GetInputs().GetParameters() {
		if producer := parameter.GetTaskOutputParameter().GetProducerTask(); producer != "" {
			names[producer] = true
		}
	}
	for _, artifact := range task.GetInputs().GetArtifacts() {
		if producer := artifact.GetTaskOutputArtifact().GetProducerTask(); producer != "" {
			names[producer] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	return sorted
}

// order sorts tasks so that each follows its dependencies. Ties are broken by
// name, which makes the order the same on every run.
func order(tasks map[string]plannedTask) ([]plannedTask, error) {
	remaining := map[string][]string{}
	for name, task := range tasks {
		for _, dependency := range dependencies(task.spec) {
			if _, ok := tasks[dependency]; !ok {
				return nil, fmt.Errorf("task %q depends on task %q, which the pipeline does not define", name, dependency)
			}
		}
		remaining[name] = dependencies(task.spec)
	}
	done := map[string]bool{}
	var ordered []plannedTask
	for len(remaining) > 0 {
		var ready []string
		for name, needs := range remaining {
			satisfied := true
			for _, dependency := range needs {
				satisfied = satisfied && done[dependency]
			}
			if satisfied {
				ready = append(ready, name)
			}
		}
		if len(ready) == 0 {
			blocked := make([]string, 0, len(remaining))
			for name := range remaining {
				blocked = append(blocked, name)
			}
			sort.Strings(blocked)
			return nil, fmt.Errorf("tasks %s depend on each other in a cycle", strings.Join(blocked, ", "))
		}
		sort.Strings(ready)
		for _, name := range ready {
			ordered = append(ordered, tasks[name])
			done[name] = true
			delete(remaining, name)
		}
	}
	return ordered, nil
}
