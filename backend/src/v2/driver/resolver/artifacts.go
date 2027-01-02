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
	index := newRunIndex(opts.Run)
	var artifacts []ArtifactMetadata
	for key, artifactSpec := range opts.Task.GetInputs().GetArtifacts() {
		destination := opts.Component.GetInputDefinitions().GetArtifacts()[key]
		am, resolved, err := resolveArtifactInput(opts, key, artifactSpec, destination, index)
		if err != nil {
			return nil, err
		}
		if !resolved {
			continue
		}
		index.markWorkspaceArtifacts(&am)
		artifacts = append(artifacts, am)
	}
	return artifacts, nil
}

// resolveArtifactInput resolves one artifact input of opts.Task. It reports
// false when an optional input resolves to null.
func resolveArtifactInput(
	opts common.Options,
	key string,
	artifactSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
	destination *pipelinespec.ComponentInputsSpec_ArtifactSpec,
	index *runIndex,
) (ArtifactMetadata, bool, error) {
	if listSpec := artifactSpec.GetArtifactList(); listSpec != nil {
		if destination == nil {
			return ArtifactMetadata{}, false, fmt.Errorf("static artifact collection %q has no destination input definition", key)
		}
		if !destination.GetIsArtifactList() {
			return ArtifactMetadata{}, false, fmt.Errorf("static artifact collection %q requires an artifact-list destination", key)
		}
		members, err := resolveArtifactListMembers(opts, key, listSpec, opts.ParentTask.GetInputs().GetArtifacts(), index)
		if err != nil {
			return ArtifactMetadata{}, false, err
		}
		return members.metadata(key, artifactSpec, apiv2.IOType_COLLECTED_INPUTS), true, nil
	}

	if artifactSpec.GetComponentInputArtifact() != "" && destination.GetIsArtifactList() {
		forwarded, found, err := resolveForwardedArtifactList(opts, key, artifactSpec, index)
		if err != nil {
			return ArtifactMetadata{}, false, err
		}
		if found {
			return forwarded, true, nil
		}
	}

	binding, err := resolveInputArtifact(opts, key, artifactSpec, opts.ParentTask.GetInputs().GetArtifacts(), index)
	if err != nil {
		if errors.Is(err, ErrResolvedArtifactNull) && destination.GetIsOptional() {
			return ArtifactMetadata{}, false, nil
		}
		return ArtifactMetadata{}, false, err
	}
	if binding.io.GetProducer() == nil {
		return ArtifactMetadata{}, false, fmt.Errorf("producer cannot be nil")
	}
	return bindingMetadata(opts, key, artifactSpec, binding, binding.ioType), true, nil
}

// bindingMetadata builds the metadata of an input that one binding resolved.
func bindingMetadata(
	opts common.Options,
	key string,
	artifactSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
	binding artifactBinding,
	ioType apiv2.IOType,
) ArtifactMetadata {
	return ArtifactMetadata{
		Key:               key,
		InputArtifactSpec: artifactSpec,
		MemberIndexes:     binding.memberIndexes,
		ArtifactIO: &apiv2.PipelineTask_InputOutputs_IOArtifact{
			Artifacts:   binding.io.GetArtifacts(),
			Type:        ioType,
			ArtifactKey: key,
			Producer:    producerInIteration(binding.io.GetProducer(), opts.IterationIndex),
		},
	}
}

