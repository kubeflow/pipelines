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

package resolver

import (
	"fmt"

	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"google.golang.org/protobuf/proto"
)

func findParameterByIOKey(
	key string,
	pms []ParameterMetadata,
) (*apiV2.PipelineTask_InputOutputs_IOParameter, error) {
	for _, pm := range pms {
		if pm.ParameterIO.GetParameterKey() == key {
			return pm.ParameterIO, nil
		}
	}
	return nil, fmt.Errorf("parameter not found")
}

// findArtifactByIOKey returns the resolved artifact input with key.
func findArtifactByIOKey(
	key string,
	ams []ArtifactMetadata,
) (ArtifactMetadata, error) {
	for _, am := range ams {
		if am.Key == key {
			return am, nil
		}
	}
	return ArtifactMetadata{}, fmt.Errorf("artifact not found")
}

// producerInIteration returns producer recorded in the loop iteration
// iterationIndex, or producer itself outside a loop. It sets the iteration on
// a copy because producer can belong to stored task data that other inputs,
// such as static list members, share.
func producerInIteration(producer *apiV2.IOProducer, iterationIndex int) *apiV2.IOProducer {
	if iterationIndex < 0 {
		return producer
	}
	inIteration := proto.Clone(producer).(*apiV2.IOProducer)
	inIteration.Iteration = util.Int64Pointer(int64(iterationIndex))
	return inIteration
}

// runIndex memoizes lookups over a run's tasks during one input resolution,
// so the members of a list share them instead of rebuilding them per member.
type runIndex struct {
	tasks              []*apiV2.PipelineTask
	subTasks           map[*apiV2.PipelineTask]map[string]*apiV2.PipelineTask
	children           map[string][]*apiV2.PipelineTask
	workspaceArtifacts map[string]bool
	artifactCreators   map[string]string
}

// newRunIndex returns an empty index over the tasks of run.
func newRunIndex(run *apiV2.Run) *runIndex {
	return &runIndex{tasks: run.GetTasks()}
}

// subTasksOf returns getSubTasks for scope, building it once per scope task.
func (r *runIndex) subTasksOf(scope *apiV2.PipelineTask) (map[string]*apiV2.PipelineTask, error) {
	if tasks, ok := r.subTasks[scope]; ok {
		return tasks, nil
	}
	tasks, err := getSubTasks(scope, r.tasks, nil)
	if err != nil {
		return nil, err
	}
	if r.subTasks == nil {
		r.subTasks = make(map[*apiV2.PipelineTask]map[string]*apiV2.PipelineTask)
	}
	r.subTasks[scope] = tasks
	return tasks, nil
}

// childrenOf returns the run tasks whose parent is task.
func (r *runIndex) childrenOf(task *apiV2.PipelineTask) []*apiV2.PipelineTask {
	if r.children == nil {
		r.children = make(map[string][]*apiV2.PipelineTask)
		for _, child := range r.tasks {
			if parentID := child.GetParentTaskId(); parentID != "" {
				r.children[parentID] = append(r.children[parentID], child)
			}
		}
	}
	return r.children[task.GetTaskId()]
}

// workspaceArtifactIDs returns the IDs of the artifacts that importers in
// this run downloaded into the run's workspace. An importer records its
// output only after the download completes.
func (r *runIndex) workspaceArtifactIDs() map[string]bool {
	if r.workspaceArtifacts != nil {
		return r.workspaceArtifacts
	}
	r.workspaceArtifacts = make(map[string]bool)
	for _, task := range r.tasks {
		if task.GetType() != apiV2.PipelineTask_IMPORTER || !task.GetTypeAttributes().GetDownloadToWorkspace() {
			continue
		}
		for _, output := range task.GetOutputs().GetArtifacts() {
			for _, artifact := range output.GetArtifacts() {
				if artifact.GetArtifactId() != "" {
					r.workspaceArtifacts[artifact.GetArtifactId()] = true
				}
			}
		}
	}
	return r.workspaceArtifacts
}

// artifactCreator returns the ID of the container or importer task whose
// outputs hold the artifact, or "" when no such task is in the run. That task
// recorded the artifact; enclosing DAG and loop tasks only relay it. A cache
// hit holds the artifacts of the task it reused, so an artifact is attributed
// to the first such task in the run.
func (r *runIndex) artifactCreator(artifactID string) string {
	if r.artifactCreators == nil {
		r.artifactCreators = make(map[string]string)
		for _, task := range r.tasks {
			if !isLeafTask(task) {
				continue
			}
			for _, output := range task.GetOutputs().GetArtifacts() {
				for _, artifact := range output.GetArtifacts() {
					id := artifact.GetArtifactId()
					if _, found := r.artifactCreators[id]; id != "" && !found {
						r.artifactCreators[id] = task.GetTaskId()
					}
				}
			}
		}
	}
	return r.artifactCreators[artifactID]
}

// markWorkspaceArtifacts flags the artifacts of am that are in the run's
// workspace. Matching artifacts rather than producers keeps the residency of
// an imported artifact through component inputs, lists, collections and loop
// items.
func (r *runIndex) markWorkspaceArtifacts(am *ArtifactMetadata) {
	am.ArtifactDownloadedToWorkSpace = nil
	workspaceArtifacts := r.workspaceArtifactIDs()
	if len(workspaceArtifacts) == 0 {
		return
	}
	flags := make([]bool, len(am.ArtifactIO.GetArtifacts()))
	inWorkspace := false
	for i, artifact := range am.ArtifactIO.GetArtifacts() {
		flags[i] = workspaceArtifacts[artifact.GetArtifactId()]
		inWorkspace = inWorkspace || flags[i]
	}
	if inWorkspace {
		am.ArtifactDownloadedToWorkSpace = flags
	}
}

// isLeafTask reports whether task runs a container or an importer.
func isLeafTask(task *apiV2.PipelineTask) bool {
	return task.GetType() == apiV2.PipelineTask_RUNTIME || task.GetType() == apiV2.PipelineTask_IMPORTER
}

// isGroupTask reports whether task runs the body of a DAG component: a nested
// pipeline, loop, condition or exit handler.
func isGroupTask(task *apiV2.PipelineTask) bool {
	switch task.GetType() {
	case apiV2.PipelineTask_DAG, apiV2.PipelineTask_LOOP, apiV2.PipelineTask_CONDITION,
		apiV2.PipelineTask_CONDITION_BRANCH, apiV2.PipelineTask_EXIT_HANDLER:
		return true
	default:
		return false
	}
}
