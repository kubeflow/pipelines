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

package mlmd_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type fixtureRow struct {
	Source      string         `json:"source"`
	TargetUUID  string         `json:"target_uuid"`
	Disposition string         `json:"disposition"`
	Reason      string         `json:"reason"`
	Severity    string         `json:"severity"`
	RunUUID     string         `json:"run_uuid"`
	Fields      map[string]any `json:"fields"`
}

type migrationFixture struct {
	ContractStatus  string `json:"contract_status"`
	DesignConflicts []struct {
		Topic  string `json:"topic"`
		Status string `json:"status"`
	} `json:"design_conflicts"`
	Source   map[string]map[string][]map[string]any `json:"source"`
	Expected struct {
		API []struct {
			RunID   string   `json:"run_id"`
			TaskIDs []string `json:"task_ids"`
		} `json:"api"`
		RunDetails     []fixtureRow `json:"run_details"`
		Tasks          []fixtureRow `json:"tasks"`
		OldTaskAliases []fixtureRow `json:"old_task_aliases"`
		Skips          []fixtureRow `json:"skips"`
		Diagnostics    []fixtureRow `json:"diagnostics"`
		Artifacts      []fixtureRow `json:"artifacts"`
		ArtifactTasks  []fixtureRow `json:"artifact_tasks"`
		CacheBackfill  []struct {
			Source            string `json:"source"`
			TargetUUID        string `json:"target_uuid"`
			NativeFingerprint string `json:"native_fingerprint"`
		} `json:"cache_backfill"`
	} `json:"expected"`
	Dispositions []struct {
		Source  string   `json:"source"`
		Status  string   `json:"status"`
		Targets []string `json:"targets"`
		Reason  string   `json:"reason"`
	} `json:"dispositions"`
	Assertions struct {
		TargetCountsStatus string `json:"target_counts_status"`
		Counts             struct {
			Source map[string]int `json:"source"`
			Target map[string]int `json:"target"`
		} `json:"counts"`
	} `json:"assertions"`
}

func readMigrationFixture(t *testing.T) migrationFixture {
	t.Helper()
	var fixture migrationFixture
	require.NoError(t, json.Unmarshal(releaseFixtureFile(t, "migration_fixture.json"), &fixture))
	return fixture
}

func TestMigrationTextCapturedCacheFingerprint(t *testing.T) {
	fixture := readMigrationFixture(t)
	require.Len(t, fixture.Expected.CacheBackfill, 20)
	hashes := make(map[string]string)
	for _, property := range fixture.Source["mlmd"]["execution_properties"] {
		if property["name"] == "cache_fingerprint" {
			hashes[fmt.Sprintf("mlmd.executions[id=%v]", property["execution_id"])] = property["string_value"].(string)
		}
	}
	tasks := make(map[string]fixtureRow)
	for _, task := range fixture.Expected.Tasks {
		tasks[task.Source] = task
	}
	for _, candidate := range fixture.Expected.CacheBackfill {
		task, ok := tasks[candidate.Source]
		require.True(t, ok, candidate.Source)
		require.Equal(t, float64(2), task.Fields["State"], candidate.Source)
		require.Equal(t, task.TargetUUID, candidate.TargetUUID)
		require.Contains(t, hashes, candidate.Source)
		require.Regexp(t, "^[0-9a-f]{64}$", candidate.NativeFingerprint, candidate.Source)
		require.NotEqual(t, hashes[candidate.Source], candidate.NativeFingerprint, candidate.Source)
		delete(hashes, candidate.Source)
	}
}

func TestMigrationTextFixture(t *testing.T) {
	// The independent mysqldump parser compares every captured source value,
	// including properties that the target design has not yet mapped.
	command := exec.Command("python3", filepath.Join("fixturetools", "build_migration_fixture.py"), "--check")
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	command = exec.Command("python3", filepath.Join("fixturetools", "test_build_migration_fixture.py"))
	output, err = command.CombinedOutput()
	require.NoError(t, err, string(output))

	fixture := readMigrationFixture(t)
	require.Equal(t, "provisional_due_to_unresolved_fields", fixture.ContractStatus)
	require.Equal(t, "provisional", fixture.Assertions.TargetCountsStatus)
	require.Empty(t, fixture.DesignConflicts)
	linkCount := len(fixture.Source["mlmd"]["events"])
	for _, skip := range fixture.Expected.Skips {
		if strings.HasPrefix(skip.Source, "mlmd.events[id=") {
			linkCount--
		}
	}
	require.Equal(t, map[string]int{"tasks": 66, "artifacts": 35, "artifact_tasks": linkCount}, fixture.Assertions.Counts.Target)
	require.Len(t, fixture.Expected.Tasks, 66)
	require.Len(t, fixture.Expected.API, 11)
	require.Len(t, fixture.Expected.OldTaskAliases, 20)
	require.Len(t, fixture.Expected.Artifacts, 35)
	require.Len(t, fixture.Expected.ArtifactTasks, linkCount)

	sourceFields := map[string]bool{}
	for section, tables := range fixture.Source {
		for table, rows := range tables {
			require.Equal(t, len(rows), fixture.Assertions.Counts.Source[section+"."+table])
			for index, row := range rows {
				key := row["id"]
				if key == nil {
					key = row["UUID"]
				}
				if key == nil {
					key = index
				}
				for field := range row {
					path := fmt.Sprintf("%s.%s[%v].%s", section, table, key, field)
					require.False(t, sourceFields[path], "duplicate source field %s", path)
					sourceFields[path] = true
				}
			}
		}
	}
	require.Len(t, fixture.Dispositions, len(sourceFields))
	for _, disposition := range fixture.Dispositions {
		require.True(t, sourceFields[disposition.Source], "unknown or duplicate disposition %s", disposition.Source)
		delete(sourceFields, disposition.Source)
		switch disposition.Status {
		case "mapped":
			require.NotEmpty(t, disposition.Targets, disposition.Source)
		case "mapped_pending_design":
			require.NotEmpty(t, disposition.Targets, disposition.Source)
			require.NotEmpty(t, disposition.Reason, disposition.Source)
		case "lookup_only", "pending_design", "redundant", "skip":
			require.Empty(t, disposition.Targets, disposition.Source)
			require.NotEmpty(t, disposition.Reason, disposition.Source)
		default:
			t.Fatalf("unknown disposition %s for %s", disposition.Status, disposition.Source)
		}
	}
	require.Empty(t, sourceFields)

	var provenance struct {
		Checksums map[string]string `json:"checksums_sha256"`
	}
	require.NoError(t, json.Unmarshal(releaseFixtureFile(t, "provenance.json"), &provenance))
	for name, want := range provenance.Checksums {
		actual := sha256.Sum256(releaseFixtureFile(t, name))
		require.Equal(t, want, hex.EncodeToString(actual[:]), name)
	}
}

