// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mlmd

import (
	"encoding/json"
	"reflect"
	"strconv"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"google.golang.org/protobuf/types/known/structpb"
)

type taskBinding struct {
	task      *pipelinespec.PipelineTaskSpec
	component *pipelinespec.ComponentSpec
}

func taskBindingResolver(byID map[string]*model.Task) func(*model.Task, *pipelinespec.PipelineSpec) taskBinding {
	bindings := map[string]taskBinding{}
	var bindingFor func(*model.Task, *pipelinespec.PipelineSpec) taskBinding
	bindingFor = func(task *model.Task, spec *pipelinespec.PipelineSpec) taskBinding {
		if binding, found := bindings[task.UUID]; found {
			return binding
		}
		// A malformed cyclic graph cannot establish binding provenance.
		bindings[task.UUID] = taskBinding{}
		if task.ParentTaskUUID == nil {
			if task.Type == model.TaskType(apiv2.PipelineTask_ROOT) {
				bindings[task.UUID] = taskBinding{component: spec.GetRoot()}
			}
			return bindings[task.UUID]
		}
		parent := byID[*task.ParentTaskUUID]
		if parent == nil || parent.RunUUID != task.RunUUID {
			return taskBinding{}
		}
		owner := bindingFor(parent, spec)
		_, iteration := task.TypeAttrs["iterationIndex"]
		if iteration && task.Name == parent.Name && owner.task.GetParameterIterator() != nil {
			bindings[task.UUID] = owner
			return owner
		}
		child := owner.component.GetDag().GetTasks()[task.Name]
		binding := taskBinding{task: child, component: spec.GetComponents()[child.GetComponentRef().GetName()]}
		bindings[task.UUID] = binding
		return binding
	}
	return bindingFor
}

func parameterValue(rows model.JSONSlice, key string) (any, bool) {
	for _, raw := range rows {
		row := raw.(map[string]any)
		if row["parameterKey"] == key {
			return row["value"], true
		}
	}
	return nil, false
}

func matchesValue(value *structpb.Value, captured any) bool {
	return value != nil && reflect.DeepEqual(value.AsInterface(), captured)
}

// projectParameterOrigins annotates captured values only when the saved
// pipeline binding and the observed value agree.
func projectParameterOrigins(tasks []model.Task, runs map[string]*cacheRun) {
	type scope struct{ run, parent, name string }
	byID := make(map[string]*model.Task, len(tasks))
	siblings := map[scope][]*model.Task{}
	for i := range tasks {
		task := &tasks[i]
		byID[task.UUID] = task
		if task.ParentTaskUUID != nil {
			key := scope{task.RunUUID, *task.ParentTaskUUID, task.Name}
			siblings[key] = append(siblings[key], task)
		}
	}
	bindingFor := taskBindingResolver(byID)
	runtimeValues := map[string]map[string]any{}
	for i := range tasks {
		task := &tasks[i]
		run := runs[task.RunUUID]
		if run == nil || len(task.InputParameters) == 0 {
			continue
		}
		run.prepare()
		binding := bindingFor(task, run.parsed)
		for _, raw := range task.InputParameters {
			row := raw.(map[string]any)
			key, value := row["parameterKey"].(string), row["value"]
			if task.Type == model.TaskType(apiv2.PipelineTask_ROOT) {
				values, loaded := runtimeValues[task.RunUUID]
				if !loaded {
					_ = json.Unmarshal([]byte(run.runtime), &values)
					runtimeValues[task.RunUUID] = values
				}
				if candidate, ok := values[key]; ok && reflect.DeepEqual(candidate, value) {
					row["type"] = "RUNTIME_VALUE_INPUT"
				}
				continue
			}
			inputs := binding.task.GetInputs().GetParameters()
			input := inputs[key]
			if matchesValue(input.GetRuntimeValue().GetConstant(), value) {
				row["type"] = "RUNTIME_VALUE_INPUT"
				continue
			}
			if iterator := binding.task.GetParameterIterator(); iterator != nil && key == iterator.GetItemInput() {
				index, _ := task.TypeAttrs["iterationIndex"].(string)
				position, err := strconv.Atoi(index)
				var items []any
				if err == nil && json.Unmarshal([]byte(iterator.GetItems().GetRaw()), &items) == nil &&
					position >= 0 && position < len(items) && reflect.DeepEqual(items[position], value) {
					row["type"] = "ITERATOR_INPUT"
					row["producer"] = map[string]any{"taskName": task.Name, "iteration": index}
				}
				continue
			}
			if task.ParentTaskUUID != nil {
				parent := byID[*task.ParentTaskUUID]
				if parent != nil && input.GetComponentInputParameter() != "" {
					if candidate, ok := parameterValue(parent.InputParameters, input.GetComponentInputParameter()); ok && reflect.DeepEqual(candidate, value) {
						row["type"] = "COMPONENT_INPUT"
						continue
					}
				}
				if output := input.GetTaskOutputParameter(); output != nil {
					producers := siblings[scope{task.RunUUID, *task.ParentTaskUUID, output.GetProducerTask()}]
					if len(producers) == 1 && producers[0].Type == model.TaskType(apiv2.PipelineTask_RUNTIME) {
						producer := producers[0]
						_, iteration := producer.TypeAttrs["iterationIndex"]
						if candidate, ok := parameterValue(producer.OutputParameters, output.GetOutputParameterKey()); !iteration && ok && reflect.DeepEqual(candidate, value) {
							row["type"] = "TASK_OUTPUT_INPUT"
							row["producer"] = map[string]any{"taskName": producer.Name}
							continue
						}
					}
				}
			}
			if input == nil && matchesValue(binding.component.GetInputDefinitions().GetParameters()[key].GetDefaultValue(), value) {
				row["type"] = "COMPONENT_DEFAULT_INPUT"
			}
		}
	}
}

