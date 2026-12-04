// Copyright 2025 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package resolver provides parameter and artifact resolution for KFP v2 driver.
package resolver

import (
	"errors"
	"fmt"
	"sort"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
)

var ErrResolvedArtifactNull = errors.New("the resolved input artifact is null")

func resolveArtifacts(opts common.Options) ([]ArtifactMetadata, error) {
	var artifacts []ArtifactMetadata

	for key, artifactSpec := range opts.Task.GetInputs().GetArtifacts() {
		componentArtifact := opts.Component.GetInputDefinitions().GetArtifacts()[key]
		if artifactSpec.GetArtifactList() != nil {
			if componentArtifact == nil {
				return nil, fmt.Errorf("static artifact collection %q has no destination input definition", key)
			}
			if !componentArtifact.GetIsArtifactList() {
				return nil, fmt.Errorf("static artifact collection %q requires an artifact-list destination", key)
			}
			members, err := resolveArtifactListMembers(opts, key, artifactSpec.GetArtifactList(), opts.ParentTask.Inputs.GetArtifacts())
			if err != nil {
				return nil, err
			}
			artifacts = append(artifacts, members.metadata(key, artifactSpec, apiv2.IOType_COLLECTED_INPUTS))
			continue
		}

		if artifactSpec.GetComponentInputArtifact() != "" && componentArtifact.GetIsArtifactList() {
			forwarded, found, err := resolveForwardedArtifactList(opts, key, artifactSpec)
			if err != nil {
				return nil, err
			}
			if found {
				artifacts = append(artifacts, forwarded)
				continue
			}
		}

		producerTask, v, ioType, err := resolveInputArtifact(opts, key, artifactSpec, opts.ParentTask.Inputs.GetArtifacts())
		if err != nil {
			if errors.Is(err, ErrResolvedArtifactNull) && componentArtifact != nil && componentArtifact.GetIsOptional() {
				continue
			}
			return nil, err
		}

		if v.GetProducer() == nil {
			return nil, fmt.Errorf("producer cannot be nil")
		}

		am := ArtifactMetadata{
			Key:               key,
			InputArtifactSpec: artifactSpec,
			ArtifactIO: &apiv2.PipelineTask_InputOutputs_IOArtifact{
				Artifacts:   v.Artifacts,
				Type:        ioType,
				ArtifactKey: key,
				Producer:    v.GetProducer(),
			},
		}
		if opts.IterationIndex >= 0 {
			am.ArtifactIO.Producer.Iteration = util.Int64Pointer(int64(opts.IterationIndex))
		}

		// If the artifact is produced by an importer, then we need to register this into the run time artifact's
		// metadata which is later passed as executor input to the executor.
		artifactProducedByImporter := producerTask != nil && producerTask.Type == apiv2.PipelineTask_IMPORTER
		if artifactProducedByImporter && producerTask.TypeAttributes.GetDownloadToWorkspace() {
			am.DownloadedToWorkSpace = producerTask.TypeAttributes.GetDownloadToWorkspace()
		}
		artifacts = append(artifacts, am)
	}

	return artifacts, nil
}