func TestReleasedSourceContract(t *testing.T) {
	fixture := readMigrationFixture(t)
	t.Run("tasks", func(t *testing.T) {
		assertTaskMappings(t, fixture)
	})
	t.Run("artifacts and lineage", func(t *testing.T) {
		assertArtifactMappings(t, fixture)
		// Each event has a saved produce.dataset binding and a matching output
		// in the same DAG. Keep these IDs independent of the generator's skips.
		for _, input := range []struct {
			run     string
			eventID int
		}{
			{run: "success-first", eventID: 4},
			{run: "success-cache", eventID: 9},
			{run: "success-long", eventID: 14},
			{run: "success-optional", eventID: 20},
			{run: "success-sparse", eventID: 1003},
		} {
			t.Run(input.run, func(t *testing.T) {
				source := fmt.Sprintf("mlmd.events[id=%d]", input.eventID)
				index := slices.IndexFunc(fixture.Expected.ArtifactTasks, func(row fixtureRow) bool {
					return row.Source == source
				})
				require.GreaterOrEqual(t, index, 0, "missing dataset input link for %s", source)
				require.Equal(t, float64(apiv2.IOType_TASK_OUTPUT_INPUT), fixture.Expected.ArtifactTasks[index].Fields["Type"],
					"dataset input %s must be a TASK_OUTPUT_INPUT link", source)
			})
		}
	})
}

func migrationUUID(name string) string {
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(name)).String()
}

