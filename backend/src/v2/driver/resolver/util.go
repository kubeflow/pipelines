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
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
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
// opts.Task may replace it with the destination's default or omit the input.
// That requires a task that ignores upstream failures, which runs as an exit
// hook of each of its upstream tasks. With one upstream task the hook runs
// after that task finished, even if its recorded state is stale. With
// several, the hook of one can run while another still runs or retries, so
// each of them must be final (see taskFinal).
func asMissingUpstreamOutput(opts common.Options, err error, index *runIndex) (*missingUpstreamOutputError, bool) {
	var missing *missingUpstreamOutputError
	if !errors.As(err, &missing) || !ignoresUpstreamFailures(opts.Task) {
		return nil, false
	}
	if upstream := upstreamTasks(opts.Task); len(upstream) != 1 && !index.tasksFinal(opts, upstream) {
		return nil, false
	}
	return missing, true
}

// tasksFinal reports whether each named task, a sibling of opts.Task in the
// DAG of opts.ParentTask, is final.
func (r *runIndex) tasksFinal(opts common.Options, names map[string]bool) bool {
	path := opts.ScopePath.StringPath()
	if len(path) < 2 {
		return false
	}
	dagScope, err := opts.ScopePath.WithDotNotation(util.StringPathToDotNotation(path[:len(path)-1]))
	if err != nil {
		return false
	}
	specs := dagScope.GetLast().GetComponentSpec().GetDag().GetTasks()
	siblings, err := r.subTasksOf(opts.ParentTask)
	if err != nil {
		return false
	}
	for name := range names {
		task := siblings[siblingTaskKey(name, opts.ParentTask, opts.IterationIndex)]
		if task == nil || !r.taskFinal(opts.ScopePath, task, specs[name]) {
			return false
		}
	}
	return true
}

// taskFinal reports whether task, whose spec in its parent DAG is spec, can no
// longer change. It is conservative, so anything uncertain is not final:
//   - SUCCEEDED, CACHED and SKIPPED are final.
//   - A FAILED container or importer is final unless Argo may run it again
//     (see retriesFailedAttempts). Its launcher marks each failed attempt
//     FAILED and the next attempt keeps that state while it runs, so neither
//     the state nor the recorded pods show whether an attempt still runs.
//     Without a retry policy only the deployment's default retries apply,
//     which by default cover pod errors that leave the task RUNNING.
//   - A FAILED DAG, loop or condition is final once its driver failed before
//     it started any child, or once each task of its body, in every loop
//     iteration, has a final run task or can never start. The API marks a
//     group FAILED as soon as one child fails, while others still run or have
//     not started.
//   - Any other state, such as RUNNING, is not final.
func (r *runIndex) taskFinal(scope util.ScopePath, task *apiV2.PipelineTask, spec *pipelinespec.PipelineTaskSpec) bool {
	switch task.GetState() {
	case apiV2.PipelineTask_SUCCEEDED, apiV2.PipelineTask_CACHED, apiV2.PipelineTask_SKIPPED:
		return true
	case apiV2.PipelineTask_FAILED:
	default:
		return false
	}
	switch {
	case isLeafTask(task):
		return spec != nil && !retriesFailedAttempts(spec.GetRetryPolicy())
	case isGroupTask(task):
		return r.groupFinal(scope, task)
	default:
		return false
	}
}

