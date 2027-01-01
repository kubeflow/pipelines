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
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"unicode/utf8"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"google.golang.org/protobuf/encoding/protojson"
)

// LegacyTask holds KFP-owned fields from the pre-migration tasks table.
type LegacyTask struct {
	ExecutionID                                      int64
	RunUUID, Namespace, PodName, State, StateHistory string
	CreatedAtInSec, StartedInSec, FinishedInSec      int64
	UUID, Name, ParentTaskUUID, PipelineName         string
	Fingerprint, MLMDInputs, MLMDOutputs             string
	ChildrenPods, Payload                            string
}

// Skip records one source entity omitted from the native graph.
type Skip struct {
	Kind   string `json:"kind"`
	ID     int64  `json:"id"`
	Reason string `json:"reason"`
	Source string `json:"source,omitempty"`
}

// Plan is the native graph prepared from one stable source snapshot.
type Plan struct {
	Tasks             []model.Task
	Artifacts         []model.Artifact
	artifactSizes     []int
	Links             []model.ArtifactTask
	Skipped           []Skip
	Warnings          []string
	sourceByUUID      map[string]string
	unverifiedInputs  map[string]bool
	unverifiedOutputs map[string]bool
}

func runContext(contexts []*pb.Context, runs map[string]string) (string, error) {
	var run string
	for _, entry := range contexts {
		if entry.GetType() != "system.PipelineRun" {
			continue
		}
		name := entry.GetName()
		if name == "" {
			continue
		}
		if run != "" && run != name {
			return "", fmt.Errorf("multiple PipelineRun contexts identify different runs")
		}
		run = name
	}
	if _, exists := runs[run]; run == "" || !exists {
		return "", fmt.Errorf("PipelineRun context has no KFP run_details row")
	}
	return run, nil
}

type executionOwner struct {
	run string
	err error
}

func resolveExecutionOwnership(snapshot *Snapshot, runs map[string]string) map[int64]executionOwner {
	if snapshot == nil {
		return nil
	}
	owners := make(map[int64]executionOwner, len(snapshot.Executions))
	for _, execution := range snapshot.Executions {
		id := execution.GetId()
		run, err := runContext(snapshot.Contexts[id], runs)
		if err == nil {
			namespace := propertyString(execution.GetCustomProperties(), "namespace")
			if namespace != "" && namespace != model.NoNamespace && namespace != runs[run] {
				err = fmt.Errorf("MLMD execution namespace differs from its KFP run")
			}
		}
		owners[id] = executionOwner{run: run, err: err}
	}
	return owners
}

func legacyState(value string) (model.TaskStatus, error) {
	states := map[string]apiv2.PipelineTask_TaskState{
		"":                          apiv2.PipelineTask_RUNTIME_STATE_UNSPECIFIED,
		"RUNTIME_STATE_UNSPECIFIED": apiv2.PipelineTask_RUNTIME_STATE_UNSPECIFIED,
		"UNSPECIFIED":               apiv2.PipelineTask_RUNTIME_STATE_UNSPECIFIED,
		"RUNNING":                   apiv2.PipelineTask_RUNNING,
		"SUCCEEDED":                 apiv2.PipelineTask_SUCCEEDED,
		"SKIPPED":                   apiv2.PipelineTask_SKIPPED,
		"FAILED":                    apiv2.PipelineTask_FAILED,
		"CACHED":                    apiv2.PipelineTask_CACHED,
	}
	state, found := states[value]
	if !found {
		return 0, fmt.Errorf("unsupported KFP task state %q", value)
	}
	return model.TaskStatus(state), nil
}

func legacyTaskOwnerError(source LegacyTask, run, namespace string) error {
	if source.RunUUID != run {
		return fmt.Errorf("KFP task run %q differs from MLMD run %q", source.RunUUID, run)
	}
	if source.Namespace != "" && source.Namespace != model.NoNamespace && source.Namespace != namespace {
		return fmt.Errorf("legacy cache row namespace %q differs from run namespace %q", source.Namespace, namespace)
	}
	return nil
}

