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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/require"
)

const releaseFixtureDir = "testdata/release_218"
const intentionalFixtureException = "ValueError: intentional fixture failure"

func releaseFixtureFile(t *testing.T, name string) []byte {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(releaseFixtureDir, name))
	require.NoError(t, err)
	return contents
}

func TestReleasedSourceFixtureInventory(t *testing.T) {
	entries, err := os.ReadDir(releaseFixtureDir)
	require.NoError(t, err)
	actualFiles := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			actualFiles = append(actualFiles, entry.Name())
		}
	}
	require.ElementsMatch(t, []string{
		"README.md", "api_runs.json", "cases.json", "coverage.tsv",
		"deployment-images.json", "install-config.json", "migration_fixture.json",
		"provenance.json", "runs.json", "source.sql", "table-counts.tsv",
		"workflows.json",
	}, actualFiles)

	source := string(releaseFixtureFile(t, "source.sql"))
	for table, want := range map[string]int{
		"run_details":     11,
		"tasks":           379,
		"Context":         16,
		"ContextProperty": 44,
		"Execution":       66,
		"Artifact":        31,
		"Event":           45,
	} {
		require.Equalf(t, want, strings.Count(source, "INSERT INTO `"+table+"` VALUES"), "table %s", table)
	}
	require.Contains(t, source, strings.Repeat("L", 512))
	require.Contains(t, source, "accuracy")
	require.Contains(t, source, "loss")

	coverage := string(releaseFixtureFile(t, "coverage.tsv"))
	require.Contains(t, coverage, "task-with-mlmd-id\t20\n")
	require.Contains(t, coverage, "task-with-fingerprint\t20\n")
	require.Contains(t, coverage, "skipped-task\t12\n")
	require.Contains(t, coverage, "execution-id-range\t1\t1035\t66\n")
	require.Contains(t, coverage, "artifact-id-range\t1\t1012\t31\n")
	require.Contains(t, coverage, "event-id-range\t1\t1018\t45\n")
	require.Contains(t, coverage, "metric-artifacts\t5\n")
}

func releasedWorkflowReports(t *testing.T, tasks []map[string]any) map[string]map[string][]string {
	t.Helper()
	reports := map[string]map[string][]string{}
	for _, task := range tasks {
		if task["MLMDExecutionID"] != "" {
			continue
		}
		runID, key := task["RunUUID"].(string), task["PodName"].(string)
		require.NotEmpty(t, key, "missing report key for run %s", runID)
		if reports[runID] == nil {
			reports[runID] = map[string][]string{}
		}
		reports[runID][key] = append(reports[runID][key], task["Name"].(string))
	}
	return reports
}

func validateReleasedWorkflowReports(workflow workflowapi.Workflow, reports map[string][]string) error {
	expectedNodes := map[string]string{}
	for nodeID, node := range workflow.Status.Nodes {
		// The 2.18.0 writer derived PodName this way for every node type.
		key := util.RetrievePodName(workflow, node)
		if previous, exists := expectedNodes[key]; exists {
			return fmt.Errorf("Workflow nodes %q and %q share report key %q", previous, nodeID, key)
		}
		expectedNodes[key] = nodeID
	}
	for key, nodeID := range expectedNodes {
		names := reports[key]
		if len(names) != 1 {
			return fmt.Errorf("expected exactly one report for Workflow node %q with key %q, got %d", nodeID, key, len(names))
		}
		if want := workflow.Status.Nodes[nodeID].DisplayName; names[0] != want {
			return fmt.Errorf("report %q for Workflow node %q has display name %q, want %q", key, nodeID, names[0], want)
		}
	}
	for key := range reports {
		if _, exists := expectedNodes[key]; !exists {
			return fmt.Errorf("report key %q has no matching Workflow node", key)
		}
	}
	return nil
}

