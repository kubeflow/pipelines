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
	workspaceArtifacts map[string]bool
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