func assertTaskMappings(t *testing.T, fixture migrationFixture) {
	t.Helper()
	kfp, mlmd := fixture.Source["kfp"], fixture.Source["mlmd"]
	runs := map[string]map[string]any{}
	for _, row := range kfp["run_details"] {
		runID := row["UUID"].(string)
		require.NotContains(t, runs, runID)
		runs[runID] = row
	}
	require.Len(t, fixture.Expected.RunDetails, len(runs))
	seenRuns := map[string]bool{}
	for _, row := range fixture.Expected.RunDetails {
		runID := row.Fields["UUID"].(string)
		require.NotContains(t, seenRuns, runID)
		seenRuns[runID] = true
		require.Equal(t, "kfp.run_details[UUID="+runID+"]", row.Source)
		require.Equal(t, runs[runID], row.Fields)
	}

	types := map[any]string{}
	for _, row := range mlmd["types"] {
		types[row["id"]] = row["name"].(string)
	}
	runContexts := map[any]string{}
	for _, row := range mlmd["contexts"] {
		if types[row["type_id"]] == "system.PipelineRun" {
			runID := row["name"].(string)
			require.Contains(t, runs, runID)
			runContexts[row["id"]] = runID
		}
	}
	executionRuns := map[any]string{}
	for _, row := range mlmd["associations"] {
		if runID, ok := runContexts[row["context_id"]]; ok {
			require.NotContains(t, executionRuns, row["execution_id"])
			executionRuns[row["execution_id"]] = runID
		}
	}
	properties := map[any]map[string]any{}
	for _, row := range mlmd["execution_properties"] {
		if properties[row["execution_id"]] == nil {
			properties[row["execution_id"]] = map[string]any{}
		}
		value := row["string_value"]
		if value == nil {
			value = row["int_value"]
		}
		properties[row["execution_id"]][row["name"].(string)] = value
	}
	executions := map[any]map[string]any{}
	for _, row := range mlmd["executions"] {
		executions[row["id"]] = row
	}

	tasks := map[string]fixtureRow{}
	taskIDs := map[string]fixtureRow{}
	for _, row := range fixture.Expected.Tasks {
		require.NotContains(t, tasks, row.Source)
		require.NotContains(t, taskIDs, row.TargetUUID)
		tasks[row.Source] = row
		taskIDs[row.TargetUUID] = row
	}
	require.Len(t, tasks, len(mlmd["executions"]))
	runTaskIDs := map[string][]string{}
	rootStates := map[string]int{}
	derivedDAGStates := map[float64]apiv2.PipelineTask_TaskState{
		1005: apiv2.PipelineTask_SUCCEEDED,
		1007: apiv2.PipelineTask_SKIPPED,
		1025: apiv2.PipelineTask_CACHED,
		1026: apiv2.PipelineTask_CACHED,
		1027: apiv2.PipelineTask_CACHED,
		1028: apiv2.PipelineTask_CACHED,
	}
	for _, source := range mlmd["executions"] {
		executionID := source["id"]
		ref := fmt.Sprintf("mlmd.executions[id=%v]", executionID)
		row, ok := tasks[ref]
		require.True(t, ok, ref)
		require.Equal(t, migrationUUID(fmt.Sprintf("execution:%v", executionID)), row.TargetUUID)
		require.Equal(t, row.TargetUUID, row.Fields["UUID"])
		runID := executionRuns[executionID]
		require.NotEmpty(t, runID, ref)
		require.Equal(t, runID, row.Fields["RunUUID"], ref)
		runTaskIDs[runID] = append(runTaskIDs[runID], row.TargetUUID)

		props := properties[executionID]
		parent := props["parent_dag_id"]
		if parent == nil {
			require.Nil(t, row.Fields["ParentTaskUUID"], ref)
		} else {
			parentRun := executionRuns[parent]
			require.NotEmpty(t, parentRun, "parent run must be verified for %s", ref)
			if parentRun != runID {
				require.Nil(t, row.Fields["ParentTaskUUID"], ref)
				require.Contains(t, fixture.Expected.Diagnostics, fixtureRow{
					Source: ref, Severity: "warning",
					Reason: fmt.Sprintf("ignored cross-run parent execution:%v", parent),
				})
			} else {
				require.Equal(t, migrationUUID(fmt.Sprintf("execution:%v", parent)), row.Fields["ParentTaskUUID"], ref)
			}
		}
		name, _ := props["task_name"].(string)
		displayName, _ := props["display_name"].(string)
		require.Equal(t, name, row.Fields["Name"], ref)
		require.Equal(t, displayName, row.Fields["DisplayName"], ref)
		state := int(source["last_known_state"].(float64))
		wantStates := map[int]float64{1: 0, 2: 1, 3: 2, 4: 4, 5: 5, 6: 3}
		require.Contains(t, wantStates, state)
		if parent == nil && types[source["type_id"]] == "system.DAGExecution" && source["name"] == "run/"+runID {
			require.Equal(t, 2, state, ref)
			run := runs[runID]
			runState := run["State"].(string)
			terminalStates := map[string]float64{"SUCCEEDED": 2, "FAILED": 4}
			require.Contains(t, terminalStates, runState, ref)
			rootStates[runState]++
			require.Equal(t, terminalStates[runState], row.Fields["State"], ref)
			require.Equal(t, run["FinishedAtInSec"], row.Fields["FinishedInSec"], ref)
		} else if derived, ok := derivedDAGStates[executionID.(float64)]; ok {
			require.Equal(t, 2, state, ref)
			require.Equal(t, float64(derived), row.Fields["State"], ref)
		} else {
			require.Equal(t, wantStates[state], row.Fields["State"], ref)
		}
		fingerprint := ""
		if state == 3 || state == 5 {
			fingerprint, _ = props["cache_fingerprint"].(string)
		}
		require.Equal(t, "", row.Fields["Fingerprint"], ref)
		status, _ := row.Fields["StatusMetadata"].(map[string]any)
		custom, _ := status["customProperties"].(map[string]any)
		if fingerprint != "" {
			require.Equal(t, fingerprint, custom["legacy_cache_fingerprint"], ref)
		} else {
			require.NotContains(t, custom, "legacy_cache_fingerprint", ref)
		}
		if cached, ok := props["cached_execution_id"].(string); state == 5 && ok && cached != "" {
			producerID := migrationUUID("execution:" + cached)
			producer, found := taskIDs[producerID]
			require.True(t, found, ref)
			require.NotEqual(t, row.TargetUUID, producerID, ref)
			require.Equal(t, float64(2), producer.Fields["State"], ref)
			require.Equal(t, float64(2), producer.Fields["Type"], ref)
			require.Equal(t, runs[runID]["Namespace"], runs[producer.Fields["RunUUID"].(string)]["Namespace"], ref)
			require.Equal(t, producerID, custom["cached_task_id"], ref)
		} else {
			require.NotContains(t, custom, "cached_task_id", ref)
		}
		parentExecution := executions[parent]
		parentIsRunRoot := executionRuns[parent] == runID &&
			types[parentExecution["type_id"]] == "system.DAGExecution" &&
			parentExecution["name"] == "run/"+runID &&
			properties[parent]["parent_dag_id"] == nil
		assertCapturedTaskType(t, types[source["type_id"]], props, parentIsRunRoot, row)
	}
	require.Equal(t, map[string]int{"SUCCEEDED": 9, "FAILED": 2}, rootStates)
	for _, api := range fixture.Expected.API {
		require.ElementsMatch(t, runTaskIDs[api.RunID], api.TaskIDs, api.RunID)
		delete(runTaskIDs, api.RunID)
	}
	require.Empty(t, runTaskIDs)

	aliases := map[string]fixtureRow{}
	for _, row := range fixture.Expected.OldTaskAliases {
		require.NotContains(t, aliases, row.Source)
		aliases[row.Source] = row
	}
	seenSkips := map[string]bool{}
	taskSkips := map[string]fixtureRow{}
	for _, row := range fixture.Expected.Skips {
		require.NotContains(t, seenSkips, row.Source)
		seenSkips[row.Source] = true
		if strings.HasPrefix(row.Source, "kfp.tasks[UUID=") {
			taskSkips[row.Source] = row
		}
	}
	require.Len(t, taskSkips, 359)
	for _, row := range kfp["tasks"] {
		ref := fmt.Sprintf("kfp.tasks[UUID=%v]", row["UUID"])
		require.Contains(t, runs, row["RunUUID"])
		require.NotContains(t, taskIDs, row["UUID"], ref)
		executionID := row["MLMDExecutionID"].(string)
		if executionID == "" {
			require.NotEmpty(t, row["PodName"], ref)
			skip, ok := taskSkips[ref]
			require.True(t, ok, ref)
			require.Equal(t, row["RunUUID"], skip.RunUUID, ref)
			require.Equal(t, "Workflow report stays in the saved run manifest", skip.Reason)
			require.Empty(t, skip.TargetUUID)
			delete(taskSkips, ref)
			continue
		}
		require.Empty(t, row["PodName"], ref)
		alias, ok := aliases[ref]
		require.True(t, ok, ref)
		require.Equal(t, "covered_by_mlmd_execution", alias.Disposition)
		require.Equal(t, migrationUUID("execution:"+executionID), alias.TargetUUID)
		target := taskIDs[alias.TargetUUID]
		require.Equal(t, row["RunUUID"], target.Fields["RunUUID"], ref)
		require.Equal(t, float64(2), target.Fields["Type"], ref)
		require.Contains(t, []float64{2, 5}, target.Fields["State"], ref)
		require.NotEmpty(t, row["Fingerprint"], ref)
		status := target.Fields["StatusMetadata"].(map[string]any)
		custom := status["customProperties"].(map[string]any)
		require.Equal(t, row["Fingerprint"], custom["legacy_cache_fingerprint"], ref)
		delete(aliases, ref)
	}
	require.Empty(t, aliases)
	require.Empty(t, taskSkips)
}