// retriesFailedAttempts reports whether Argo may run a task with the retry
// policy again after an attempt failed. A failed launcher fails its pod, and
// Argo retries a failed pod under OnFailure, which is also its default, under
// Always, and under OnTransientError when the failure looks transient, which
// a deployment can widen. Only OnError keeps it failed.
func retriesFailedAttempts(policy *pipelinespec.PipelineTaskSpec_RetryPolicy) bool {
	return policy.GetMaxRetryCount() > 0 && policy.GetPolicy() != pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_ERROR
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

// bodyTask identifies a task of a group's body in one loop iteration, which is
// 0 outside a loop.
type bodyTask struct {
	name      string
	iteration int64
}

// groupBody returns the task specs of the body of the group task, or false
// when they cannot be found.
func groupBody(scope util.ScopePath, group *apiV2.PipelineTask) (map[string]*pipelinespec.PipelineTaskSpec, bool) {
	if group.GetScopePath() == "" {
		return nil, false
	}
	groupScope, err := scope.WithDotNotation(group.GetScopePath())
	if err != nil {
		return nil, false
	}
	return groupScope.GetLast().GetComponentSpec().GetDag().GetTasks(), true
}

// groupFinal reports whether the FAILED group task can no longer change: its
// driver failed before it started any child, or each task in its body, in
// every iteration when the group is a loop, has a final run task or can never
// start. Only a failed driver records a FAILED group without children: the API
// fails a group only for a failed child, and the reconciler never fails one.
// Argo then never runs the group's body, unless the deployment's default
// retries run the driver again (see taskFinal).
func (r *runIndex) groupFinal(scope util.ScopePath, group *apiV2.PipelineTask) bool {
	if group.GetState() == apiV2.PipelineTask_FAILED && len(r.childrenOf(group)) == 0 {
		return true
	}
	body, found := groupBody(scope, group)
	if !found {
		return false
	}
	iterations := int64(1)
	isLoop := group.GetType() == apiV2.PipelineTask_LOOP
	if isLoop {
		if group.GetTypeAttributes() == nil || group.GetTypeAttributes().IterationCount == nil {
			return false
		}
		iterations = group.GetTypeAttributes().GetIterationCount()
	}
	started := make(map[bodyTask]*apiV2.PipelineTask)
	for _, child := range r.childrenOf(group) {
		if !r.taskFinal(scope, child, body[child.GetName()]) {
			return false
		}
		key := bodyTask{name: child.GetName()}
		if isLoop {
			key.iteration = child.GetTypeAttributes().GetIterationIndex()
		}
		started[key] = child
	}
	visiting := make(map[bodyTask]bool)
	for name := range body {
		for iteration := range iterations {
			key := bodyTask{name: name, iteration: iteration}
			if started[key] == nil && !r.neverStarts(scope, body, started, key, visiting) {
				return false
			}
		}
	}
	return true
}

// neverStarts reports whether the body task at key, which has no run task, can
// never start. Argo starts it only after every task it depends on succeeded,
// so it never starts when one of them blocks its dependents or never starts
// either. A task that ignores upstream failures may still start. started holds
// the body's run tasks, which are all final, and visiting guards against
// dependency cycles.
func (r *runIndex) neverStarts(
	scope util.ScopePath,
	body map[string]*pipelinespec.PipelineTaskSpec,
	started map[bodyTask]*apiV2.PipelineTask,
	key bodyTask,
	visiting map[bodyTask]bool,
) bool {
	spec := body[key.name]
	if spec == nil || ignoresUpstreamFailures(spec) || visiting[key] {
		return false
	}
	visiting[key] = true
	defer delete(visiting, key)
	for _, dependency := range spec.GetDependentTasks() {
		dependencyKey := bodyTask{name: dependency, iteration: key.iteration}
		if task := started[dependencyKey]; task != nil {
			if r.blocksDependents(scope, task, body[dependency]) {
				return true
			}
		} else if r.neverStarts(scope, body, started, dependencyKey, visiting) {
			return true
		}
	}
	return false
}

// blocksDependents reports whether the final run task, whose spec is spec,
// keeps the tasks depending on it from starting. They require its Argo node to
// succeed. A FAILED container's node fails, and so does a FAILED group's,
// unless it failed only through exit hooks (see groupFailsNode). The node of
// a group that its own false trigger condition skipped, before it started any
// child, is skipped. A SKIPPED loop, such as one without iterations, and a
// group whose children were all skipped still have a succeeded node, and so
// may a SKIPPED container: a task that only runs a driver, such as PVC
// creation, keeps its node when its condition is false.
func (r *runIndex) blocksDependents(scope util.ScopePath, task *apiV2.PipelineTask, spec *pipelinespec.PipelineTaskSpec) bool {
	switch task.GetState() {
	case apiV2.PipelineTask_FAILED:
		return isLeafTask(task) || isGroupTask(task) && r.groupFailsNode(scope, task)
	case apiV2.PipelineTask_SKIPPED:
		return isGroupTask(task) && task.GetType() != apiV2.PipelineTask_LOOP &&
			spec.GetTriggerPolicy().GetCondition() != "" && len(r.childrenOf(task)) == 0
	default:
		return false
	}
}

// groupFailsNode reports whether the Argo node of the FAILED group task
// failed: its driver failed before it started any child, or a child failed its
// own node, in any iteration of a loop. A task that ignores upstream failures
// runs as an exit hook, and Argo leaves the group's node succeeded when only
// such a task failed, although the API marks the group FAILED.
func (r *runIndex) groupFailsNode(scope util.ScopePath, group *apiV2.PipelineTask) bool {
	children := r.childrenOf(group)
	if len(children) == 0 {
		return true
	}
	body, _ := groupBody(scope, group)
	for _, child := range children {
		spec := body[child.GetName()]
		if child.GetState() != apiV2.PipelineTask_FAILED || spec == nil || ignoresUpstreamFailures(spec) {
			continue
		}
		if isLeafTask(child) || isGroupTask(child) && r.groupFailsNode(scope, child) {
			return true
		}
	}
	return false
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
