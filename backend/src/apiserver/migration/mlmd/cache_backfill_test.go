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
	"os"
	"strconv"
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
	for _, row := range fixture.Source.KFP.Runs {
		if row.UUID == legacy.RunUUID {
			run = cacheRun{spec: row.PipelineSpecManifest, workflow: row.WorkflowRuntimeManifest}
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
		name    string
		created int64
		wantKey bool
		skip    string
	}{
		{name: "within window", created: cutoff - 1, wantKey: true},
		{name: "at lower bound", created: cutoff - cacheBackfillWindowSeconds, wantKey: true},
		{name: "older than window", created: cutoff - cacheBackfillWindowSeconds - 1},
		{name: "after cutoff", created: cutoff + 1},
		{name: "mismatched recomputed hash", created: cutoff - 1, skip: "do not reproduce source fingerprint"},
		{name: "mismatched row hash", created: cutoff - 1, skip: "row does not verify the captured fingerprint"},
		{name: "mismatched pipeline", created: cutoff - 1, skip: "row does not verify the producer pipeline"},
		{name: "other namespace", created: cutoff - 1, skip: "does not belong to the producer run and namespace"},
		{name: "missing output", created: cutoff - 1, skip: "captured outputs are unavailable"},
		{name: "missing artifact link", created: cutoff - 1, skip: "has no unambiguous migrated lineage"},
		{name: "missing driver evidence", created: cutoff - 1, skip: "saved driver configuration is unverified"},
		{name: "imported run", created: cutoff - 1, skip: "native cache lookup excludes imported runs"},
		{name: "cached reuse", created: cutoff - 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			candidate := proto.Clone(execution).(*pb.Execution)
			row, savedRun, taskLinks := legacy, run, links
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
			case "missing driver evidence":
				savedRun.workflow = ""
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
			count := backfillNativeCacheKeys(&plan, &Snapshot{Executions: []*pb.Execution{candidate}},
				map[int64]LegacyTask{producerID: row}, map[string]*cacheRun{task.RunUUID: &savedRun}, cutoff)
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
}