func TestMigrationTextRenumberedLoopTaskTypes(t *testing.T) {
	fixture := readMigrationFixture(t)
	loopTasks := 0
	for _, row := range fixture.Expected.Tasks {
		if row.Fields["Name"] != "for-loop-3" {
			continue
		}
		loopTasks++
		newID := 5000 + loopTasks
		row.Source = fmt.Sprintf("mlmd.executions[id=%d]", newID)
		row.TargetUUID = migrationUUID(fmt.Sprintf("execution:%d", newID))
		props := map[string]any{"task_name": "for-loop-3", "parent_dag_id": float64(5999)}
		attrs := row.Fields["TypeAttrs"].(map[string]any)
		if count, ok := attrs["iterationCount"]; ok {
			props["iteration_count"] = count
		}
		assertCapturedTaskType(t, "system.DAGExecution", props, false, row)
	}
	require.Equal(t, 3, loopTasks)
}

func assertCapturedTaskType(t *testing.T, kind string, props map[string]any, parentIsRunRoot bool, row fixtureRow) {
	t.Helper()
	name := props["task_name"]
	var wantType apiv2.PipelineTask_TaskType
	switch {
	case kind == "system.ContainerExecution":
		wantType = apiv2.PipelineTask_RUNTIME
	case kind == "system.ImporterExecution":
		wantType = apiv2.PipelineTask_IMPORTER
	case kind != "system.DAGExecution":
		t.Fatalf("unexpected execution type %q for %s", kind, row.Source)
	case props["parent_dag_id"] == nil:
		wantType = apiv2.PipelineTask_ROOT
	// These are the captured task names and shapes. The Python mutations
	// independently exercise the general classification rules.
	case name == "condition-1" && parentIsRunRoot:
		wantType = apiv2.PipelineTask_CONDITION
	case name == "exit-handler-1":
		wantType = apiv2.PipelineTask_EXIT_HANDLER
	case (name == "for-loop-2" || name == "for-loop-3") && props["iteration_count"] != nil:
		wantType = apiv2.PipelineTask_LOOP
	default:
		wantType = apiv2.PipelineTask_DAG
	}
	require.Equal(t, float64(wantType), row.Fields["Type"], row.Source)
}