// resolveArtifactListMembers resolves each item of a static artifact list in
// spec order. inputArtifacts are the inputs of opts.ParentTask, the task whose
// scope the items reference.
func resolveArtifactListMembers(
	opts common.Options,
	inputName string,
	listSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec,
	inputArtifacts []*apiv2.PipelineTask_InputOutputs_IOArtifact,
	index *runIndex,
) (staticArtifactListMembers, error) {
	if len(listSpec.GetItems()) == 0 {
		return staticArtifactListMembers{}, fmt.Errorf("static artifact collection %q must contain at least one item", inputName)
	}
	inputsByKey := make(map[string][]*apiv2.PipelineTask_InputOutputs_IOArtifact)
	for _, input := range inputArtifacts {
		inputsByKey[input.GetArtifactKey()] = append(inputsByKey[input.GetArtifactKey()], input)
	}
	members := staticArtifactListMembers{}

	for itemIndex, item := range listSpec.GetItems() {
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
			return staticArtifactListMembers{}, artifactListItemError(inputName, itemIndex, fmt.Errorf("unsupported item kind %T", item.GetKind()))
		}

		binding, err := resolveInputArtifact(opts, inputName, scalarSpec, inputsByKey[item.GetComponentInputArtifact()], index)
		if err != nil {
			return staticArtifactListMembers{}, artifactListItemError(inputName, itemIndex, err)
		}
		if err := validateScalarArtifactMember(binding); err != nil {
			return staticArtifactListMembers{}, artifactListItemError(inputName, itemIndex, err)
		}
		if binding.io.GetProducer() == nil {
			return staticArtifactListMembers{}, artifactListItemError(inputName, itemIndex, errors.New("producer cannot be nil"))
		}
		for _, artifact := range binding.io.GetArtifacts() {
			members.add(artifact, binding.io.GetProducer(), itemIndex)
		}
	}
	return members, nil
}

// artifactListItemError reports err for one item of a static artifact list.
func artifactListItemError(inputName string, itemIndex int, err error) error {
	return fmt.Errorf("resolving artifact %q list item %d: %w", inputName, itemIndex, err)
}