// resolveArtifactListMembers resolves each item of a static artifact list in
// spec order. inputArtifacts are the inputs of opts.ParentTask, the task whose
// scope the items reference.
func resolveArtifactListMembers(
	opts common.Options,
	inputName string,
	listSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec,
	inputArtifacts []*apiv2.PipelineTask_InputOutputs_IOArtifact,
) (staticArtifactListMembers, error) {
	if len(listSpec.GetItems()) == 0 {
		return staticArtifactListMembers{}, fmt.Errorf("static artifact collection %q must contain at least one item", inputName)
	}
	members := staticArtifactListMembers{}

	for index, item := range listSpec.GetItems() {
		scalarSpec := &pipelinespec.TaskInputsSpec_InputArtifactSpec{}
		switch item.GetKind().(type) {
		case *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact:
			scalarSpec.Kind = &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact{
				TaskOutputArtifact: item.GetTaskOutputArtifact(),
			}
		case *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_ComponentInputArtifact:
			scalarSpec.Kind = &pipelinespec.TaskInputsSpec_InputArtifactSpec_ComponentInputArtifact{
				ComponentInputArtifact: item.GetComponentInputArtifact(),
			}
		default:
			return staticArtifactListMembers{}, fmt.Errorf("resolving artifact %q list item %d: unsupported item kind %T", inputName, index, item.GetKind())
		}

		producerTask, resolved, _, err := resolveInputArtifact(opts, inputName, scalarSpec, inputArtifacts)
		if err != nil {
			return staticArtifactListMembers{}, fmt.Errorf("resolving artifact %q list item %d: %w", inputName, index, err)
		}
		if err := validateScalarArtifactMember(resolved.GetArtifacts()); err != nil {
			return staticArtifactListMembers{}, fmt.Errorf("resolving artifact %q list item %d: %w", inputName, index, err)
		}
		if resolved.GetProducer() == nil {
			return staticArtifactListMembers{}, fmt.Errorf("resolving artifact %q list item %d: producer cannot be nil", inputName, index)
		}

		downloadedToWorkspace := producerTask != nil && producerTask.GetType() == apiv2.PipelineTask_IMPORTER &&
			producerTask.GetTypeAttributes().GetDownloadToWorkspace()
		for _, artifact := range resolved.GetArtifacts() {
			members.add(artifact, resolved.GetProducer(), index, downloadedToWorkspace)
		}
	}
	return members, nil
}

// validateScalarArtifactMember checks that a static list member resolved to
// one scalar artifact. A Metrics output is stored as one artifact per logged
// metric, so several Metric artifacts still form one member.
func validateScalarArtifactMember(artifacts []*apiv2.Artifact) error {
	if len(artifacts) == 0 {
		return errors.New("expected one scalar artifact, got 0")
	}
	if len(artifacts) == 1 {
		return nil
	}
	for _, artifact := range artifacts {
		if artifact.GetType() != apiv2.Artifact_Metric {
			return fmt.Errorf("expected one scalar artifact, got %d", len(artifacts))
		}
	}
	return nil
}

// resolveForwardedArtifactList resolves a component input that enclosing DAGs
// forward from a static artifact list. Stored links do not record list order
// or repeated members, so it follows the binding up through the pipeline spec
// to the static list and resolves the list's items again in that scope. It
// reports false when the binding does not come from a static list.
func resolveForwardedArtifactList(
	opts common.Options,
	inputName string,
	artifactSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
) (ArtifactMetadata, bool, error) {
	if opts.ScopePath.GetPipelineSpec() == nil {
		return ArtifactMetadata{}, false, nil
	}
	key := artifactSpec.GetComponentInputArtifact()
	// scopeTask is the DAG task whose input key is being traced.
	scopeTask := opts.ParentTask
	for scopeTask != nil && scopeTask.GetScopePath() != "" {
		scopePath, err := opts.ScopePath.WithDotNotation(scopeTask.GetScopePath())
		if err != nil {
			return ArtifactMetadata{}, false, fmt.Errorf("resolving forwarded artifact list %q: %w", inputName, err)
		}
		// The root DAG has no task spec, so tracing stops there.
		scopeInput := scopePath.GetLast().GetTaskSpec().GetInputs().GetArtifacts()[key]
		if scopeInput == nil {
			return ArtifactMetadata{}, false, nil
		}
		outerTask := findRunTask(opts.Run.GetTasks(), scopeTask.GetParentTaskId())

		if listSpec := scopeInput.GetArtifactList(); listSpec != nil {
			if outerTask == nil {
				return ArtifactMetadata{}, false, fmt.Errorf(
					"resolving forwarded artifact list %q: parent of task %q not found", inputName, scopeTask.GetTaskId())
			}
			outerOpts := opts
			outerOpts.ParentTask = outerTask
			outerOpts.IterationIndex = taskIterationIndex(scopeTask)
			members, err := resolveArtifactListMembers(outerOpts, inputName, listSpec, outerTask.GetInputs().GetArtifacts())
			if err != nil {
				return ArtifactMetadata{}, false, fmt.Errorf("resolving forwarded artifact list %q: %w", inputName, err)
			}
			return members.metadata(inputName, artifactSpec, apiv2.IOType_COMPONENT_INPUT), true, nil
		}

		key = scopeInput.GetComponentInputArtifact()
		if key == "" {
			return ArtifactMetadata{}, false, nil
		}
		scopeTask = outerTask
	}
	return ArtifactMetadata{}, false, nil
}