func reconcileLegacyTasks(runs map[string]string, ownership map[int64]executionOwner, candidates map[int64][]LegacyTask) (map[int64]LegacyTask, []Skip, error) {
	legacy := make(map[int64]LegacyTask, len(candidates))
	var skipped []Skip
	for _, id := range slices.Sorted(maps.Keys(candidates)) {
		rows := candidates[id]
		owner, exists := ownership[id]
		if !exists {
			return nil, nil, fmt.Errorf("verify MLMD source: execution %d referenced by legacy task %s in KFP run %s is missing; use the installation's MLMD store or restore its backup", id, rows[0].UUID, rows[0].RunUUID)
		}
		if owner.err != nil {
			return nil, nil, fmt.Errorf("verify MLMD source: execution %d referenced by legacy task %s in KFP run %s has unverified ownership: %w", id, rows[0].UUID, rows[0].RunUUID, owner.err)
		}
		var matching []LegacyTask
		for _, row := range rows {
			if legacyTaskOwnerError(row, owner.run, runs[owner.run]) != nil {
				skipped = append(skipped, Skip{Kind: "legacy_cache_row", ID: id, Source: row.UUID, Reason: "legacy cache row does not match the verified MLMD run or namespace"})
				continue
			}
			matching = append(matching, row)
		}
		switch len(matching) {
		case 0:
			return nil, nil, fmt.Errorf("verify MLMD source: execution %d belongs to KFP run %s but no legacy reference matches its run and namespace (for example, task %s has run %s); use the installation's MLMD store and verify legacy references",
				id, owner.run, rows[0].UUID, rows[0].RunUUID)
		case 1:
			legacy[id] = matching[0]
		default:
			for _, row := range matching {
				skipped = append(skipped, Skip{Kind: "legacy_cache_row", ID: id, Source: row.UUID, Reason: "ambiguous MLMD execution join"})
			}
		}
	}

	// With no explicit references, require source evidence only when KFP has run history.
	if len(candidates) == 0 && len(runs) != 0 {
		for _, owner := range ownership {
			if owner.err == nil {
				return legacy, skipped, nil
			}
		}
		return nil, nil, fmt.Errorf("verify MLMD source: no execution belongs to a persisted KFP run; use the installation's MLMD store and verify the run history before migration")
	}
	return legacy, skipped, nil
}

func mergeLegacy(task *model.Task, source LegacyTask, execution *pb.Execution) error {
	if err := legacyTaskOwnerError(source, task.RunUUID, task.Namespace); err != nil {
		return err
	}
	if source.PodName != "" {
		pod := map[string]any{"name": source.PodName}
		if uid := propertyString(execution.GetCustomProperties(), "pod_uid"); uid != "" && source.PodName == propertyString(execution.GetCustomProperties(), "pod_name") {
			pod["uid"] = uid
		}
		task.Pods = model.JSONSlice{pod}
	}
	if source.CreatedAtInSec != 0 {
		task.CreatedAtInSec = source.CreatedAtInSec
	}
	if source.StartedInSec != 0 {
		task.StartedInSec = source.StartedInSec
	}
	if source.FinishedInSec != 0 {
		task.FinishedInSec = source.FinishedInSec
	}
	if source.State != "" && source.State != "RUNTIME_STATE_UNSPECIFIED" && source.State != "UNSPECIFIED" {
		state, err := legacyState(source.State)
		if err != nil {
			return err
		}
		task.State = state
	}
	if source.StateHistory != "" {
		var history model.JSONSlice
		if err := json.Unmarshal([]byte(source.StateHistory), &history); err != nil {
			return fmt.Errorf("decode KFP state history: %w", err)
		}
		for i, entry := range history {
			if entry == nil {
				return fmt.Errorf("decode KFP state history: entry %d is null", i)
			}
			// Unknown fields mean another history format, so keep this check strict.
			raw, err := json.Marshal(entry)
			if err == nil {
				err = protojson.Unmarshal(raw, &apiv2.PipelineTask_TaskStatus{})
			}
			if err != nil {
				return fmt.Errorf("decode KFP state history: entry %d is not a native task status", i)
			}
		}
		task.StateHistory = history
	}
	if extra := legacyProperties(source, task); len(extra) != 0 {
		if task.StatusMetadata == nil {
			task.StatusMetadata = model.JSONData{}
		}
		custom, _ := task.StatusMetadata["customProperties"].(map[string]any)
		if custom == nil {
			custom = map[string]any{}
		}
		for key, value := range extra {
			custom["legacy_task."+key] = value
		}
		task.StatusMetadata["customProperties"] = custom
	}
	return nil
}