func assertArtifactMappings(t *testing.T, fixture migrationFixture) {
	t.Helper()
	wantTypes := map[string]apiv2.Artifact_ArtifactType{
		"system.Artifact":                    apiv2.Artifact_Artifact,
		"system.Model":                       apiv2.Artifact_Model,
		"system.Dataset":                     apiv2.Artifact_Dataset,
		"system.HTML":                        apiv2.Artifact_HTML,
		"system.Markdown":                    apiv2.Artifact_Markdown,
		"system.Metrics":                     apiv2.Artifact_Metric,
		"system.ClassificationMetrics":       apiv2.Artifact_ClassificationMetric,
		"system.SlicedClassificationMetrics": apiv2.Artifact_SlicedClassificationMetric,
	}
	mlmd := fixture.Source["mlmd"]
	types := map[any]string{}
	for _, row := range mlmd["types"] {
		types[row["id"]] = row["name"].(string)
	}
	numericProperties := map[any]map[string]any{}
	unnamedMetrics := map[any]bool{}
	for _, row := range mlmd["artifact_properties"] {
		value := row["double_value"]
		if value == nil {
			value = row["int_value"]
		}
		if value != nil {
			id := row["artifact_id"]
			name := row["name"].(string)
			if name == "" {
				unnamedMetrics[id] = true
				continue
			}
			if numericProperties[id] == nil {
				numericProperties[id] = map[string]any{}
			}
			numericProperties[id][name] = value
		}
	}
	skipReasons := map[string]string{}
	for _, row := range fixture.Expected.Skips {
		skipReasons[row.Source] = row.Reason
	}
	artifacts := map[string][]fixtureRow{}
	artifactIDs := map[string]bool{}
	for _, row := range fixture.Expected.Artifacts {
		require.NotContains(t, artifactIDs, row.TargetUUID)
		artifactIDs[row.TargetUUID] = true
		artifacts[row.Source] = append(artifacts[row.Source], row)
	}
	skippedArtifacts := map[any]bool{}
	for _, source := range mlmd["artifacts"] {
		id := source["id"]
		ref := fmt.Sprintf("mlmd.artifacts[id=%v]", id)
		rows := artifacts[ref]
		typeID := source["type_id"].(float64)
		kind, defined := types[typeID]
		wantType, supported := wantTypes[kind]
		if !supported {
			reason := fmt.Sprintf("unknown artifact type: %s", kind)
			if !defined {
				reason = fmt.Sprintf("missing artifact type definition: type_id=%.0f", typeID)
			}
			require.Equal(t, reason, skipReasons[ref], ref)
			require.Empty(t, rows, ref)
			skippedArtifacts[id] = true
			continue
		}
		if kind == "system.Metrics" && len(numericProperties[id]) == 0 {
			reason := "metrics artifact has no scalar numeric property"
			if unnamedMetrics[id] {
				reason = "metrics artifact has no named scalar numeric property"
			}
			require.Equal(t, reason, skipReasons[ref], ref)
			require.Empty(t, rows, ref)
			skippedArtifacts[id] = true
			continue
		}
		require.NotContains(t, skipReasons, ref)
		require.NotEmpty(t, rows, ref)
		base := fmt.Sprintf("artifact:%v", id)
		if kind == "system.Metrics" {
			if unnamedMetrics[id] {
				propertyRef := fmt.Sprintf(`mlmd.artifact_properties[artifact_id=%v,name=""]`, id)
				require.Equal(t, "scalar metric name is empty", skipReasons[propertyRef], propertyRef)
			}
			metrics := numericProperties[id]
			names := make([]string, 0, len(metrics))
			for name := range metrics {
				names = append(names, name)
			}
			sort.Strings(names)
			require.Len(t, rows, len(names), ref)
			for _, row := range rows {
				name := row.Fields["Name"].(string)
				require.Contains(t, metrics, name, ref)
				uuidName := base
				if name != names[0] {
					uuidName += ":metric:" + name
				} else {
					metadata, _ := row.Fields["Metadata"].(map[string]any)
					for _, secondary := range names[1:] {
						require.Equal(t, metrics[secondary], metadata[secondary], "%s primary metadata metric %q", ref, secondary)
					}
				}
				require.Equal(t, migrationUUID(uuidName), row.TargetUUID, ref)
				require.Equal(t, metrics[name], row.Fields["NumberValue"], ref)
			}
		} else {
			require.Len(t, rows, 1, ref)
			require.Equal(t, migrationUUID(base), rows[0].TargetUUID, ref)
			require.Nil(t, rows[0].Fields["NumberValue"], ref)
		}
		uri, _ := source["uri"].(string)
		wantHash := ""
		if uri != "" {
			digest := sha256.Sum256([]byte(uri))
			wantHash = hex.EncodeToString(digest[:])
		}
		for _, row := range rows {
			require.Equal(t, float64(wantType), row.Fields["Type"], ref)
			require.Equal(t, source["uri"], row.Fields["URI"], ref)
			require.Equal(t, "", row.Fields["Namespace"], ref)
			require.Equal(t, wantHash, row.Fields["URIHash"], ref)
			require.Equal(t, row.TargetUUID, row.Fields["UUID"], ref)
		}
	}
	require.Len(t, artifacts, len(mlmd["artifacts"])-len(skippedArtifacts))

	paths := map[any][]map[string]any{}
	for _, step := range mlmd["event_paths"] {
		id := step["event_id"]
		paths[id] = append(paths[id], step)
	}
	iterations := map[any]float64{}
	for _, property := range mlmd["execution_properties"] {
		if index, ok := property["int_value"].(float64); property["name"] == "iteration_index" && ok && index >= 0 {
			iterations[property["execution_id"]] = index
		}
	}
	tasks := map[string]fixtureRow{}
	for _, row := range fixture.Expected.Tasks {
		tasks[row.TargetUUID] = row
	}
	links := map[string]fixtureRow{}
	for _, row := range fixture.Expected.ArtifactTasks {
		require.NotContains(t, links, row.Source)
		links[row.Source] = row
	}
	skippedEvents := 0
	for _, source := range mlmd["events"] {
		id := source["id"]
		ref := fmt.Sprintf("mlmd.events[id=%v]", id)
		taskID := migrationUUID(fmt.Sprintf("execution:%v", source["execution_id"]))
		task, hasTask := tasks[taskID]
		artifactID := migrationUUID(fmt.Sprintf("artifact:%v", source["artifact_id"]))
		eventType := source["type"].(float64)
		steps := paths[id]
		key := ""
		if len(steps) == 1 && steps[0]["is_index_step"] == float64(0) {
			key, _ = steps[0]["step_key"].(string)
		}
		reason, skipped := skipReasons[ref]
		var wantReason string
		switch {
		case !hasTask || !artifactIDs[artifactID]:
			wantReason = "dependent execution or artifact was skipped"
		case eventType != 3 && eventType != 4:
			wantReason = fmt.Sprintf("unsupported artifact event type: %.0f", eventType)
		case key == "":
			wantReason = "artifact event path must contain one nonempty named step"
		case utf8.RuneCountInString(key) > 191:
			wantReason = "artifact key exceeds native width"
		case skipped && reason == "equivalent event already produced the same native link":
			wantReason = reason
		case eventType == 3 && skipped:
			// The release-specific contract separately checks known producer-backed inputs.
			require.Contains(t, []string{
				"artifact input has no verified upstream output",
				"artifact input has no verified parent component input",
			}, reason, ref)
			wantReason = reason
		}
		if wantReason != "" {
			require.Equal(t, wantReason, reason, ref)
			require.NotContains(t, links, ref)
			skippedEvents++
			continue
		}
		require.False(t, skipped, ref)
		row, ok := links[ref]
		require.True(t, ok, ref)
		require.Equal(t, row.TargetUUID, row.Fields["UUID"])
		linkType := row.Fields["Type"]
		if eventType == 3 {
			require.Contains(t, []float64{
				float64(apiv2.IOType_TASK_OUTPUT_INPUT), float64(apiv2.IOType_COMPONENT_INPUT),
			}, linkType, ref)
		} else if index, ok := iterations[source["execution_id"]]; ok {
			require.Equal(t, float64(apiv2.IOType_ITERATOR_OUTPUT), linkType, ref)
			require.Equal(t, index, row.Fields["Iteration"], ref)
			require.Equal(t, map[string]any{
				"taskName": task.Fields["Name"], "iteration": fmt.Sprintf("%.0f", index),
			}, row.Fields["Producer"], ref)
		} else {
			require.Equal(t, float64(apiv2.IOType_OUTPUT), linkType, ref)
		}
		require.Equal(t, taskID, row.Fields["TaskID"], ref)
		require.Equal(t, task.Fields["RunUUID"], row.Fields["RunUUID"], ref)
		require.Equal(t, artifactID, row.Fields["ArtifactID"], ref)
		require.Equal(t, key, row.Fields["ArtifactKey"], ref)
		iteration := model.ArtifactTaskNoIteration
		if index, ok := row.Fields["Iteration"].(float64); ok {
			iteration = int64(index)
		}
		require.Equal(t, fixtureArtifactLinkUUID(t, artifactID, taskID, int32(linkType.(float64)), iteration, key), row.TargetUUID, ref)
	}
	require.Len(t, links, len(mlmd["events"])-skippedEvents)
}