func findRunTask(tasks []*apiv2.PipelineTask, taskID string) *apiv2.PipelineTask {
	if taskID == "" {
		return nil
	}
	for _, task := range tasks {
		if task.GetTaskId() == taskID {
			return task
		}
	}
	return nil
}

// taskIterationIndex returns the loop iteration the task's driver ran with, or
// -1 outside a loop.
func taskIterationIndex(task *apiv2.PipelineTask) int {
	if task.GetTypeAttributes() == nil || task.GetTypeAttributes().IterationIndex == nil {
		return -1
	}
	return int(task.GetTypeAttributes().GetIterationIndex())
}

// staticArtifactListMembers accumulates the flattened artifacts of a static
// list with their aligned per-member metadata.
type staticArtifactListMembers struct {
	artifacts             []*apiv2.Artifact
	producers             []*apiv2.IOProducer
	memberIndexes         []int
	downloadedToWorkspace []bool
}

func (m *staticArtifactListMembers) add(artifact *apiv2.Artifact, producer *apiv2.IOProducer, memberIndex int, downloadedToWorkspace bool) {
	m.artifacts = append(m.artifacts, artifact)
	m.producers = append(m.producers, producer)
	m.memberIndexes = append(m.memberIndexes, memberIndex)
	m.downloadedToWorkspace = append(m.downloadedToWorkspace, downloadedToWorkspace)
}

func (m *staticArtifactListMembers) metadata(
	inputName string,
	artifactSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
	ioType apiv2.IOType,
) ArtifactMetadata {
	return ArtifactMetadata{
		Key:                           inputName,
		ArtifactProducers:             m.producers,
		MemberIndexes:                 m.memberIndexes,
		ArtifactDownloadedToWorkSpace: m.downloadedToWorkspace,
		InputArtifactSpec:             artifactSpec,
		ArtifactIO: &apiv2.PipelineTask_InputOutputs_IOArtifact{
			Artifacts:   m.artifacts,
			Type:        ioType,
			ArtifactKey: inputName,
			Producer:    m.producers[0],
		},
	}
}

// resolveInputArtifact resolves the input artifact based on its specification and returns details about its type and producer.
// The function handles artifacts specified as component inputs or task output artifacts and supports error handling.
//
// Returns:
//   - *PipelineTask: The producer task details, or nil if artifact is a component input
//   - *PipelineTask_InputOutputs_IOArtifact: The resolved input/output artifact information
//   - IOType: The type of I/O (component input, task output, etc)
//   - error: Error if resolution fails
func resolveInputArtifact(
	opts common.Options,
	name string,
	artifactSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
	inputArtifacts []*apiv2.PipelineTask_InputOutputs_IOArtifact,
) (*apiv2.PipelineTask, *apiv2.PipelineTask_InputOutputs_IOArtifact, apiv2.IOType, error) {
	artifactError := func(err error) error {
		return fmt.Errorf("failed to resolve input artifact %s with spec %s: %w", name, artifactSpec, err)
	}
	switch t := artifactSpec.Kind.(type) {
	case *pipelinespec.TaskInputsSpec_InputArtifactSpec_ComponentInputArtifact:
		artifactIO, err := resolveArtifactComponentInputParameter(opts, artifactSpec, inputArtifacts)
		if err != nil {
			return nil, nil, apiv2.IOType_COMPONENT_INPUT, artifactError(err)
		}
		return nil, artifactIO, apiv2.IOType_COMPONENT_INPUT, nil
	case *pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact:
		producerTask, artifact, err := resolveTaskOutputArtifact(opts, artifactSpec)
		if err != nil {
			return nil, nil, apiv2.IOType_TASK_OUTPUT_INPUT, err
		}
		ioType := apiv2.IOType_TASK_OUTPUT_INPUT
		if artifact.GetType() == apiv2.IOType_COLLECTED_INPUTS {
			ioType = apiv2.IOType_COLLECTED_INPUTS
		}
		return producerTask, artifact, ioType, nil
	default:
		return nil, nil, apiv2.IOType_UNSPECIFIED, artifactError(fmt.Errorf("artifact spec of type %T not implemented yet", t))
	}
}