func legacyProperties(source LegacyTask, task *model.Task) map[string]any {
	extra := map[string]any{}
	for key, value := range map[string]string{
		"pipelineName": source.PipelineName,
		"mlmdInputs":   source.MLMDInputs, "mlmdOutputs": source.MLMDOutputs,
		"childrenPods": source.ChildrenPods, "payload": source.Payload,
	} {
		if value != "" {
			extra[key] = value
		}
	}
	if source.UUID != "" && source.UUID != task.UUID {
		extra["sourceTaskUUID"] = source.UUID
	}
	if source.Name != "" && source.Name != task.Name {
		extra["sourceTaskName"] = source.Name
	}
	legacyFingerprint := ""
	if custom, ok := task.StatusMetadata["customProperties"].(map[string]any); ok {
		legacyFingerprint, _ = custom["legacy_cache_fingerprint"].(string)
	}
	if source.Fingerprint != "" && source.Fingerprint != legacyFingerprint {
		extra["sourceFingerprint"] = source.Fingerprint
	}
	if source.ParentTaskUUID != "" {
		extra["sourceParentTaskUUID"] = source.ParentTaskUUID
	}
	return extra
}

func eventSource(event *pb.Event) string {
	// The MLMD wire event has no numeric Event.id.
	return fmt.Sprintf("execution=%d artifact=%d type=%s time=%d path=%s",
		event.GetExecutionId(), event.GetArtifactId(), event.GetType(), event.GetMillisecondsSinceEpoch(), event.GetPath())
}

func (plan *Plan) skipEvent(event *pb.Event, reason string) {
	plan.Skipped = append(plan.Skipped, Skip{Kind: "event", ID: event.GetExecutionId(), Reason: reason, Source: eventSource(event)})
}

func (plan *Plan) skipUnverifiedEvent(event *pb.Event, reason string) {
	switch event.GetType() {
	case pb.Event_INPUT:
		if plan.unverifiedInputs == nil {
			plan.unverifiedInputs = map[string]bool{}
		}
		plan.unverifiedInputs[ExecutionUUID(event.GetExecutionId())] = true
	case pb.Event_OUTPUT:
		if plan.unverifiedOutputs == nil {
			plan.unverifiedOutputs = map[string]bool{}
		}
		plan.unverifiedOutputs[ExecutionUUID(event.GetExecutionId())] = true
	}
	plan.skipEvent(event, reason)
}

// BuildPlan joins MLMD entities to KFP runs and legacy task rows. It only
// includes events whose task and artifact both survived source validation.
func BuildPlan(snapshot *Snapshot, runs map[string]string, legacy map[int64]LegacyTask) Plan {
	return buildPlan(snapshot, runs, resolveExecutionOwnership(snapshot, runs), legacy, nil, true)
}

type terminalRun struct {
	state      model.RuntimeState
	finishedAt int64
}

func verifiedCanceledImport(execution *pb.Execution, runUUID string, terminal terminalRun, run *cacheRun) bool {
	if terminal.state != model.RuntimeStateCanceled || run == nil || run.importedFrom == "" {
		return false
	}
	properties := execution.GetCustomProperties()
	if propertyString(properties, "kfp_transfer_source") != run.importedFrom {
		return false
	}
	var original map[string]any
	return json.Unmarshal([]byte(propertyString(properties, "kfp_transfer_original")), &original) == nil &&
		original["name"] == "run/"+runUUID && original["last_known_state"] == "CANCELED"
}

type artifactContextLookup func(int64) ([]*pb.Context, error)

const noDirectArtifactOwner = "no verified KFP run owns the artifact by direct attribution"