func fixtureArtifactLinkUUID(t *testing.T, artifactID, taskID string, linkType int32, iteration int64, key string) string {
	t.Helper()
	tuple, err := json.Marshal([]any{"artifact-task", artifactID, taskID, linkType, iteration, key})
	require.NoError(t, err)
	return migrationUUID(string(tuple))
}

func TestTaskMappingsWithCrossRunParent(t *testing.T) {
	fixture := readMigrationFixture(t)
	properties := fixture.Source["mlmd"]["execution_properties"]
	parentIndex := slices.IndexFunc(properties, func(row map[string]any) bool {
		return row["execution_id"] == float64(releasedProducerID) && row["name"] == "parent_dag_id"
	})
	require.NotEqual(t, -1, parentIndex)
	properties[parentIndex]["int_value"] = float64(5)

	childRef := fmt.Sprintf("mlmd.executions[id=%d]", releasedProducerID)
	childIndex := slices.IndexFunc(fixture.Expected.Tasks, func(row fixtureRow) bool {
		return row.Source == childRef
	})
	require.NotEqual(t, -1, childIndex)
	fixture.Expected.Tasks[childIndex].Fields["ParentTaskUUID"] = nil
	fixture.Expected.Diagnostics = append(fixture.Expected.Diagnostics, fixtureRow{
		Source: childRef, Severity: "warning", Reason: "ignored cross-run parent execution:5",
	})
	assertTaskMappings(t, fixture)
	assertArtifactMappings(t, fixture)
}