// A released nested DAG can stay RUNNING when no child invokes the launcher.
func projectStaleDAGStates(tasks map[int64]model.Task, parents map[int64]int64, executions []*pb.Execution, runs map[string]terminalRun) {
	children := map[int64][]int64{}
	for id, parent := range parents {
		if tasks[id].ParentTaskUUID != nil {
			children[parent] = append(children[parent], id)
		}
	}
	pending := map[int64]bool{}
	for _, execution := range executions {
		id := execution.GetId()
		task := tasks[id]
		run := runs[task.RunUUID]
		if task.ParentTaskUUID == nil || execution.GetType() != "system.DAGExecution" || execution.GetLastKnownState() != pb.Execution_RUNNING ||
			task.State != model.TaskStatus(apiv2.PipelineTask_RUNNING) || (run.state != model.RuntimeStateSucceeded && run.state != model.RuntimeStateFailed) {
			continue
		}
		props := execution.GetCustomProperties()
		count := props["total_dag_tasks"]
		if iterations, present := props["iteration_count"]; present {
			count = iterations
		}
		if expected := count.GetIntValue(); expected > 0 && int64(len(children[id])) == expected {
			pending[id] = true
		}
	}
	var resolve func(int64) apiv2.PipelineTask_TaskState
	resolve = func(id int64) apiv2.PipelineTask_TaskState {
		task := tasks[id]
		if !pending[id] {
			return apiv2.PipelineTask_TaskState(task.State)
		}
		delete(pending, id)
		allCached, allSkipped, anyFailed := true, true, false
		for _, child := range children[id] {
			state := resolve(child)
			switch state {
			case apiv2.PipelineTask_SUCCEEDED, apiv2.PipelineTask_FAILED, apiv2.PipelineTask_CACHED, apiv2.PipelineTask_SKIPPED:
			default:
				return apiv2.PipelineTask_RUNNING
			}
			allCached = allCached && state == apiv2.PipelineTask_CACHED
			allSkipped = allSkipped && state == apiv2.PipelineTask_SKIPPED
			anyFailed = anyFailed || state == apiv2.PipelineTask_FAILED
		}
		state := apiv2.PipelineTask_SUCCEEDED
		switch {
		case anyFailed:
			state = apiv2.PipelineTask_FAILED
		case allCached:
			state = apiv2.PipelineTask_CACHED
		case allSkipped:
			state = apiv2.PipelineTask_SKIPPED
		}
		task.State = model.TaskStatus(state)
		tasks[id] = task
		return state
	}
	for id := range pending {
		resolve(id)
	}
}

type artifactEvent struct {
	event *pb.Event
	key   string
}

type artifactInput struct {
	taskID     string
	key        string
	artifactID int64
}

type artifactOutput struct {
	runID      string
	parentID   string
	taskName   string
	key        string
	artifactID int64
}