func attributedArtifactNamespace(contexts []*pb.Context, runs map[string]string) (namespace, skipReason string) {
	found := false
	for _, entry := range contexts {
		if entry.GetType() != "system.PipelineRun" || entry.GetName() == "" {
			continue
		}
		runNamespace, known := runs[entry.GetName()]
		if !known {
			continue
		}
		sourceNamespace := propertyString(entry.GetCustomProperties(), "namespace")
		if sourceNamespace != "" && sourceNamespace != model.NoNamespace && sourceNamespace != runNamespace {
			return "", "MLMD artifact run context namespace differs from its KFP run"
		}
		if found && namespace != runNamespace {
			return "", "source artifact spans KFP namespaces"
		}
		namespace, found = runNamespace, true
	}
	if !found {
		return "", noDirectArtifactOwner
	}
	return namespace, ""
}

type runPayloadLoader func(runIDs []string) (map[string]*cacheRun, error)

func buildPlan(snapshot *Snapshot, runs map[string]string, ownership map[int64]executionOwner, legacy map[int64]LegacyTask, terminalRuns map[string]terminalRun, multiUser bool) Plan {
	plan, _ := buildPlanWithArtifactLookup(snapshot, runs, ownership, legacy, terminalRuns, nil, multiUser, nil)
	return plan
}

// cyclicParentEdges returns the children whose parent edges belong to a cycle.
// Each retained task has at most one parent, so each chain needs one walk.
func cyclicParentEdges(tasks map[int64]model.Task, parents map[int64]int64) map[int64]bool {
	walkedFrom := map[int64]int64{}
	cyclic := map[int64]bool{}
	for start := range tasks {
		for id := start; ; id = parents[id] {
			if _, hasParent := parents[id]; !hasParent {
				break
			}
			if previousStart, seen := walkedFrom[id]; seen {
				if previousStart == start {
					cyclic[id] = true
					for member := parents[id]; member != id; member = parents[member] {
						cyclic[member] = true
					}
				}
				break
			}
			walkedFrom[id] = start
		}
	}
	return cyclic
}