// validateScalarArtifactMember checks that a static list member resolved to
// one scalar artifact. A Metrics output is stored as one artifact per logged
// metric, so several Metric artifacts of one output still form one member.
func validateScalarArtifactMember(binding artifactBinding) error {
	artifacts := binding.io.GetArtifacts()
	if len(artifacts) == 0 {
		return errors.New("expected one scalar artifact, got 0")
	}
	for _, memberIndex := range binding.memberIndexes {
		if memberIndex != binding.memberIndexes[0] {
			return errors.New("expected one scalar artifact, got a collection of several loop iterations")
		}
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

// resolveForwardedArtifactList resolves a list-typed component input that
// enclosing DAGs forward from a static list or from a collected loop output.
// Stored links keep neither list order, repeated members nor per-iteration
// grouping, so it follows the binding up through the pipeline spec and
// resolves the source again in that scope. It reports false when the binding
// comes from elsewhere.
func resolveForwardedArtifactList(
	opts common.Options,
	inputName string,
	artifactSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
	index *runIndex,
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
		scopeTaskSpec := scopePath.GetLast().GetTaskSpec()
		scopeInput := scopeTaskSpec.GetInputs().GetArtifacts()[key]
		if scopeInput == nil {
			return ArtifactMetadata{}, false, nil
		}
		outerTask := findRunTask(opts.Run.GetTasks(), scopeTask.GetParentTaskId())
		if outerKey := scopeInput.GetComponentInputArtifact(); outerKey != "" {
			key = outerKey
			scopeTask = outerTask
			continue
		}

		// outerOpts are the options the DAG task scopeTask resolved its inputs with.
		outerOpts := opts
		outerOpts.ParentTask = outerTask
		outerOpts.IterationIndex = taskIterationIndex(scopeTask)
		outerOpts.ScopePath = scopePath
		outerOpts.Task = scopeTaskSpec
		outerOpts.Component = scopePath.GetLast().GetComponentSpec()
		if listSpec := scopeInput.GetArtifactList(); listSpec != nil {
			if outerTask == nil {
				return ArtifactMetadata{}, false, fmt.Errorf(
					"resolving forwarded artifact list %q: parent of task %q not found", inputName, scopeTask.GetTaskId())
			}
			members, err := resolveArtifactListMembers(outerOpts, inputName, listSpec, outerTask.GetInputs().GetArtifacts(), index)
			if err != nil {
				return ArtifactMetadata{}, false, fmt.Errorf("resolving forwarded artifact list %q: %w", inputName, err)
			}
			return members.metadata(inputName, artifactSpec, apiv2.IOType_COMPONENT_INPUT), true, nil
		}

		// Only a collected output needs resolving again; the stored input
		// holds any other binding.
		if outerTask == nil || scopeInput.GetTaskOutputArtifact() == nil {
			return ArtifactMetadata{}, false, nil
		}
		binding, err := resolveTaskOutputArtifact(outerOpts, scopeInput, index)
		if err != nil || binding.ioType != apiv2.IOType_COLLECTED_INPUTS {
			return ArtifactMetadata{}, false, nil
		}
		return bindingMetadata(opts, inputName, artifactSpec, binding, apiv2.IOType_COMPONENT_INPUT), true, nil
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
	artifacts     []*apiv2.Artifact
	producers     []*apiv2.IOProducer
	memberIndexes []int
}

func (m *staticArtifactListMembers) add(artifact *apiv2.Artifact, producer *apiv2.IOProducer, memberIndex int) {
	m.artifacts = append(m.artifacts, artifact)
	m.producers = append(m.producers, producer)
	m.memberIndexes = append(m.memberIndexes, memberIndex)
}

func (m *staticArtifactListMembers) metadata(
	inputName string,
	artifactSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
	ioType apiv2.IOType,
) ArtifactMetadata {
	return ArtifactMetadata{
		Key:               inputName,
		ArtifactProducers: m.producers,
		MemberIndexes:     m.memberIndexes,
		InputArtifactSpec: artifactSpec,
		ArtifactIO: &apiv2.PipelineTask_InputOutputs_IOArtifact{
			Artifacts:   m.artifacts,
			Type:        ioType,
			ArtifactKey: inputName,
			Producer:    m.producers[0],
		},
	}
}

// artifactBinding is an artifact input that a single binding resolved.
type artifactBinding struct {
	io     *apiv2.PipelineTask_InputOutputs_IOArtifact
	ioType apiv2.IOType
	// memberIndexes groups io.Artifacts by loop iteration when the binding
	// collects a loop's outputs, and is nil otherwise.
	memberIndexes []int
}

// resolveInputArtifact resolves an artifact bound to a component input of
// opts.ParentTask or to an output of a task in its scope.
func resolveInputArtifact(
	opts common.Options,
	name string,
	artifactSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
	inputArtifacts []*apiv2.PipelineTask_InputOutputs_IOArtifact,
	index *runIndex,
) (artifactBinding, error) {
	artifactError := func(err error) error {
		return fmt.Errorf("failed to resolve input artifact %s with spec %s: %w", name, artifactSpec, err)
	}
	switch t := artifactSpec.Kind.(type) {
	case *pipelinespec.TaskInputsSpec_InputArtifactSpec_ComponentInputArtifact:
		artifactIO, err := resolveArtifactComponentInputParameter(opts, artifactSpec, inputArtifacts)
		if err != nil {
			return artifactBinding{}, artifactError(err)
		}
		return artifactBinding{io: artifactIO, ioType: apiv2.IOType_COMPONENT_INPUT}, nil
	case *pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact:
		return resolveTaskOutputArtifact(opts, artifactSpec, index)
	default:
		return artifactBinding{}, artifactError(fmt.Errorf("artifact spec of type %T not implemented yet", t))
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

// resolveTaskOutputArtifact resolves an artifact bound to an output of a task
// in opts.ParentTask's scope.
func resolveTaskOutputArtifact(
	opts common.Options,
	spec *pipelinespec.TaskInputsSpec_InputArtifactSpec,
	index *runIndex,
) (artifactBinding, error) {
	tasks, err := index.subTasksOf(opts.ParentTask)
	if err != nil {
		return artifactBinding{}, err
	}
	if tasks == nil {
		return artifactBinding{}, fmt.Errorf("failed to get sub tasks for task %s", opts.ParentTask.Name)
	}
	producerTaskAmbiguousName := spec.GetTaskOutputArtifact().GetProducerTask()
	if producerTaskAmbiguousName == "" {
		return artifactBinding{}, fmt.Errorf("producerTask task cannot be empty")
	}
	producerTaskUniqueName := siblingTaskKey(producerTaskAmbiguousName, opts.ParentTask, opts.IterationIndex)
	outputKey := spec.GetTaskOutputArtifact().GetOutputArtifactKey()
	// producerTask is the specific task guaranteed to have the output artifact
	// producerTaskUniqueName may look something like "task_name_a_dag_id_1_idx_0"
	producerTask := tasks[producerTaskUniqueName]
	if producerTask == nil {
		return artifactBinding{}, fmt.Errorf("producerTask task %s not found", producerTaskUniqueName)
	}
	outputs := producerTask.GetOutputs().GetArtifacts()
	if len(outputs) == 0 && isZeroIterationLoopTask(producerTask) {
		return artifactBinding{io: emptyCollectedArtifactOutput(outputKey, producerTask.GetName()), ioType: apiv2.IOType_COLLECTED_INPUTS}, nil
	}
	outputIO, memberIndexes, err := findArtifactByProducerKeyInList(outputKey, producerTask.GetName(), outputs, canExportIterationCollection(producerTask), index)
	if err != nil {
		return artifactBinding{}, err
	}
	if outputIO == nil {
		if isZeroIterationLoopTask(producerTask) {
			return artifactBinding{io: emptyCollectedArtifactOutput(outputKey, producerTask.GetName()), ioType: apiv2.IOType_COLLECTED_INPUTS}, nil
		}
		return artifactBinding{}, fmt.Errorf("output artifact %s not found", outputKey)
	}
	ioType := apiv2.IOType_TASK_OUTPUT_INPUT
	if outputIO.GetType() == apiv2.IOType_COLLECTED_INPUTS {
		ioType = apiv2.IOType_COLLECTED_INPUTS
		outputIO, memberIndexes = index.withEveryOccurrence(opts.ScopePath, producerTask, outputIO, memberIndexes)
	}
	return artifactBinding{io: outputIO, ioType: ioType, memberIndexes: memberIndexes}, nil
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

// resolveArtifactIterator resolves the items of the task's artifact
// iterator. Each list member is one item, so a Metrics member keeps all of its
// metric records in one iteration.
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
	source, err := findArtifactByIOKey(sourceInputArtifactKey, artifacts)
	if err != nil {
		return nil, nil, err
	}
	sourceArtifacts := source.ArtifactIO.GetArtifacts()
	members, err := source.Members()
	if err != nil {
		return nil, nil, err
	}
	if members == nil {
		// Without member grouping, each artifact is one item.
		for i := range sourceArtifacts {
			members = append(members, []int{i})
		}
	}
	inWorkspace := source.ArtifactDownloadedToWorkSpace
	if len(inWorkspace) != len(sourceArtifacts) {
		inWorkspace = nil
	}

	artifactMetadataList := make([]ArtifactMetadata, 0, len(members))
	for i, member := range members {
		am := ArtifactMetadata{
			Key: iteratorInputDefinitionKey,
			ArtifactIO: &apiv2.PipelineTask_InputOutputs_IOArtifact{
				Artifacts:   make([]*apiv2.Artifact, 0, len(member)),
				Type:        apiv2.IOType_ITERATOR_INPUT,
				ArtifactKey: iteratorInputDefinitionKey,
				Producer: &apiv2.IOProducer{
					TaskName:  opts.ParentTask.Name,
					Iteration: util.Int64Pointer(int64(i)),
				},
			},
			ArtifactIterator: artifactIterator,
		}
		for _, position := range member {
			am.ArtifactIO.Artifacts = append(am.ArtifactIO.Artifacts, sourceArtifacts[position])
			if inWorkspace != nil {
				am.ArtifactDownloadedToWorkSpace = append(am.ArtifactDownloadedToWorkSpace, inWorkspace[position])
			}
		}
		artifactMetadataList = append(artifactMetadataList, am)
	}

	count := len(artifactMetadataList)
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

// siblingTaskKey returns the getSubTasks key of the task named name in the
// DAG of parent, in loop iteration iterationIndex or outside a loop when it is
// negative.
func siblingTaskKey(name string, parent *apiv2.PipelineTask, iterationIndex int) string {
	key := getTaskNameWithTaskID(name, parent.GetTaskId())
	if iterationIndex >= 0 {
		key = getTaskNameWithIterationIndex(key, int64(iterationIndex))
	}
	return key
}

// findArtifactByProducerKeyInList returns the producer's output under
// producerKey. When collectIterations holds and the outputs are per-iteration
// collection entries, it concatenates them in iteration order and returns
// member indexes that group the artifacts by the output that produced them
// (see collectionMemberIndexes).
func findArtifactByProducerKeyInList(
	producerKey, producerTaskName string,
	artifactsIO []*apiv2.PipelineTask_InputOutputs_IOArtifact,
	collectIterations bool,
	index *runIndex,
) (*apiv2.PipelineTask_InputOutputs_IOArtifact, []int, error) {
	var artifactIOList []*apiv2.PipelineTask_InputOutputs_IOArtifact
	for _, artifactIO := range artifactsIO {
		if artifactIO.GetArtifactKey() == producerKey {
			artifactIOList = append(artifactIOList, artifactIO)
		}
	}
	if len(artifactIOList) == 0 {
		return nil, nil, fmt.Errorf("artifact with producer key %s not found", producerKey)
	}

	if !collectIterations && len(artifactIOList) > 1 {
		return nil, nil, fmt.Errorf("multiple artifacts with producer key %s outside a loop collection", producerKey)
	}
	if collectIterations && (len(artifactIOList) > 1 || artifactIOList[0].GetType() == apiv2.IOType_ITERATOR_OUTPUT) {
		hasCompleteIterationMetadata := true
		for _, artifactIO := range artifactIOList {
			if artifactIO.GetType() != apiv2.IOType_ITERATOR_OUTPUT {
				return nil, nil, fmt.Errorf("encountered a non iterator output that has the same producer key (%s)", producerKey)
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
		for entryIndex, artifactIO := range artifactIOList {
			if hasCompleteIterationMetadata && entryIndex > 0 &&
				*artifactIO.GetProducer().Iteration ==
					*artifactIOList[entryIndex-1].GetProducer().Iteration {
				return nil, nil, fmt.Errorf(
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
			Producer: &apiv2.IOProducer{
				TaskName: producerTaskName,
			},
		}
		return newArtifactIO, collectionMemberIndexes(artifactIOList, index), nil
	}
	return artifactIOList[0], nil, nil
}

// collectionMemberIndexes assigns the artifacts of collection entries, in
// order, to the outputs that produced them, for a collection whose
// occurrences cannot be traced (see withEveryOccurrence). Every leaf task instance in the
// loops contributes one output. A non-Metric artifact is a whole output. A
// Metrics output is stored as one Metric artifact per logged metric, which all
// belong to the task that recorded them. Nested loops store one entry per
// innermost iteration, holding the outputs of every outer iteration, so Metric
// artifacts are grouped by entry and creating task. When the creator is
// unknown, an entry's Metric artifacts form one output, as in a single loop.
func collectionMemberIndexes(entries []*apiv2.PipelineTask_InputOutputs_IOArtifact, index *runIndex) []int {
	type metricsOutput struct {
		entry   int
		creator string
	}
	metricsMembers := make(map[metricsOutput]int)
	var memberIndexes []int
	members := 0
	for entryIndex, entry := range entries {
		for _, artifact := range entry.GetArtifacts() {
			if artifact.GetType() != apiv2.Artifact_Metric {
				memberIndexes = append(memberIndexes, members)
				members++
				continue
			}
			output := metricsOutput{entry: entryIndex, creator: index.artifactCreator(artifact.GetArtifactId())}
			member, found := metricsMembers[output]
			if !found {
				member = members
				metricsMembers[output] = member
				members++
			}
			memberIndexes = append(memberIndexes, member)
		}
	}
	return memberIndexes
}

// collectionOccurrence is the output that one leaf task instance contributed
// to a loop collection. iteration is the innermost loop iteration recorded
// with the output, or nil when none is.
type collectionOccurrence struct {
	artifacts []*apiv2.Artifact
	iteration *int64
}

// withEveryOccurrence returns the collection that producer exports under the
// key of stored with one member per leaf task instance that contributed to
// it, and the member indexes of its artifacts. A collection stores one link
// per artifact and innermost loop iteration, so when cache hits reuse an
// artifact in several iterations of an outer loop, or of a loop over a
// sub-DAG, stored holds it once. Each leaf task instance keeps its own
// outputs, so the producer's output selectors are traced down to them. The
// order is that of stored: by innermost iteration, then by enclosing
// iterations. stored and storedMemberIndexes are returned when the instances
// cannot be traced or do not hold every artifact of stored.
func (r *runIndex) withEveryOccurrence(
	scope util.ScopePath,
	producer *apiv2.PipelineTask,
	stored *apiv2.PipelineTask_InputOutputs_IOArtifact,
	storedMemberIndexes []int,
) (*apiv2.PipelineTask_InputOutputs_IOArtifact, []int) {
	occurrences, found := r.collectionOccurrences(scope, producer, stored.GetArtifactKey())
	if !found || !holdsEveryArtifact(occurrences, stored.GetArtifacts()) {
		return stored, storedMemberIndexes
	}
	if everyOccurrenceHasIteration(occurrences) {
		sort.SliceStable(occurrences, func(i, j int) bool {
			return *occurrences[i].iteration < *occurrences[j].iteration
		})
	}
	var artifacts []*apiv2.Artifact
	var memberIndexes []int
	members := 0
	for _, occurrence := range occurrences {
		// A Metrics output is one Metric artifact per logged metric.
		metricsMember := -1
		for _, artifact := range occurrence.artifacts {
			member := members
			if artifact.GetType() == apiv2.Artifact_Metric {
				if metricsMember < 0 {
					metricsMember = members
					members++
				}
				member = metricsMember
			} else {
				members++
			}
			artifacts = append(artifacts, artifact)
			memberIndexes = append(memberIndexes, member)
		}
	}
	return &apiv2.PipelineTask_InputOutputs_IOArtifact{
		Artifacts:   artifacts,
		Type:        stored.GetType(),
		ArtifactKey: stored.GetArtifactKey(),
		Producer:    stored.GetProducer(),
	}, memberIndexes
}

// collectionOccurrences returns the outputs that the leaf task instances
// under group contributed to its output key, with loop iterations in
// ascending order. An output with several selectors, as for a dsl.OneOf, is
// traced through the one selector whose branch produced artifacts. It reports
// false when the outputs cannot be traced: the output has no selector, more
// than one of its selectors produced artifacts, or the run holds more than
// one instance of a task for one iteration.
func (r *runIndex) collectionOccurrences(
	scope util.ScopePath,
	group *apiv2.PipelineTask,
	outputKey string,
) ([]collectionOccurrence, bool) {
	if group.GetScopePath() == "" {
		return nil, false
	}
	groupScope, err := scope.WithDotNotation(group.GetScopePath())
	if err != nil {
		return nil, false
	}
	selectors := groupScope.GetLast().GetComponentSpec().GetDag().GetOutputs().GetArtifacts()[outputKey].GetArtifactSelectors()
	if len(selectors) == 0 {
		return nil, false
	}
	var traced []collectionOccurrence
	for _, selector := range selectors {
		occurrences, found := r.selectorOccurrences(scope, group, selector.GetProducerSubtask(), selector.GetOutputArtifactKey())
		if !found {
			return nil, false
		}
		if len(occurrences) == 0 {
			continue
		}
		if traced != nil {
			return nil, false
		}
		traced = occurrences
	}
	return traced, true
}

// selectorOccurrences returns the outputs that the leaf task instances under
// the childName tasks of group contributed to childKey.
func (r *runIndex) selectorOccurrences(
	scope util.ScopePath,
	group *apiv2.PipelineTask,
	childName, childKey string,
) ([]collectionOccurrence, bool) {
	var children []*apiv2.PipelineTask
	for _, child := range r.childrenOf(group) {
		if child.GetName() == childName {
			children = append(children, child)
		}
	}
	if group.GetType() == apiv2.PipelineTask_LOOP {
		sort.SliceStable(children, func(i, j int) bool {
			return taskIterationIndex(children[i]) < taskIterationIndex(children[j])
		})
		for i := 1; i < len(children); i++ {
			if taskIterationIndex(children[i]) == taskIterationIndex(children[i-1]) {
				return nil, false
			}
		}
	} else if len(children) > 1 {
		return nil, false
	}
	var occurrences []collectionOccurrence
	for _, child := range children {
		switch {
		case isLeafTask(child):
			occurrence, found := leafOccurrence(child, childKey)
			if !found {
				return nil, false
			}
			if len(occurrence.artifacts) > 0 {
				occurrences = append(occurrences, occurrence)
			}
		case isGroupTask(child):
			nested, found := r.collectionOccurrences(scope, child, childKey)
			if !found {
				return nil, false
			}
			// An output traced through a nested pipeline records no loop
			// iteration, so it takes that of the nearest enclosing loop.
			if iteration := int64(taskIterationIndex(child)); group.GetType() == apiv2.PipelineTask_LOOP && iteration >= 0 {
				for i := range nested {
					if nested[i].iteration == nil {
						nested[i].iteration = &iteration
					}
				}
			}
			occurrences = append(occurrences, nested...)
		default:
			return nil, false
		}
	}
	return occurrences, true
}

// leafOccurrence returns the output that the leaf task recorded under key. It
// reports false when the task recorded it with different iterations.
func leafOccurrence(task *apiv2.PipelineTask, key string) (collectionOccurrence, bool) {
	var occurrence collectionOccurrence
	first := true
	for _, output := range task.GetOutputs().GetArtifacts() {
		if output.GetArtifactKey() != key {
			continue
		}
		var iteration *int64
		if output.GetProducer() != nil {
			iteration = output.GetProducer().Iteration
		}
		if first {
			occurrence.iteration = iteration
			first = false
		} else if (iteration == nil) != (occurrence.iteration == nil) ||
			(iteration != nil && *iteration != *occurrence.iteration) {
			return collectionOccurrence{}, false
		}
		occurrence.artifacts = append(occurrence.artifacts, output.GetArtifacts()...)
	}
	return occurrence, true
}

func everyOccurrenceHasIteration(occurrences []collectionOccurrence) bool {
	for _, occurrence := range occurrences {
		if occurrence.iteration == nil {
			return false
		}
	}
	return true
}

// holdsEveryArtifact reports whether occurrences hold the same artifacts as
// stored, each at least as often as stored does.
func holdsEveryArtifact(occurrences []collectionOccurrence, stored []*apiv2.Artifact) bool {
	occurrenceCounts := make(map[string]int)
	for _, occurrence := range occurrences {
		for _, artifact := range occurrence.artifacts {
			if artifact.GetArtifactId() == "" {
				return false
			}
			occurrenceCounts[artifact.GetArtifactId()]++
		}
	}
	storedCounts := make(map[string]int)
	for _, artifact := range stored {
		if artifact.GetArtifactId() == "" {
			return false
		}
		storedCounts[artifact.GetArtifactId()]++
	}
	if len(storedCounts) != len(occurrenceCounts) {
		return false
	}
	for id, count := range storedCounts {
		if occurrenceCounts[id] < count {
			return false
		}
	}
	return true
}