func TestReleasedWriterHandoffEvidence(t *testing.T) {
	kfp := readMigrationFixture(t).Source["kfp"]
	reports := releasedWorkflowReports(t, kfp["tasks"])
	var workflows workflowapi.WorkflowList
	require.NoError(t, json.Unmarshal(releaseFixtureFile(t, "workflows.json"), &workflows))
	require.Len(t, workflows.Items, len(kfp["run_details"]))
	manifests := map[string]string{}
	for _, run := range kfp["run_details"] {
		manifests[run["UUID"].(string)] = run["WorkflowRuntimeManifest"].(string)
	}
	seen := map[string]bool{}
	phases := map[string]workflowapi.WorkflowPhase{}
	for _, workflow := range workflows.Items {
		runID := workflow.Labels[util.LabelKeyWorkflowRunId]
		require.NotEmpty(t, runID)
		require.False(t, seen[runID])
		seen[runID] = true
		phases[runID] = workflow.Status.Phase
		require.False(t, workflow.Status.FinishedAt.IsZero(), "Workflow for run %s has no finish time", runID)
		require.NotEmpty(t, manifests[runID], "missing stored Workflow manifest for run %s", runID)
		var saved workflowapi.Workflow
		require.NoError(t, json.Unmarshal([]byte(manifests[runID]), &saved), runID)
		require.Equal(t, runID, saved.Labels[util.LabelKeyWorkflowRunId])
		require.Equal(t, workflow.Status.Phase, saved.Status.Phase, runID)
		require.Equal(t, workflow.Status.Nodes, saved.Status.Nodes, runID)
		require.NoError(t, validateReleasedWorkflowReports(workflow, reports[runID]), "run %s", runID)
		delete(reports, runID)
	}
	for _, run := range kfp["run_details"] {
		runID := run["UUID"].(string)
		require.True(t, seen[runID])
		require.Contains(t, []string{"SUCCEEDED", "FAILED"}, run["State"])
		if run["State"] == "SUCCEEDED" {
			require.Equal(t, workflowapi.WorkflowSucceeded, phases[runID])
		} else {
			require.Equal(t, workflowapi.WorkflowFailed, phases[runID])
		}
	}
	require.Empty(t, reports, "reports for runs without a captured Workflow")
}

func TestReleasedWorkflowReportsDistinguishLoopIterations(t *testing.T) {
	var workflows workflowapi.WorkflowList
	require.NoError(t, json.Unmarshal(releaseFixtureFile(t, "workflows.json"), &workflows))
	for _, workflow := range workflows.Items {
		if workflow.Annotations[util.AnnotationKeyRunName] != "structure" {
			continue
		}
		var loopExecutors []string
		for _, node := range workflow.Status.Nodes {
			if node.DisplayName == "executor(0)" && strings.Contains(node.Name, ".for-loop-") {
				loopExecutors = append(loopExecutors, util.RetrievePodName(workflow, node))
			}
		}
		require.Len(t, loopExecutors, 2)
		first, second := loopExecutors[0], loopExecutors[1]
		require.NotEqual(t, first, second)
		runID := workflow.Labels[util.LabelKeyWorkflowRunId]
		reports := releasedWorkflowReports(t, readMigrationFixture(t).Source["kfp"]["tasks"])[runID]
		require.NoError(t, validateReleasedWorkflowReports(workflow, reports))
		require.Equal(t, []string{"executor(0)"}, reports[first])
		require.Equal(t, []string{"executor(0)"}, reports[second])
		reports[first] = append(reports[first], reports[second]...)
		delete(reports, second)
		require.ErrorContains(t, validateReleasedWorkflowReports(workflow, reports), "expected exactly one report")
		return
	}
	t.Fatal("missing structure Workflow")
}