func resolveArtifactComponentInputParameter(
	opts common.Options,
	artifactSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
	inputArtifactsIO []*apiv2.PipelineTask_InputOutputs_IOArtifact,
) (*apiv2.PipelineTask_InputOutputs_IOArtifact, error) {
	key := artifactSpec.GetComponentInputArtifact()
	if key == "" {
		return nil, fmt.Errorf("empty component input")
	}

	var matchingArtifactIO []*apiv2.PipelineTask_InputOutputs_IOArtifact
	for _, artifactIO := range inputArtifactsIO {
		ioKey := artifactIO.GetArtifactKey()
		if key == ioKey {
			matchingArtifactIO = append(matchingArtifactIO, artifactIO)
		}
	}
	if len(matchingArtifactIO) == 0 {
		return nil, ErrResolvedArtifactNull
	}

	if len(matchingArtifactIO) > 1 {
		var iterationScopedMatches []*apiv2.PipelineTask_InputOutputs_IOArtifact
		for _, artifactIO := range matchingArtifactIO {
			if artifactIO.GetProducer() != nil && artifactIO.GetProducer().Iteration != nil &&
				*artifactIO.GetProducer().Iteration == int64(opts.IterationIndex) {
				iterationScopedMatches = append(iterationScopedMatches, artifactIO)
			}
		}
		if len(iterationScopedMatches) > 0 {
			matchingArtifactIO = iterationScopedMatches
		}
	}
	if len(matchingArtifactIO) == 1 {
		return matchingArtifactIO[0], nil
	}

	artifacts := make([]*apiv2.Artifact, 0, len(matchingArtifactIO))
	for _, artifactIO := range matchingArtifactIO {
		artifacts = append(artifacts, artifactIO.GetArtifacts()...)
	}
	return &apiv2.PipelineTask_InputOutputs_IOArtifact{
		Artifacts:   artifacts,
		Type:        matchingArtifactIO[0].GetType(),
		ArtifactKey: key,
		Producer:    matchingArtifactIO[0].GetProducer(),
	}, nil

}

func resolveTaskOutputArtifact(
	opts common.Options,
	spec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
) (
	*apiv2.PipelineTask,
	*apiv2.PipelineTask_InputOutputs_IOArtifact,
	error,
) {
	tasks, err := getSubTasks(opts.ParentTask, opts.Run.Tasks, nil)
	if err != nil {
		return nil, nil, err
	}
	if tasks == nil {
		return nil, nil, fmt.Errorf("failed to get sub tasks for task %s", opts.ParentTask.Name)
	}
	producerTaskAmbiguousName := spec.GetTaskOutputArtifact().GetProducerTask()
	if producerTaskAmbiguousName == "" {
		return nil, nil, fmt.Errorf("producerTask task cannot be empty")
	}
	producerTaskUniqueName := getTaskNameWithTaskID(producerTaskAmbiguousName, opts.ParentTask.GetTaskId())
	if opts.IterationIndex >= 0 {
		producerTaskUniqueName = getTaskNameWithIterationIndex(producerTaskUniqueName, int64(opts.IterationIndex))
	}
	// producerTask is the specific task guaranteed to have the output artifact
	// producerTaskUniqueName may look something like "task_name_a_dag_id_1_idx_0"
	producerTask := tasks[producerTaskUniqueName]
	if producerTask == nil {
		return nil, nil, fmt.Errorf("producerTask task %s not found", producerTaskUniqueName)
	}
	outputKey := spec.GetTaskOutputArtifact().GetOutputArtifactKey()
	outputs := producerTask.GetOutputs().GetArtifacts()
	if len(outputs) == 0 && isZeroIterationLoopTask(producerTask) {
		return producerTask, emptyCollectedArtifactOutput(outputKey, producerTask.GetName()), nil
	}
	outputIO, err := findArtifactByProducerKeyInList(outputKey, producerTask.GetName(), outputs, canExportIterationCollection(producerTask))
	if err != nil {
		return nil, nil, err
	}
	if outputIO == nil {
		if isZeroIterationLoopTask(producerTask) {
			return producerTask, emptyCollectedArtifactOutput(outputKey, producerTask.GetName()), nil
		}
		return nil, nil, fmt.Errorf("output artifact %s not found", outputKey)
	}
	return producerTask, outputIO, nil
}