func buildPlanWithArtifactLookup(snapshot *Snapshot, runs map[string]string, ownership map[int64]executionOwner, legacy map[int64]LegacyTask, terminalRuns map[string]terminalRun, loadRunPayloads runPayloadLoader, multiUser bool, lookup artifactContextLookup) (Plan, error) {
	plan := Plan{}
	if snapshot == nil {
		return plan, nil
	}
	plan.sourceByUUID = make(map[string]string)
	tasks := map[int64]model.Task{}
	parents := map[int64]int64{}
	detached := map[string]bool{}
	verifiedRoots := map[string]bool{}
	iterations := map[int64]int64{}
	legacyJoinErrors := map[int64]error{}
	outputAttempts := map[int64]string{}
	for _, execution := range snapshot.Executions {
		id := execution.GetId()
		owner := ownership[id]
		if owner.err != nil {
			plan.Skipped = append(plan.Skipped, Skip{Kind: "execution", ID: id, Reason: owner.err.Error()})
			continue
		}
		runUUID := owner.run
		namespace := runs[runUUID]
		task, parent, err := TransformExecution(execution, runUUID, namespace)
		if err != nil {
			plan.Skipped = append(plan.Skipped, Skip{Kind: "execution", ID: id, Reason: err.Error()})
			continue
		}
		if source, ok := legacy[id]; ok {
			merged := task
			if err := mergeLegacy(&merged, source, execution); err != nil {
				legacyJoinErrors[id] = err
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("execution %d: ignored legacy cache row %s: %v", id, source.UUID, err))
			} else {
				task = merged
			}
		}
		if task.Type == model.TaskType(apiv2.PipelineTask_ROOT) &&
			execution.GetName() == "run/"+runUUID && execution.GetLastKnownState() == pb.Execution_RUNNING {
			run := terminalRuns[runUUID]
			switch run.state {
			case model.RuntimeStateSucceeded:
				task.State = model.TaskStatus(apiv2.PipelineTask_SUCCEEDED)
			case model.RuntimeStateFailed:
				task.State = model.TaskStatus(apiv2.PipelineTask_FAILED)
			}
			if (run.state == model.RuntimeStateSucceeded || run.state == model.RuntimeStateFailed) && task.FinishedInSec == 0 {
				task.FinishedInSec = run.finishedAt
			}
		}
		if propertyString(execution.GetCustomProperties(), "display_name") == "" {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("execution %d has no display_name; using an empty display name", id))
		}
		tasks[id] = task
		if execution.GetLastKnownState() == pb.Execution_COMPLETE {
			props := execution.GetCustomProperties()
			if marker := propertyString(props, "output_artifact_pod_uid"); marker != "" {
				if marker != propertyString(props, "pod_uid") {
					marker = "" // An older launcher published untagged outputs after rollback.
				}
				outputAttempts[id] = marker
			}
		}
		if task.Type == model.TaskType(apiv2.PipelineTask_ROOT) && execution.GetName() == "run/"+runUUID {
			verifiedRoots[task.UUID] = true
		}
		if value, ok := execution.GetCustomProperties()["iteration_index"].GetValue().(*pb.Value_IntValue); ok && value.IntValue >= 0 {
			iterations[id] = value.IntValue
		}
		if parent != 0 {
			parents[id] = parent
		}
	}
	for changed := true; changed; {
		changed = false
		for id, parent := range parents {
			if _, childExists := tasks[id]; !childExists {
				continue
			}
			if parentOwner, found := ownership[parent]; found && parentOwner.err == nil && parentOwner.run != ownership[id].run {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("execution %d: ignored cross-run parent %d", id, parent))
				detached[ExecutionUUID(id)] = true
				delete(parents, id)
				continue
			}
			if _, found := tasks[parent]; !found {
				plan.Skipped = append(plan.Skipped, Skip{Kind: "execution", ID: id, Reason: "parent execution " + strconv.FormatInt(parent, 10) + " is absent from the same run"})
				delete(tasks, id)
				changed = true
			}
		}
	}
	cyclic := cyclicParentEdges(tasks, parents)
	for id, parent := range parents {
		task, found := tasks[id]
		if !found {
			continue
		}
		if cyclic[id] {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("execution %d: ignored cyclic parent %d", id, parent))
			continue
		}
		parentTask := tasks[parent]
		if task.Type == model.TaskType(apiv2.PipelineTask_CONDITION) &&
			parentTask.Type != model.TaskType(apiv2.PipelineTask_CONDITION_BRANCH) &&
			(parentTask.Type != model.TaskType(apiv2.PipelineTask_ROOT) || !releasedConditionName.MatchString(task.Name)) {
			task.Type = model.TaskType(apiv2.PipelineTask_DAG)
		}
		parentUUID := parentTask.UUID
		task.ParentTaskUUID = &parentUUID
		tasks[id] = task
	}
	// Parent pruning determines which runs still need saved payloads.
	var cacheRuns map[string]*cacheRun
	if loadRunPayloads != nil && len(tasks) != 0 {
		retainedRuns := map[string]struct{}{}
		for _, task := range tasks {
			retainedRuns[task.RunUUID] = struct{}{}
		}
		var err error
		cacheRuns, err = loadRunPayloads(slices.Sorted(maps.Keys(retainedRuns)))
		if err != nil {
			return Plan{}, err
		}
	}
	for _, execution := range snapshot.Executions {
		id := execution.GetId()
		if task, found := tasks[id]; found {
			if task.Type == model.TaskType(apiv2.PipelineTask_ROOT) && execution.GetLastKnownState() == pb.Execution_CANCELED &&
				verifiedCanceledImport(execution, task.RunUUID, terminalRuns[task.RunUUID], cacheRuns[task.RunUUID]) {
				task.State = model.TaskStatus(apiv2.PipelineTask_FAILED)
			}
			if task.State == model.TaskStatus(apiv2.PipelineTask_CACHED) {
				producerID, _ := strconv.ParseInt(propertyString(execution.GetCustomProperties(), "cached_execution_id"), 10, 64)
				if producer, ok := tasks[producerID]; producerID != id && ok && producer.Namespace == task.Namespace {
					task.CachedTaskUUID = &producer.UUID
				} else if producerID != 0 {
					plan.Warnings = append(plan.Warnings, fmt.Sprintf("execution %d: cached producer %d could not be verified", id, producerID))
				}
			}
			tasks[id] = task
		}
	}
	projectStaleDAGStates(tasks, parents, snapshot.Executions, terminalRuns)
	for _, execution := range snapshot.Executions {
		id := execution.GetId()
		if task, found := tasks[id]; found {
			plan.Tasks = append(plan.Tasks, task)
			plan.sourceByUUID[task.UUID] = fmt.Sprintf("MLMD execution %d", id)
		}
	}
	for id, row := range legacy {
		reason := "no verified migrated execution"
		if err := legacyJoinErrors[id]; err != nil {
			reason = err.Error()
		} else if _, retained := tasks[id]; retained {
			continue
		}
		plan.Skipped = append(plan.Skipped, Skip{Kind: "legacy_cache_row", ID: id, Source: row.UUID, Reason: reason})
	}
	artifactSources := map[int64]*pb.Artifact{}
	for _, artifact := range snapshot.Artifacts {
		artifactSources[artifact.GetId()] = artifact
	}
	artifactNamespace := map[int64]string{}
	conflictingArtifact := map[int64]bool{}
	ownershipEvent := map[int64]pb.Event_Type{}
	for _, event := range snapshot.Events {
		task, found := tasks[event.GetExecutionId()]
		if !found {
			continue
		}
		if conflictingArtifact[event.GetArtifactId()] {
			continue
		}
		if previous, seen := artifactNamespace[event.GetArtifactId()]; seen && previous != task.Namespace {
			plan.Skipped = append(plan.Skipped, Skip{Kind: "artifact", ID: event.GetArtifactId(), Reason: "source artifact spans KFP namespaces"})
			delete(artifactNamespace, event.GetArtifactId())
			conflictingArtifact[event.GetArtifactId()] = true
			continue
		}
		artifactNamespace[event.GetArtifactId()] = task.Namespace
		id := event.GetArtifactId()
		switch event.GetType() {
		case pb.Event_OUTPUT:
			ownershipEvent[id] = pb.Event_OUTPUT
		case pb.Event_INPUT:
			if ownershipEvent[id] != pb.Event_OUTPUT {
				ownershipEvent[id] = pb.Event_INPUT
			}
		}
	}
	for _, artifact := range snapshot.Artifacts {
		id := artifact.GetId()
		namespace, found := artifactNamespace[id]
		if lookup != nil && !conflictingArtifact[id] && (!found || ownershipEvent[id] == pb.Event_INPUT) {
			contexts, err := lookup(id)
			if err != nil {
				return Plan{}, err
			}
			attributedNamespace, reason := attributedArtifactNamespace(contexts, runs)
			if found && reason == "" && namespace != attributedNamespace {
				reason = "artifact input namespace differs from its direct KFP run attribution"
			}
			switch {
			case found && reason == noDirectArtifactOwner:
				// Preserve existing input ownership when direct attribution is absent.
			case reason != "":
				delete(artifactNamespace, id)
				plan.Skipped = append(plan.Skipped, Skip{Kind: "artifact", ID: id, Reason: reason})
				continue
			default:
				namespace, found = attributedNamespace, true
				artifactNamespace[id] = namespace
			}
		}
		if found {
			// Ownership was checked using the original KFP namespaces.
			// Native artifact storage uses a shared namespace in single-user mode.
			if !multiUser {
				namespace = ""
			}
			rows, unnamedMetric := transformArtifact(artifact, namespace)
			if len(rows) == 0 {
				reason := "metrics artifact has no scalar numeric property"
				if unnamedMetric {
					reason = "metrics artifact has no named scalar numeric property"
				}
				plan.Skipped = append(plan.Skipped, Skip{Kind: "artifact", ID: id, Reason: reason})
				delete(artifactNamespace, id)
				continue
			}
			if unnamedMetric {
				plan.Skipped = append(plan.Skipped, Skip{
					Kind: "metric", ID: id, Source: fmt.Sprintf(`mlmd.artifact_properties[artifact_id=%d,name=""]`, id),
					Reason: "scalar metric name is empty",
				})
			}
			if rows[0].Name == "" {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("artifact %d has no source name", artifact.GetId()))
			}
			invalid := utf8.RuneCountInString(artifact.GetUri()) > 2048 || utf8.RuneCountInString(namespace) > 63
			for _, row := range rows {
				if utf8.RuneCountInString(row.Name) > artifactNameMaxChars {
					invalid = true
				}
			}
			if invalid {
				plan.Skipped = append(plan.Skipped, Skip{Kind: "artifact", ID: artifact.GetId(), Reason: "artifact exceeds native URI, name, or namespace width"})
				delete(artifactNamespace, artifact.GetId())
				continue
			}
			// The primary row's metadata includes every retained scalar metric.
			for name, value := range rows[0].Metadata {
				if number, ok := value.(float64); ok && (math.IsNaN(number) || math.IsInf(number, 0)) {
					return Plan{}, fmt.Errorf("MLMD artifact %d property %q has non-finite numeric value %v; correct the source value before retrying", id, name, number)
				}
			}
			plan.Artifacts = append(plan.Artifacts, rows...)
			plan.artifactSizes = append(plan.artifactSizes, len(rows))
			source := fmt.Sprintf("MLMD artifact %d", artifact.GetId())
			for _, row := range rows {
				plan.sourceByUUID[row.UUID] = source
			}
		} else if !conflictingArtifact[artifact.GetId()] {
			plan.Skipped = append(plan.Skipped, Skip{Kind: "artifact", ID: artifact.GetId(), Reason: "no retained execution event owns the artifact"})
		}
	}
	type outputSlot struct {
		executionID int64
		key         string
	}
	selectedArtifacts := map[outputSlot]int64{}
	ambiguous := map[outputSlot]bool{}
	var candidates []artifactEvent
	for _, event := range snapshot.Events {
		executionID := event.GetExecutionId()
		_, hasTask := tasks[executionID]
		_, hasArtifact := artifactSources[event.GetArtifactId()]
		_, hasNamespace := artifactNamespace[event.GetArtifactId()]
		if !hasTask {
			plan.skipUnverifiedEvent(event, "execution was skipped")
			continue
		}
		key, attempt := "", ""
		steps := event.GetPath().GetSteps()
		switch {
		case len(steps) == 1:
			key = steps[0].GetKey()
		case event.GetType() == pb.Event_OUTPUT && len(steps) == 2 && steps[1].GetKey() != "":
			key, attempt = steps[0].GetKey(), steps[1].GetKey()
		}
		if event.GetType() == pb.Event_OUTPUT && key != "" {
			selected, found := outputAttempts[executionID]
			if found && attempt != selected {
				plan.skipEvent(event, "output belongs to a superseded attempt")
				continue
			}
			if !found && attempt != "" {
				plan.skipUnverifiedEvent(event, "published output attempt is unverified")
				continue
			}
			if found {
				slot := outputSlot{executionID, key}
				artifactID := event.GetArtifactId()
				if first, seen := selectedArtifacts[slot]; seen && first != artifactID {
					ambiguous[slot] = true
				}
				selectedArtifacts[slot] = artifactID
			}
		}
		if !hasArtifact || !hasNamespace {
			plan.skipUnverifiedEvent(event, "artifact is missing or skipped")
			continue
		}
		if key == "" {
			plan.skipUnverifiedEvent(event, "indexed, empty, or composite path is unsupported")
			continue
		}
		if utf8.RuneCountInString(key) > 191 {
			plan.skipUnverifiedEvent(event, "artifact key exceeds native width")
			continue
		}
		switch event.GetType() {
		case pb.Event_INPUT, pb.Event_OUTPUT:
			candidates = append(candidates, artifactEvent{event: event, key: key})
		default:
			plan.skipEvent(event, fmt.Sprintf("unsupported artifact event type: %s", event.GetType()))
		}
	}
	candidates = slices.DeleteFunc(candidates, func(candidate artifactEvent) bool {
		event := candidate.event
		if event.GetType() == pb.Event_OUTPUT && ambiguous[outputSlot{event.GetExecutionId(), candidate.key}] {
			plan.skipUnverifiedEvent(event, "published output attempt has multiple artifacts for the same key")
			return true
		}
		return false
	})
	projectArtifactLineage(&plan, candidates, cacheRuns, verifiedRoots, detached, iterations)
	// MLMD gRPC does not expose Event.id. The native relationship identity
	// supplies a stable source order even when gRPC returns links in a different order.
	sort.Slice(plan.Links, func(i, j int) bool { return plan.Links[i].UUID < plan.Links[j].UUID })
	return plan, nil
}