func TestArtifactMappingsWithSkippedEvents(t *testing.T) {
	for _, test := range []struct {
		name      string
		eventType float64
		key       string
		composite bool
		reason    string
	}{
		{name: "unsupported type", eventType: 7, key: "artifact", reason: "unsupported artifact event type: 7"},
		{name: "composite path", eventType: 4, key: "artifact", composite: true, reason: "artifact event path must contain one nonempty named step"},
		{name: "unverified input", eventType: 3, key: "artifact", reason: "artifact input has no verified upstream output"},
		{name: "maximum key", eventType: 4, key: strings.Repeat("界", 191)},
		{name: "oversized key", eventType: 4, key: strings.Repeat("界", 192), reason: "artifact key exceeds native width"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := readMigrationFixture(t)
			mlmd := fixture.Source["mlmd"]
			// Use a log output so changing its path does not affect dataset inputs.
			pathIndex := slices.IndexFunc(mlmd["event_paths"], func(row map[string]any) bool {
				return row["step_key"] == "executor-logs"
			})
			require.NotEqual(t, -1, pathIndex)
			path := mlmd["event_paths"][pathIndex]
			eventID := path["event_id"]
			eventIndex := slices.IndexFunc(mlmd["events"], func(row map[string]any) bool {
				return row["id"] == eventID
			})
			require.NotEqual(t, -1, eventIndex)
			mlmd["events"][eventIndex]["type"] = test.eventType
			path["step_key"] = test.key
			if test.composite {
				mlmd["event_paths"] = append(mlmd["event_paths"], map[string]any{
					"event_id": eventID, "is_index_step": float64(1), "step_key": "",
				})
			}
			ref := fmt.Sprintf("mlmd.events[id=%v]", eventID)
			linkIndex := slices.IndexFunc(fixture.Expected.ArtifactTasks, func(row fixtureRow) bool {
				return row.Source == ref
			})
			require.NotEqual(t, -1, linkIndex)
			link := fixture.Expected.ArtifactTasks[linkIndex]
			if test.reason == "" {
				iteration := model.ArtifactTaskNoIteration
				if index, ok := link.Fields["Iteration"].(float64); ok {
					iteration = int64(index)
				}
				link.TargetUUID = fixtureArtifactLinkUUID(t,
					link.Fields["ArtifactID"].(string), link.Fields["TaskID"].(string),
					int32(link.Fields["Type"].(float64)), iteration, test.key)
				link.Fields["UUID"] = link.TargetUUID
				link.Fields["ArtifactKey"] = test.key
				fixture.Expected.ArtifactTasks[linkIndex] = link
			} else {
				fixture.Expected.ArtifactTasks = slices.Delete(fixture.Expected.ArtifactTasks, linkIndex, linkIndex+1)
				fixture.Expected.Skips = append(fixture.Expected.Skips, fixtureRow{
					Source: ref, TargetUUID: link.TargetUUID, Reason: test.reason,
				})
			}
			assertArtifactMappings(t, fixture)
		})
	}
}

func TestArtifactMappingsWithUnnamedMetrics(t *testing.T) {
	for _, test := range []struct {
		name        string
		unnamedOnly bool
	}{
		{name: "mixed"},
		{name: "unnamed_only", unnamedOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := readMigrationFixture(t)
			mlmd := fixture.Source["mlmd"]
			properties := mlmd["artifact_properties"]
			index := slices.IndexFunc(properties, func(row map[string]any) bool {
				return row["name"] == "accuracy"
			})
			require.NotEqual(t, -1, index)
			artifactID := properties[index]["artifact_id"]
			artifactRef := fmt.Sprintf("mlmd.artifacts[id=%v]", artifactID)
			if test.unnamedOnly {
				properties = slices.DeleteFunc(properties, func(row map[string]any) bool {
					return row["artifact_id"] == artifactID && (row["name"] == "accuracy" || row["name"] == "loss")
				})
				fixture.Expected.Artifacts = slices.DeleteFunc(fixture.Expected.Artifacts, func(row fixtureRow) bool {
					return row.Source == artifactRef
				})
				fixture.Expected.ArtifactTasks = slices.DeleteFunc(fixture.Expected.ArtifactTasks, func(row fixtureRow) bool {
					return row.Fields["ArtifactID"] == migrationUUID(fmt.Sprintf("artifact:%v", artifactID))
				})
				fixture.Expected.Skips = append(fixture.Expected.Skips, fixtureRow{
					Source: artifactRef, Reason: "metrics artifact has no named scalar numeric property",
				})
				for _, event := range mlmd["events"] {
					if event["artifact_id"] == artifactID {
						fixture.Expected.Skips = append(fixture.Expected.Skips, fixtureRow{
							Source: fmt.Sprintf("mlmd.events[id=%v]", event["id"]), Reason: "dependent execution or artifact was skipped",
						})
					}
				}
			} else {
				fixture.Expected.Skips = append(fixture.Expected.Skips, fixtureRow{
					Source: fmt.Sprintf(`mlmd.artifact_properties[artifact_id=%v,name=""]`, artifactID), Reason: "scalar metric name is empty",
				})
			}
			mlmd["artifact_properties"] = append(properties, map[string]any{
				"artifact_id": artifactID, "name": "", "int_value": float64(0),
			})
			assertTaskMappings(t, fixture)
			assertArtifactMappings(t, fixture)
		})
	}
}