func emptyCollectedArtifactOutput(key, producerTaskName string) *apiv2.PipelineTask_InputOutputs_IOArtifact {
	return &apiv2.PipelineTask_InputOutputs_IOArtifact{
		Artifacts:   []*apiv2.Artifact{},
		Type:        apiv2.IOType_COLLECTED_INPUTS,
		ArtifactKey: key,
		Producer: &apiv2.IOProducer{
			TaskName: producerTaskName,
		},
	}
}

// resolveArtifactIterator handles Artifact Iterator Input resolution
func resolveArtifactIterator(
	opts common.Options,
	artifacts []ArtifactMetadata,
) ([]ArtifactMetadata, *int, error) {
	artifactIterator := opts.Task.GetArtifactIterator()
	// This should be the key input into the for loop task
	iteratorInputDefinitionKey := artifactIterator.GetItemInput()
	// Used to look up the Artifact from the resolved list
	// The key here should map to a ArtifactMetadata.Key that
	// was resolved in the prior loop.
	sourceInputArtifactKey := artifactIterator.GetItems().GetInputArtifact()
	artifactIO, err := findArtifactByIOKey(sourceInputArtifactKey, artifacts)
	if err != nil {
		return nil, nil, err
	}

	var artifactMetadataList []ArtifactMetadata
	for i, artifact := range artifactIO.Artifacts {
		am := ArtifactMetadata{
			Key: iteratorInputDefinitionKey,
			ArtifactIO: &apiv2.PipelineTask_InputOutputs_IOArtifact{
				// Iteration over artifact lists is not supported yet.
				Artifacts:   []*apiv2.Artifact{artifact},
				Type:        apiv2.IOType_ITERATOR_INPUT,
				ArtifactKey: iteratorInputDefinitionKey,
				Producer: &apiv2.IOProducer{
					TaskName:  opts.ParentTask.Name,
					Iteration: util.Int64Pointer(int64(i)),
				},
			},
			ArtifactIterator: artifactIterator,
		}
		artifactMetadataList = append(artifactMetadataList, am)
	}

	count := len(artifactIO.Artifacts)
	return artifactMetadataList, &count, nil
}

// generateUniqueTaskName generates a unique task name for a given task.
func generateUniqueTaskName(task, parentTask *apiv2.PipelineTask) (string, error) {
	if task == nil || task.Name == "" || parentTask == nil {
		return "", fmt.Errorf("parenttask and task can't be nil and task name cannot be empty")
	}
	taskName := getTaskNameWithTaskID(task.Name, parentTask.TaskId)
	if common.IsRuntimeIterationTask(task) {
		if task.TypeAttributes == nil || task.TypeAttributes.IterationIndex == nil {
			return "", fmt.Errorf("iteration index cannot be nil for loop iteration")
		}
		taskName = getTaskNameWithIterationIndex(taskName, *task.TypeAttributes.IterationIndex)
	} else if common.IsRuntimeIterationTask(parentTask) {
		if parentTask.TypeAttributes == nil || parentTask.TypeAttributes.IterationIndex == nil {
			return "", fmt.Errorf("iteration index cannot be nil for loop iteration")
		}
		taskName = getTaskNameWithIterationIndex(taskName, *parentTask.TypeAttributes.IterationIndex)
	}
	return taskName, nil
}

func getChildTasks(
	tasks []*apiv2.PipelineTask,
	parentTask *apiv2.PipelineTask,
) (map[string]*apiv2.PipelineTask, error) {
	if parentTask == nil {
		return nil, fmt.Errorf("parent task cannot be nil")
	}
	var taskMap = make(map[string]*apiv2.PipelineTask)
	for _, task := range tasks {
		if task.GetParentTaskId() == parentTask.GetTaskId() {
			taskName, err := generateUniqueTaskName(task, parentTask)
			if err != nil {
				return nil, err
			}
			if taskName == "" {
				return nil, fmt.Errorf("task name cannot be empty")
			}
			taskMap[taskName] = task
		}
	}
	return taskMap, nil
}