// projectArtifactLineage matches inputs to the saved DAG and captured events.
// Evidence is indexed before links are projected so event order is immaterial.
func projectArtifactLineage(plan *Plan, events []artifactEvent, runs map[string]*cacheRun, verifiedRoots, detached map[string]bool, iterations map[int64]int64) {
	tasks := make(map[string]*model.Task, len(plan.Tasks))
	for i := range plan.Tasks {
		task := &plan.Tasks[i]
		tasks[task.UUID] = task
	}
	scopes := lineageScopes(plan.Tasks, runs, verifiedRoots, detached)
	bindingFor := taskBindingResolver(scopes)
	inputs := map[artifactInput]bool{}
	outputs := map[artifactOutput]bool{}
	for _, candidate := range events {
		event := candidate.event
		id := ExecutionUUID(event.GetExecutionId())
		switch event.GetType() {
		case pb.Event_INPUT:
			inputs[artifactInput{id, candidate.key, event.GetArtifactId()}] = true
		case pb.Event_OUTPUT:
			task := scopes[id]
			outputs[artifactOutput{task.RunUUID, lineageParent(task), task.Name, candidate.key, event.GetArtifactId()}] = true
		}
	}

	seen := map[string]bool{}
	for _, candidate := range events {
		event, key := candidate.event, candidate.key
		id := event.GetExecutionId()
		task := tasks[ExecutionUUID(id)]
		ioType := apiv2.IOType_OUTPUT
		var producer *apiv2.IOProducer
		if event.GetType() == pb.Event_INPUT {
			scope := scopes[task.UUID]
			var binding taskBinding
			if run := runs[task.RunUUID]; run != nil {
				run.prepare()
				binding = bindingFor(scope, run.parsed)
			}
			input := binding.task.GetInputs().GetArtifacts()[key]
			if parentKey := input.GetComponentInputArtifact(); parentKey != "" {
				if !inputs[artifactInput{lineageParent(task), parentKey, event.GetArtifactId()}] {
					plan.skipUnverifiedEvent(event, "artifact input has no verified parent component input")
					continue
				}
				ioType = apiv2.IOType_COMPONENT_INPUT
			} else {
				upstream := input.GetTaskOutputArtifact()
				if upstream == nil || upstream.GetProducerTask() == task.Name ||
					!outputs[artifactOutput{task.RunUUID, lineageParent(scope), upstream.GetProducerTask(), upstream.GetOutputArtifactKey(), event.GetArtifactId()}] {
					plan.skipUnverifiedEvent(event, "artifact input has no verified upstream output")
					continue
				}
				ioType = apiv2.IOType_TASK_OUTPUT_INPUT
			}
		} else if iteration, verified := iterations[id]; verified {
			ioType = apiv2.IOType_ITERATOR_OUTPUT
			producer = &apiv2.IOProducer{TaskName: task.Name, Iteration: &iteration}
		}
		link, err := transformArtifactLink(event, task.RunUUID, key, ioType, producer)
		if err != nil {
			plan.skipUnverifiedEvent(event, err.Error())
			continue
		}
		if seen[link.UUID] {
			plan.skipEvent(event, "equivalent event already produced the same native link")
			continue
		}
		seen[link.UUID] = true
		plan.Links = append(plan.Links, link)
		plan.sourceByUUID[link.UUID] = "MLMD event " + eventSource(event)
	}
}

func lineageParent(task *model.Task) string {
	if task.ParentTaskUUID != nil {
		return *task.ParentTaskUUID
	}
	return ""
}

// lineageScopes recovers a detached task's unambiguous top-level DAG scope
// for lineage only. Its persisted parent remains NULL.
func lineageScopes(tasks []model.Task, runs map[string]*cacheRun, verifiedRoots, detached map[string]bool) map[string]*model.Task {
	type runTaskName struct{ runID, name string }
	scopes := make(map[string]*model.Task, len(tasks))
	roots := map[string][]string{}
	names := map[runTaskName]int{}
	for i := range tasks {
		task := &tasks[i]
		scopes[task.UUID] = task
		names[runTaskName{task.RunUUID, task.Name}]++
		if verifiedRoots[task.UUID] {
			roots[task.RunUUID] = append(roots[task.RunUUID], task.UUID)
		} else if task.Type == model.TaskType(apiv2.PipelineTask_ROOT) {
			// The resolver only uses a root binding that the source proves.
			scopedTask := *task
			scopedTask.Type = model.TaskType(apiv2.PipelineTask_DAG)
			scopes[task.UUID] = &scopedTask
		}
	}
	for id := range detached {
		task := scopes[id]
		run := runs[task.RunUUID]
		if run == nil || len(roots[task.RunUUID]) != 1 || names[runTaskName{task.RunUUID, task.Name}] != 1 {
			continue
		}
		if _, iteration := task.TypeAttrs["iterationIndex"]; iteration {
			continue
		}
		run.prepare()
		spec := run.parsed
		if spec.GetRoot().GetDag().GetTasks()[task.Name] == nil {
			continue
		}
		nested := false
		for _, component := range spec.GetComponents() {
			if component.GetDag().GetTasks()[task.Name] != nil {
				nested = true
				break
			}
		}
		if !nested {
			scopedTask := *task
			scopedTask.ParentTaskUUID = &roots[task.RunUUID][0]
			scopes[id] = &scopedTask
		}
	}
	return scopes
}