func TestReleasedSourceFixtureTerminalRuns(t *testing.T) {
	var runs []struct {
		Case   string `json:"case"`
		RunID  string `json:"run_id"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(releaseFixtureFile(t, "runs.json"), &runs))
	require.Len(t, runs, 11)

	var apiRuns map[string]struct {
		RunID      string `json:"run_id"`
		State      string `json:"state"`
		RunDetails struct {
			TaskDetails []struct {
				TaskID string `json:"task_id"`
			} `json:"task_details"`
		} `json:"run_details"`
	}
	require.NoError(t, json.Unmarshal(releaseFixtureFile(t, "api_runs.json"), &apiRuns))
	require.Len(t, apiRuns, len(runs))

	sourceTaskIDs := map[string][]string{}
	sourceTasks := readMigrationFixture(t).Source["kfp"]["tasks"]
	require.Len(t, sourceTasks, 379)
	for _, task := range sourceTasks {
		runID := task["RunUUID"].(string)
		sourceTaskIDs[runID] = append(sourceTaskIDs[runID], task["UUID"].(string))
	}
	seenIDs := map[string]bool{}
	var failureRunID string
	for _, run := range runs {
		require.NotEmpty(t, run.RunID)
		require.False(t, seenIDs[run.RunID], "duplicate run ID %s", run.RunID)
		seenIDs[run.RunID] = true
		require.Equal(t, run.RunID, apiRuns[run.Case].RunID)
		require.Equal(t, run.Status, apiRuns[run.Case].State)
		var apiTaskIDs []string
		for _, task := range apiRuns[run.Case].RunDetails.TaskDetails {
			apiTaskIDs = append(apiTaskIDs, task.TaskID)
		}
		require.ElementsMatch(t, sourceTaskIDs[run.RunID], apiTaskIDs, run.Case)
		delete(sourceTaskIDs, run.RunID)
		switch run.Case {
		case "intentional-failure":
			failureRunID = run.RunID
			require.Equal(t, "FAILED", run.Status)
		case "math":
			require.Equal(t, "FAILED", run.Status)
		default:
			require.Equal(t, "SUCCEEDED", run.Status)
		}
	}
	require.Empty(t, sourceTaskIDs)
	require.NotEmpty(t, failureRunID, "missing intentional-failure case")

	workflowJSON := releaseFixtureFile(t, "workflows.json")
	var workflows workflowapi.WorkflowList
	require.NoError(t, json.Unmarshal(workflowJSON, &workflows))
	require.Len(t, workflows.Items, len(runs))
	counts := map[workflowapi.WorkflowPhase]int{}
	failureWorkflows := 0
	for _, workflow := range workflows.Items {
		counts[workflow.Status.Phase]++
		if workflow.Labels["pipeline/runid"] == failureRunID {
			failureWorkflows++
			require.Truef(t, hasIntentionalFixtureFailure(workflow.Status),
				"Workflow %s for run %s must have a failed executor Pod reporting %q",
				workflow.Name, failureRunID, intentionalFixtureException)
		}
	}
	require.Equal(t, 1, failureWorkflows, "expected one Workflow for intentional-failure run %s", failureRunID)
	require.Equal(t, map[workflowapi.WorkflowPhase]int{workflowapi.WorkflowSucceeded: 9, workflowapi.WorkflowFailed: 2}, counts)

	require.Contains(t, string(releaseFixtureFile(t, "deployment-images.json")), "kfp-api-server:2.18.0")
	require.Contains(t, string(workflowJSON), "kfp-driver:2.18.0")
	require.Contains(t, string(workflowJSON), "kfp-launcher:2.18.0")
}

func hasIntentionalFixtureFailure(status workflowapi.WorkflowStatus) bool {
	if status.Phase != workflowapi.WorkflowFailed {
		return false
	}
	for _, node := range status.Nodes {
		if node.Type != workflowapi.NodeTypePod || node.TemplateName != "system-container-impl" || node.Phase != workflowapi.NodeFailed {
			continue
		}
		for line := range strings.SplitSeq(node.Message, "\n") {
			if line == intentionalFixtureException {
				return true
			}
		}
	}
	return false
}

func TestReleasedFixtureIntentionalFailureEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, podMessage string
		want             bool
	}{
		{"component exception", "Traceback (most recent call last):\n" + intentionalFixtureException + "\nError: exit status 1", true},
		{"installer failure", "ERROR: Could not install packages", false},
		{"component source only", `    raise ValueError("intentional fixture failure")`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := workflowapi.WorkflowStatus{
				Phase: workflowapi.WorkflowFailed,
				Nodes: workflowapi.Nodes{
					"executor-pod": {
						Type:         workflowapi.NodeTypePod,
						TemplateName: "system-container-impl",
						Phase:        workflowapi.NodeFailed,
						Message:      tc.podMessage,
					},
					"executor-retry": {
						Type:         workflowapi.NodeTypeRetry,
						TemplateName: "system-container-impl",
						Phase:        workflowapi.NodeFailed,
						Message:      intentionalFixtureException,
					},
				},
			}
			require.Equal(t, tc.want, hasIntentionalFixtureFailure(status))
		})
	}
}