// getSubTasks creates a map of all subtasks under currentTask.
// The keys of the map are formed by concatenating the task name with the task id.
// If the task is a runtime iteration task, then the key is formed by concatenating
// the task name with the iteration index.
// So you may end up with a map of the form:
//
//	{
//	  "task_name_a_dag_id_1_idx_0": {
//	    ...
//	  },
//	  "task_name_a_dag_id_1_idx_1": {
//	    ...
//	  },
//	  "task_name_b_dag_id_2": {
//	    ...
//	  },
//	},
func getSubTasks(
	currentTask *apiv2.PipelineTask,
	allRuntasks []*apiv2.PipelineTask,
	flattenedTasks map[string]*apiv2.PipelineTask,
) (map[string]*apiv2.PipelineTask, error) {
	if flattenedTasks == nil {
		flattenedTasks = make(map[string]*apiv2.PipelineTask)
	}
	taskChildren, err := getChildTasks(allRuntasks, currentTask)
	if err != nil {
		return nil, fmt.Errorf("failed to get child tasks for task %s: %w", currentTask.Name, err)
	}
	for taskName, task := range taskChildren {
		flattenedTasks[taskName] = task
	}
	for _, task := range taskChildren {
		if task.Type != apiv2.PipelineTask_RUNTIME {
			flattenedTasks, err = getSubTasks(task, allRuntasks, flattenedTasks)
			if err != nil {
				return nil, err
			}
		}
	}
	return flattenedTasks, nil
}

func getTaskNameWithIterationIndex(taskName string, iterationIndex int64) string {
	return fmt.Sprintf("%s_idx_%d", taskName, iterationIndex)
}

func getTaskNameWithTaskID(taskName, taskID string) string {
	return fmt.Sprintf("%s_%s", taskName, taskID)
}

func findArtifactByProducerKeyInList(
	producerKey, producerTaskName string,
	artifactsIO []*apiv2.PipelineTask_InputOutputs_IOArtifact,
	collectIterations bool,
) (*apiv2.PipelineTask_InputOutputs_IOArtifact, error) {
	var artifactIOList []*apiv2.PipelineTask_InputOutputs_IOArtifact
	for _, artifactIO := range artifactsIO {
		if artifactIO.GetArtifactKey() == producerKey {
			artifactIOList = append(artifactIOList, artifactIO)
		}
	}
	if len(artifactIOList) == 0 {
		return nil, fmt.Errorf("artifact with producer key %s not found", producerKey)
	}

	if !collectIterations && len(artifactIOList) > 1 {
		return nil, fmt.Errorf("multiple artifacts with producer key %s outside a loop collection", producerKey)
	}
	if collectIterations && (len(artifactIOList) > 1 || artifactIOList[0].GetType() == apiv2.IOType_ITERATOR_OUTPUT) {
		hasCompleteIterationMetadata := true
		for _, artifactIO := range artifactIOList {
			if artifactIO.GetType() != apiv2.IOType_ITERATOR_OUTPUT {
				return nil, fmt.Errorf("encountered a non iterator output that has the same producer key (%s)", producerKey)
			}
			if artifactIO.GetProducer() == nil || artifactIO.GetProducer().Iteration == nil {
				hasCompleteIterationMetadata = false
			}
		}
		if len(artifactIOList) > 1 && hasCompleteIterationMetadata {
			sort.Slice(artifactIOList, func(i, j int) bool {
				return *artifactIOList[i].GetProducer().Iteration <
					*artifactIOList[j].GetProducer().Iteration
			})
		}

		var artifacts []*apiv2.Artifact
		for index, artifactIO := range artifactIOList {
			if hasCompleteIterationMetadata && index > 0 &&
				*artifactIO.GetProducer().Iteration ==
					*artifactIOList[index-1].GetProducer().Iteration {
				return nil, fmt.Errorf(
					"iterator outputs with producer key %s have duplicate iteration index %d",
					producerKey,
					*artifactIO.GetProducer().Iteration,
				)
			}
			artifacts = append(artifacts, artifactIO.Artifacts...)
		}
		ioType := apiv2.IOType_COLLECTED_INPUTS
		newArtifactIO := &apiv2.PipelineTask_InputOutputs_IOArtifact{
			Artifacts:   artifacts,
			Type:        ioType,
			ArtifactKey: producerKey,
			// This is unused by the caller
			Producer: &apiv2.IOProducer{
				TaskName: producerTaskName,
			},
		}
		return newArtifactIO, nil
	}
	return artifactIOList[0], nil
}
