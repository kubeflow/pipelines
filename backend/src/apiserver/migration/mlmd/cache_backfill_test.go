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
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestBackfillProducerEligibility(t *testing.T) {
	data, err := os.ReadFile("testdata/release_218/migration_fixture.json")
	require.NoError(t, err)
	var fixture struct {
		Source struct {
			KFP struct {
				Runs []struct {
					UUID, PipelineSpecManifest, WorkflowRuntimeManifest string
				} `json:"run_details"`
				Tasks []struct {
					MLMDExecutionID, RunUUID, Namespace, PipelineName, Fingerprint string
				}
			}
			MLMD struct {
				Properties []struct {
					ExecutionID int64 `json:"execution_id"`
					Name        string
					StringValue *string `json:"string_value"`
				} `json:"execution_properties"`
			}
		}
		Expected struct {
			CacheBackfill []struct {
				TargetUUID        string `json:"target_uuid"`
				NativeFingerprint string `json:"native_fingerprint"`
			} `json:"cache_backfill"`
			Links []struct {
				Fields model.ArtifactTask
			} `json:"artifact_tasks"`
		}
	}
	require.NoError(t, json.Unmarshal(data, &fixture))
	const producerID int64 = 3
	id := ExecutionUUID(producerID)
	var wantKey string
	for _, candidate := range fixture.Expected.CacheBackfill {
		if candidate.TargetUUID == id {
			wantKey = candidate.NativeFingerprint
		}
	}
	require.NotEmpty(t, wantKey)
	execution := &pb.Execution{Id: proto.Int64(producerID), LastKnownState: pb.Execution_COMPLETE.Enum(), Type: proto.String("system.ContainerExecution"), CustomProperties: map[string]*pb.Value{}}
	for _, row := range fixture.Source.MLMD.Properties {
		if row.ExecutionID == producerID && row.StringValue != nil {
			execution.CustomProperties[row.Name] = &pb.Value{Value: &pb.Value_StringValue{StringValue: *row.StringValue}}
		}
	}
	var legacy LegacyTask
	for _, row := range fixture.Source.KFP.Tasks {
		if row.MLMDExecutionID == strconv.FormatInt(producerID, 10) {
			legacy = LegacyTask{RunUUID: row.RunUUID, Namespace: row.Namespace, Fingerprint: row.Fingerprint, PipelineName: row.PipelineName}
			break
		}
	}
	require.NotEmpty(t, legacy.RunUUID)
	var run cacheRun
	var manifest string
	for _, row := range fixture.Source.KFP.Runs {
		if row.UUID == legacy.RunUUID {
			run = cacheRun{spec: row.PipelineSpecManifest}
			manifest = row.WorkflowRuntimeManifest
		}
	}
	require.NotEmpty(t, run.spec)
	var links []model.ArtifactTask
	for _, row := range fixture.Expected.Links {
		if row.Fields.TaskID == id {
			links = append(links, row.Fields)
		}
	}
	require.NotEmpty(t, links)

	const cutoff int64 = 1796070000
	for _, scenario := range []struct {
		name         string
		created      int64
		wantKey      bool
		wantManifest bool
		skip         string
	}{
		{name: "within window", created: cutoff - 1, wantKey: true, wantManifest: true},
		{name: "at lower bound", created: cutoff - cacheBackfillWindowSeconds, wantKey: true, wantManifest: true},
		{name: "older than window", created: cutoff - cacheBackfillWindowSeconds - 1},
		{name: "after cutoff", created: cutoff + 1},
		{name: "mismatched recomputed hash", created: cutoff - 1, wantManifest: true, skip: "do not reproduce source fingerprint"},
		{name: "mismatched row hash", created: cutoff - 1, skip: "row does not verify the captured fingerprint"},
		{name: "mismatched pipeline", created: cutoff - 1, skip: "row does not verify the producer pipeline"},
		{name: "other namespace", created: cutoff - 1, skip: "does not belong to the producer run and namespace"},
		{name: "missing output", created: cutoff - 1, skip: "captured outputs are unavailable"},
		{name: "missing artifact link", created: cutoff - 1, skip: "has no unambiguous migrated lineage"},
		{name: "missing driver evidence", created: cutoff - 1, wantManifest: true, skip: "saved driver configuration is unverified"},
		{name: "malformed workflow", created: cutoff - 1, wantManifest: true, skip: "saved driver configuration is unverified"},
		{name: "manifest read fails", created: cutoff - 1, wantManifest: true},
		{name: "imported run", created: cutoff - 1, skip: "native cache lookup excludes imported runs"},
		{name: "cached reuse", created: cutoff - 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			candidate := proto.Clone(execution).(*pb.Execution)
			row, savedRun, taskLinks, savedManifest := legacy, run, links, manifest
			row.CreatedAtInSec = scenario.created
			switch scenario.name {
			case "mismatched recomputed hash":
				row.Fingerprint = "wrong"
				candidate.CustomProperties["cache_fingerprint"] = &pb.Value{Value: &pb.Value_StringValue{StringValue: row.Fingerprint}}
			case "mismatched row hash":
				row.Fingerprint = "wrong"
			case "mismatched pipeline":
				row.PipelineName = "pipeline/other"
			case "other namespace":
				row.Namespace = "other"
			case "missing output":
				delete(candidate.CustomProperties, "outputs")
			case "missing artifact link":
				taskLinks = nil
			case "malformed workflow":
				savedManifest = "{invalid:"
			case "imported run":
				savedRun.importedFrom = "transfer-source"
			case "cached reuse":
				candidate.LastKnownState = pb.Execution_CACHED.Enum()
			}
			task, _, err := TransformExecution(candidate, legacy.RunUUID, legacy.Namespace)
			require.NoError(t, err)
			require.Equal(t, propertyString(candidate.CustomProperties, "cache_fingerprint"),
				task.StatusMetadata["customProperties"].(map[string]any)["legacy_cache_fingerprint"])
			rootID := ExecutionUUID(1)
			task.ParentTaskUUID = &rootID
			plan := Plan{Tasks: []model.Task{task, {UUID: rootID, RunUUID: task.RunUUID, Type: model.TaskType(apiv2.PipelineTask_ROOT)}}, Links: taskLinks}
			var requestedRuns []string
			loadManifests := func(ids []string, visit func(string, string)) error {
				requestedRuns = append(requestedRuns, ids...)
				switch scenario.name {
				case "manifest read fails":
					return errors.New("connection lost")
				case "missing driver evidence":
					return nil
				}
				visit(task.RunUUID, savedManifest)
				return nil
			}
			count, err := backfillNativeCacheKeys(&plan, &Snapshot{Executions: []*pb.Execution{candidate}},
				map[int64]LegacyTask{producerID: row}, map[string]*cacheRun{task.RunUUID: &savedRun}, cutoff, loadManifests)
			if scenario.wantManifest {
				require.Equal(t, []string{task.RunUUID}, requestedRuns)
			} else {
				require.Empty(t, requestedRuns)
			}
			if scenario.name == "manifest read fails" {
				require.ErrorContains(t, err, "read saved Workflows for cache verification: connection lost")
			} else {
				require.NoError(t, err)
			}
			if scenario.wantKey {
				require.Equal(t, 1, count)
				require.Equal(t, wantKey, plan.Tasks[0].Fingerprint)
			} else {
				require.Zero(t, count)
				require.Empty(t, plan.Tasks[0].Fingerprint)
			}
			if scenario.skip == "" {
				require.Empty(t, plan.Skipped)
			} else {
				require.Len(t, plan.Skipped, 1)
				require.Equal(t, producerID, plan.Skipped[0].ID)
				require.Contains(t, plan.Skipped[0].Reason, scenario.skip)
			}
		})
	}

	t.Run("manifest batches", func(t *testing.T) {
		var plan Plan
		var snapshot Snapshot
		runs := map[string]*cacheRun{}
		rows := map[int64]LegacyTask{}
		runExecutions := map[string][]int64{}
		const invalidWorkflowRun = "run-099"
		for index := range cacheRunBatchSize + 1 {
			runID := fmt.Sprintf("run-%03d", index)
			rootID := ExecutionUUID(int64(index)*3 + 10)
			plan.Tasks = append(plan.Tasks, model.Task{UUID: rootID, RunUUID: runID, Type: model.TaskType(apiv2.PipelineTask_ROOT)})
			runs[runID] = &cacheRun{spec: run.spec}
			producerCount := 1
			if index == 0 {
				producerCount = 2
			}
			for producer := range producerCount {
				executionID := int64(index)*3 + 11 + int64(producer)
				candidate := proto.Clone(execution).(*pb.Execution)
				candidate.Id = proto.Int64(executionID)
				snapshot.Executions = append(snapshot.Executions, candidate)
				task, _, err := TransformExecution(candidate, runID, legacy.Namespace)
				require.NoError(t, err)
				task.ParentTaskUUID = &rootID
				plan.Tasks = append(plan.Tasks, task)
				for _, link := range links {
					link.TaskID = task.UUID
					plan.Links = append(plan.Links, link)
				}
				row := legacy
				row.RunUUID, row.CreatedAtInSec = runID, cutoff-1
				rows[executionID] = row
				runExecutions[runID] = append(runExecutions[runID], executionID)
			}
		}
		var batchSizes []int
		requested := map[string]int{}
		loadManifests := func(ids []string, visit func(string, string)) error {
			batchSizes = append(batchSizes, len(ids))
			for _, runID := range ids {
				requested[runID]++
				if runID == invalidWorkflowRun {
					visit(runID, "{invalid:")
					continue
				}
				visit(runID, cacheTestWorkflow(runExecutions[runID]))
			}
			return nil
		}
		count, err := backfillNativeCacheKeys(&plan, &snapshot, rows, runs, cutoff, loadManifests)
		require.NoError(t, err)
		require.Equal(t, []int{cacheRunBatchSize, 1}, batchSizes)
		require.Len(t, requested, len(runs))
		for runID := range runs {
			require.Equal(t, 1, requested[runID], runID)
		}
		require.Equal(t, len(snapshot.Executions)-1, count)
		require.Equal(t, []Skip{{Kind: "cache_key", ID: runExecutions[invalidWorkflowRun][0], Reason: "saved driver configuration is unverified"}}, plan.Skipped)
		for _, task := range plan.Tasks {
			if task.Type == model.TaskType(apiv2.PipelineTask_ROOT) || task.RunUUID == invalidWorkflowRun {
				require.Empty(t, task.Fingerprint)
				continue
			}
			require.Equal(t, wantKey, task.Fingerprint, task.UUID)
		}
	})
}

func cacheTestWorkflow(executions []int64) string {
	var workflow strings.Builder
	workflow.WriteString(`spec:
  templates:
  - name: system-container-driver
    container:
      args: ["--publish_logs", "true"]
status:
  nodes:
`)
	for _, id := range executions {
		fmt.Fprintf(&workflow, `    driver-%d:
      templateName: system-container-driver
      type: Pod
      phase: Succeeded
      inputs:
        parameters:
        - name: kubernetes-config
          value: ""
      outputs:
        parameters:
        - name: pod-spec-patch
          value: '{"containers":[{"name":"main","command":["/kfp-launcher/launch","--execution_id","%d","--"]}]}'
`, id, id)
	}
	return workflow.String()
}