func TestMigrationTextCases(t *testing.T) {
	var table struct {
		FormatVersion int                       `json:"format_version"`
		Cases         map[string]map[string]any `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(releaseFixtureFile(t, "cases.json"), &table))
	require.Equal(t, 1, table.FormatVersion)
	require.Len(t, table.Cases, 5)

	readCase := func(t *testing.T, name string) map[string]any {
		t.Helper()
		fixture, ok := table.Cases[name]
		require.True(t, ok, "missing case %s", name)
		return fixture
	}
	objects := func(t *testing.T, value any) []map[string]any {
		t.Helper()
		array := value.([]any)
		result := make([]map[string]any, len(array))
		for index, item := range array {
			result[index] = item.(map[string]any)
		}
		return result
	}
	uuidFor := func(kind string, sourceID float64) string {
		return uuid.NewSHA1(uuid.NameSpaceDNS,
			[]byte(kind+":"+strconv.Itoa(int(sourceID)))).String()
	}

	t.Run("states_and_cache", func(t *testing.T) {
		states := readCase(t, "states_and_cache")
		stateSource := objects(t, states["source"].(map[string]any)["executions"])
		stateTargets := objects(t, states["expected"].(map[string]any)["tasks"])
		require.Len(t, stateTargets, 6)
		nativeStates := map[string]float64{"NEW": 0, "RUNNING": 1, "COMPLETE": 2, "FAILED": 4, "CACHED": 5, "CANCELED": 3}
		for index, target := range stateTargets {
			source := stateSource[index]
			require.Equal(t, uuidFor("execution", source["id"].(float64)), target["uuid"])
			legacyState := source["last_known_state"].(string)
			require.Contains(t, nativeStates, legacyState)
			require.Equal(t, nativeStates[legacyState], target["state"], legacyState)
			eligible := legacyState == "COMPLETE" || legacyState == "CACHED"
			if eligible {
				require.Equal(t, source["cache_fingerprint"], target["legacy_cache_fingerprint"])
			} else {
				require.Empty(t, target["legacy_cache_fingerprint"])
			}
			require.Empty(t, target["fingerprint"])
		}
	})

	t.Run("task_types", func(t *testing.T) {
		types := readCase(t, "task_types")
		typeSource := objects(t, types["source"].(map[string]any)["executions"])
		typeTargets := objects(t, types["expected"].(map[string]any)["tasks"])
		require.Len(t, typeTargets, 8)
		for index, target := range typeTargets {
			source := typeSource[index]
			require.Equal(t, float64(index+1), target["type"])
			require.Equal(t, uuidFor("execution", source["id"].(float64)), target["uuid"])
			if parent := source["parent_dag_id"]; parent != nil {
				require.Equal(t, uuidFor("execution", parent.(float64)), target["parent_uuid"])
			} else {
				require.Nil(t, target["parent_uuid"])
			}
		}
	})

	t.Run("orphan_and_missing_parent", func(t *testing.T) {
		orphans := readCase(t, "orphan_and_missing_parent")
		orphanExpected := orphans["expected"].(map[string]any)
		require.Empty(t, orphanExpected["tasks"])
		require.Empty(t, orphanExpected["artifact_tasks"])
		skips := objects(t, orphanExpected["skips"])
		require.Len(t, skips, 3)
		require.Contains(t, skips[0]["reason"], "missing parent")
		require.Contains(t, skips[1]["reason"], "no matching run_details")
		require.Contains(t, skips[2]["reason"], "dependent task")
	})

	t.Run("metric_splits", func(t *testing.T) {
		metrics := readCase(t, "metric_splits")
		metricExpected := metrics["expected"].(map[string]any)
		artifacts := objects(t, metricExpected["artifacts"])
		require.Len(t, artifacts, 2)
		require.Equal(t, uuidFor("artifact", 30), artifacts[0]["uuid"])
		require.Equal(t, uuid.NewSHA1(uuid.NameSpaceDNS,
			[]byte("artifact:30:metric:loss")).String(), artifacts[1]["uuid"])
		links := objects(t, metricExpected["artifact_tasks"])
		require.Len(t, links, 1)
		require.Equal(t, artifacts[0]["uuid"], links[0]["artifact_id"])
		source := metrics["source"].(map[string]any)["event"].(map[string]any)
		event := &pb.Event{
			ArtifactId:  proto.Int64(int64(source["artifact_id"].(float64))),
			ExecutionId: proto.Int64(int64(source["execution_id"].(float64))),
			Type:        pb.Event_OUTPUT.Enum(),
		}
		edge, err := mlmd.TransformEvent(event, "run-id", source["path_key"].(string), nil)
		require.NoError(t, err)
		require.Equal(t, links[0]["uuid"], edge.UUID)
		require.Equal(t, links[0]["artifact_id"], edge.ArtifactID)
	})

	t.Run("missing_optional_and_source_error", func(t *testing.T) {
		missing := readCase(t, "missing_optional_and_source_error")
		missingExpected := missing["expected"].(map[string]any)
		retained := objects(t, missingExpected["tasks"])
		require.Len(t, retained, 1)
		require.Equal(t, uuidFor("execution", 300), retained[0]["uuid"])
		require.Empty(t, retained[0]["fingerprint"])
		unknownSkips := objects(t, missingExpected["skips"])
		require.Len(t, unknownSkips, 1)
		require.Equal(t, "execution:301", unknownSkips[0]["source"])
		diagnostics := objects(t, missingExpected["diagnostics"])
		require.Len(t, diagnostics, 1)
		require.Equal(t, "warning", diagnostics[0]["severity"])
	})
}
