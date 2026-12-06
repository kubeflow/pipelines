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
	"errors"
	"fmt"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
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

// missingUpstreamOutputError reports a task output reference whose producer is
// absent from the reference's scope, or did not succeed and has no such output.
type missingUpstreamOutputError struct {
	producerTask string
	outputKey    string
	err          error
}

// Error returns the message of the underlying lookup error.
func (e *missingUpstreamOutputError) Error() string {
	return e.err.Error()
}

// Unwrap returns the underlying lookup error.
func (e *missingUpstreamOutputError) Unwrap() error {
	return e.err
}

// inputError reports that the input bound to the missing output is required.
func (e *missingUpstreamOutputError) inputError(input string) error {
	return fmt.Errorf("resolving input %q: upstream task %q did not produce output %q: %w",
		input, e.producerTask, e.outputKey, e.err)
}

// missingOutputError classifies err from looking up an output of producer, the
// task in the reference's scope, or nil when there is none. The output is
// missing unless the producer recorded it or succeeded: a successful producer
// must have its outputs, so err stays an ordinary error for it.
func missingOutputError(producerTaskName, outputKey string, producer *apiV2.PipelineTask, hasOutput bool, err error) error {
	if producer != nil && (hasOutput || producerSucceeded(producer)) {
		return err
	}
	return &missingUpstreamOutputError{producerTask: producerTaskName, outputKey: outputKey, err: err}
}

// producerSucceeded reports whether the task completed successfully.
func producerSucceeded(task *apiV2.PipelineTask) bool {
	return task.GetState() == apiV2.PipelineTask_SUCCEEDED || task.GetState() == apiV2.PipelineTask_CACHED
}

// ignoresUpstreamFailures reports whether the task runs once its upstream
// tasks complete, whether or not they succeeded, as exit handlers and tasks
// calling ignore_upstream_failure do.
func ignoresUpstreamFailures(task *pipelinespec.PipelineTaskSpec) bool {
	return task.GetTriggerPolicy().GetStrategy() == pipelinespec.PipelineTaskSpec_TriggerPolicy_ALL_UPSTREAM_TASKS_COMPLETED
}

// asMissingUpstreamOutput returns the missing upstream output behind err when
// task may replace it with the destination's default or omit the input. That
// requires a task that ignores upstream failures and has exactly one upstream
// task. Such a task runs as an exit hook of each upstream task, so with one it
// runs only after that task finished, even if the task's recorded state is
// stale, while with several it can run before another one is final.
func asMissingUpstreamOutput(task *pipelinespec.PipelineTaskSpec, err error) (*missingUpstreamOutputError, bool) {
	var missing *missingUpstreamOutputError
	if !errors.As(err, &missing) || !ignoresUpstreamFailures(task) || len(upstreamTasks(task)) != 1 {
		return nil, false
	}
	return missing, true
}

// upstreamTasks returns the names of the tasks that task depends on or reads
// outputs from, including the producers of static list items.
func upstreamTasks(task *pipelinespec.PipelineTaskSpec) map[string]bool {
	names := make(map[string]bool)
	add := func(name string) {
		if name != "" {
			names[name] = true
		}
	}
	for _, name := range task.GetDependentTasks() {
		add(name)
	}
	for _, parameter := range task.GetInputs().GetParameters() {
		add(parameter.GetTaskOutputParameter().GetProducerTask())
		for _, item := range parameter.GetParameterList().GetItems() {
			add(item.GetTaskOutputParameter().GetProducerTask())
		}
	}
	for _, artifact := range task.GetInputs().GetArtifacts() {
		add(artifact.GetTaskOutputArtifact().GetProducerTask())
		for _, item := range artifact.GetArtifactList().GetItems() {
			add(item.GetTaskOutputArtifact().GetProducerTask())
		}
	}
	return names
}
