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

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type migrationProjection struct {
	Tasks     []model.Task
	Artifacts []model.Artifact
	Links     []model.ArtifactTask
}

func seedNativeMigrationProjection(t *testing.T, fixture migrationProjection) (*storage.TaskStore, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "native.db")+"?_foreign_keys=on"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(model.AllModels()...))
	create := func(value any) { t.Helper(); require.NoError(t, db.Omit(clause.Associations).Create(value).Error) }
	require.NotEmpty(t, fixture.Tasks)
	namespace := fixture.Tasks[0].Namespace
	create(&model.Experiment{UUID: "fixture-experiment", Name: "Default", Namespace: namespace})
	runs := map[string]bool{}
	for _, task := range fixture.Tasks {
		// Some captured MLMD executions have an empty namespace property.
		if task.Namespace != "" {
			require.Equal(t, namespace, task.Namespace)
		}
		if !runs[task.RunUUID] {
			create(&model.Run{UUID: task.RunUUID, ExperimentId: "fixture-experiment", Namespace: namespace})
			runs[task.RunUUID] = true
		}
	}
	jsonValue := func(value any) string {
		t.Helper()
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		return string(encoded)
	}
	// Administrative seeding preserves IDs and serializes JSON explicitly, like
	// the history importer. Runtime create methods allocate new identities.
	for _, task := range fixture.Tasks {
		require.NoError(t, db.Model(&model.Task{}).Create(map[string]any{
			"UUID": task.UUID, "RunUUID": task.RunUUID, "Namespace": task.Namespace,
			"Name": task.Name, "DisplayName": task.DisplayName, "Type": task.Type,
			"State":       task.State,
			"Fingerprint": task.Fingerprint, "CreatedAtInSec": task.CreatedAtInSec,
			"StartedInSec": task.StartedInSec, "FinishedInSec": task.FinishedInSec,
			"pods": jsonValue(task.Pods), "TypeAttrs": jsonValue(task.TypeAttrs),
			"StatusMetadata":   jsonValue(task.StatusMetadata),
			"InputParameters":  jsonValue(task.InputParameters),
			"OutputParameters": jsonValue(task.OutputParameters),
		}).Error)
	}
	// Resolve parent links after inserting all tasks, as in the migration.
	for _, task := range fixture.Tasks {
		if task.ParentTaskUUID != nil {
			require.NoError(t, db.Model(&model.Task{}).Where("UUID = ?", task.UUID).
				Update("ParentTaskUUID", *task.ParentTaskUUID).Error)
		}
	}
	for _, artifact := range fixture.Artifacts {
		require.NoError(t, db.Model(&model.Artifact{}).Create(map[string]any{
			"UUID": artifact.UUID, "Namespace": artifact.Namespace, "Name": artifact.Name,
			"Type": artifact.Type, "URI": artifact.URI, "URIHash": artifact.URIHash,
			"NumberValue": artifact.NumberValue, "Metadata": jsonValue(artifact.Metadata),
			"CreatedAtInSec": artifact.CreatedAtInSec, "LastUpdateInSec": artifact.LastUpdateInSec,
		}).Error)
	}
	for _, link := range fixture.Links {
		require.NoError(t, link.SyncIterationFromProducer())
		require.NoError(t, db.Model(&model.ArtifactTask{}).Create(map[string]any{
			"UUID": link.UUID, "ArtifactID": link.ArtifactID,
			"TaskID": link.TaskID, "RunUUID": link.RunUUID,
			"Type": link.Type, "Iteration": link.Iteration,
			"ArtifactKey": link.ArtifactKey, "Producer": jsonValue(link.Producer),
		}).Error)
	}
	return storage.NewTaskStore(sqlDB, util.NewFakeTimeForEpoch(), util.NewUUIDGenerator(), dialect.NewDBDialect("sqlite")), db
}

func TestReleasedMigrationArtifactIterationProjection(t *testing.T) {
	task := model.Task{UUID: "task", RunUUID: "run", Namespace: "kubeflow", Name: "produce"}
	artifact := model.Artifact{UUID: "dataset"}
	projection := migrationProjection{Tasks: []model.Task{task}, Artifacts: []model.Artifact{artifact}}
	for _, index := range []int64{0, 1} {
		projection.Links = append(projection.Links, model.ArtifactTask{
			UUID: fmt.Sprintf("link-%d", index), TaskID: task.UUID, RunUUID: task.RunUUID,
			ArtifactID: artifact.UUID, ArtifactKey: "dataset",
			Type:     model.IOType(apiv2.IOType_ITERATOR_OUTPUT),
			Producer: model.JSONData{"taskName": task.Name, "iteration": fmt.Sprint(index)},
		})
	}
	store, db := seedNativeMigrationProjection(t, projection)
	var iterations []int64
	require.NoError(t, db.Model(&model.ArtifactTask{}).Order("Iteration").Pluck("Iteration", &iterations).Error)
	require.Equal(t, []int64{0, 1}, iterations)
	stored, err := store.GetTask(task.UUID)
	require.NoError(t, err)
	apiTask, err := toAPITask(stored, nil)
	require.NoError(t, err)
	outputs := apiTask.GetOutputs().GetArtifacts()
	require.Len(t, outputs, 2)
	var hydratedIterations []int64
	for _, output := range outputs {
		require.Equal(t, apiv2.IOType_ITERATOR_OUTPUT, output.GetType())
		require.Equal(t, "dataset", output.GetArtifactKey())
		require.Equal(t, task.Name, output.GetProducer().GetTaskName())
		require.NotNil(t, output.GetProducer().Iteration)
		hydratedIterations = append(hydratedIterations, output.GetProducer().GetIteration())
	}
	require.ElementsMatch(t, []int64{0, 1}, hydratedIterations)
}

// Verify the released fixture's native task inventory through the current store
// and API converter. The source workflow reports are accounted for separately.
func TestReleasedMigrationProjectionAPI(t *testing.T) {
	data, err := os.ReadFile("../migration/mlmd/testdata/release_218/migration_fixture.json")
	require.NoError(t, err)
	var released struct {
		Source struct {
			MLMD struct {
				Artifacts []struct {
					ID  int64  `json:"id"`
					URI string `json:"uri"`
				} `json:"artifacts"`
			} `json:"mlmd"`
		} `json:"source"`
		Expected struct {
			Tasks []struct {
				Fields model.Task `json:"fields"`
			} `json:"tasks"`
			Artifacts []struct {
				Fields model.Artifact `json:"fields"`
			} `json:"artifacts"`
			ArtifactTasks []struct {
				Fields model.ArtifactTask `json:"fields"`
			} `json:"artifact_tasks"`
			API []struct {
				RunID   string   `json:"run_id"`
				TaskIDs []string `json:"task_ids"`
			} `json:"api"`
		} `json:"expected"`
	}
	require.NoError(t, json.Unmarshal(data, &released))
	sourceArtifactID := func(uri string) int64 {
		t.Helper()
		var ids []int64
		for _, artifact := range released.Source.MLMD.Artifacts {
			if artifact.URI == uri {
				ids = append(ids, artifact.ID)
			}
		}
		require.Len(t, ids, 1, uri)
		return ids[0]
	}
	var projection migrationProjection
	for _, task := range released.Expected.Tasks {
		projection.Tasks = append(projection.Tasks, task.Fields)
	}
	for _, artifact := range released.Expected.Artifacts {
		projection.Artifacts = append(projection.Artifacts, artifact.Fields)
	}
	for _, link := range released.Expected.ArtifactTasks {
		projection.Links = append(projection.Links, link.Fields)
	}
	require.Len(t, projection.Tasks, 66)
	store, db := seedNativeMigrationProjection(t, projection)
	t.Run("exact artifact URI", func(t *testing.T) {
		previousMode := viper.Get(common.MultiUserMode)
		t.Cleanup(func() { viper.Set(common.MultiUserMode, previousMode) })
		viper.Set(common.MultiUserMode, false)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		clock := util.NewFakeTimeForEpoch()
		clients := resource.NewFakeClientManagerOrFatal(clock)
		clients.SetArtifactStore(storage.NewArtifactStore(sqlDB, clock, util.NewUUIDGenerator(), dialect.NewDBDialect("sqlite")))
		manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
		server := createArtifactServer(manager)
		response, err := server.ListArtifacts(context.Background(), &apiv2.ListArtifactRequest{
			Namespace: "kubeflow",
			Filter:    `{"predicates":[{"key":"uri","operation":"EQUALS","stringValue":"s3://release-218-fixture/input"}]}`,
		})
		require.NoError(t, err)
		require.Len(t, response.GetArtifacts(), 1)
		sourceID := sourceArtifactID("s3://release-218-fixture/input")
		wantID := uuid.NewSHA1(uuid.NameSpaceDNS, []byte(fmt.Sprintf("artifact:%d", sourceID))).String()
		require.Equal(t, wantID, response.GetArtifacts()[0].GetArtifactId())
	})
	apiTaskIDs := map[string][]string{}
	apiTasks := map[string]*apiv2.PipelineTask{}
	for _, expected := range projection.Tasks {
		stored, err := store.GetTask(expected.UUID)
		require.NoError(t, err)
		apiTask, err := toAPITask(stored, nil)
		require.NoError(t, err)
		require.Equal(t, expected.UUID, apiTask.GetTaskId())
		require.Equal(t, expected.RunUUID, apiTask.GetRunId())
		require.Equal(t, apiv2.PipelineTask_TaskType(expected.Type), apiTask.GetType())
		require.Equal(t, apiv2.PipelineTask_TaskState(expected.State), apiTask.GetState())
		require.Equal(t, expected.Fingerprint, apiTask.GetCacheFingerprint())
		require.Equal(t, expected.ParentTaskUUID, apiTask.ParentTaskId)
		apiTasks[apiTask.GetTaskId()] = apiTask
		apiTaskIDs[apiTask.GetRunId()] = append(apiTaskIDs[apiTask.GetRunId()], apiTask.GetTaskId())
	}
	var captureRuns []struct {
		Case  string `json:"case"`
		RunID string `json:"run_id"`
	}
	capture, err := os.ReadFile("../migration/mlmd/testdata/release_218/runs.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(capture, &captureRuns))
	runsByCase := make(map[string]string)
	for _, run := range captureRuns {
		runsByCase[run.Case] = run.RunID
	}
	findTask := func(caseName, taskName string, match func(*apiv2.PipelineTask) bool) *apiv2.PipelineTask {
		t.Helper()
		runID := runsByCase[caseName]
		require.NotEmpty(t, runID, caseName)
		var candidates []*apiv2.PipelineTask
		for _, id := range apiTaskIDs[runID] {
			task := apiTasks[id]
			if task.GetName() == taskName && (match == nil || match(task)) {
				candidates = append(candidates, task)
			}
		}
		require.Len(t, candidates, 1, "%s task %s", caseName, taskName)
		return candidates[0]
	}
	producer := findTask("success-first", "produce", nil)
	consumer := findTask("success-first", "consume", nil)
	t.Run("dataset input lineage", func(t *testing.T) {
		artifactID := func(io *apiv2.PipelineTask_InputOutputs, ioType apiv2.IOType) string {
			t.Helper()
			var artifactIDs []string
			for _, group := range io.GetArtifacts() {
				if group.GetArtifactKey() == "dataset" {
					require.Equal(t, ioType, group.GetType())
					for _, artifact := range group.GetArtifacts() {
						artifactIDs = append(artifactIDs, artifact.GetArtifactId())
					}
				}
			}
			require.Len(t, artifactIDs, 1, ioType.String())
			require.NotEmpty(t, artifactIDs[0])
			return artifactIDs[0]
		}
		require.Equal(t, artifactID(producer.GetOutputs(), apiv2.IOType_OUTPUT), artifactID(consumer.GetInputs(), apiv2.IOType_TASK_OUTPUT_INPUT))
	})
	outputs := producer.GetOutputs().GetParameters()
	require.Len(t, outputs, 1)
	require.Equal(t, "Output", outputs[0].GetParameterKey())
	require.Equal(t, "fixture-produced", outputs[0].GetValue().GetStringValue())
	require.Equal(t, apiv2.IOType_OUTPUT, outputs[0].GetType())
	require.Equal(t, "produce", outputs[0].GetProducer().GetTaskName())

	// The captured cache hit reuses the original execution's metrics output.
	cached := findTask("success-cache", "produce", nil)
	require.Equal(t, apiv2.PipelineTask_CACHED, cached.GetState())
	require.Equal(t, producer.GetTaskId(), cached.GetStatusMetadata().GetCustomProperties()["cached_task_id"].GetStringValue())
	var metricURI string
	for _, task := range []*apiv2.PipelineTask{producer, cached} {
		var metrics []*apiv2.Artifact
		for _, group := range task.GetOutputs().GetArtifacts() {
			if group.GetArtifactKey() == "metrics" {
				metrics = append(metrics, group.GetArtifacts()...)
			}
		}
		require.Len(t, metrics, 1)
		require.Equal(t, "accuracy", metrics[0].GetName())
		require.Equal(t, 0.875, metrics[0].GetNumberValue())
		require.Equal(t, 0.125, metrics[0].GetMetadata()["loss"].GetNumberValue(), task.GetTaskId())
		if task == producer {
			metricURI = metrics[0].GetUri()
		}
	}
	var secondary model.Artifact
	lossID := uuid.NewSHA1(uuid.NameSpaceDNS, []byte(fmt.Sprintf("artifact:%d:metric:loss", sourceArtifactID(metricURI)))).String()
	require.NoError(t, db.First(&secondary, "UUID = ?", lossID).Error)
	require.Equal(t, "loss", secondary.Name)
	require.NotNil(t, secondary.NumberValue)
	require.Equal(t, 0.125, *secondary.NumberValue)

	inputs := consumer.GetInputs().GetParameters()
	require.Len(t, inputs, 1)
	require.Equal(t, "value", inputs[0].GetParameterKey())
	require.Equal(t, "fixture-produced", inputs[0].GetValue().GetStringValue())
	require.Equal(t, apiv2.IOType_TASK_OUTPUT_INPUT, inputs[0].GetType())
	require.Equal(t, "produce", inputs[0].GetProducer().GetTaskName())

	loop := findTask("structure", "for-loop-3", func(task *apiv2.PipelineTask) bool {
		attrs := task.GetTypeAttributes()
		return attrs != nil && attrs.IterationCount != nil
	})
	require.Equal(t, int64(2), loop.GetTypeAttributes().GetIterationCount())
	rawLoopInputs := loop.GetInputs().GetParameters()
	require.Len(t, rawLoopInputs, 1)
	require.Equal(t, apiv2.IOType_UNSPECIFIED, rawLoopInputs[0].GetType())
	require.Nil(t, rawLoopInputs[0].GetProducer())
	require.Equal(t, []any{"one", "two"}, rawLoopInputs[0].GetValue().GetListValue().AsSlice())

	iteration := findTask("structure", "for-loop-3", func(task *apiv2.PipelineTask) bool {
		attrs := task.GetTypeAttributes()
		return task.GetParentTaskId() == loop.GetTaskId() && attrs != nil && attrs.IterationIndex != nil && attrs.GetIterationIndex() == 0
	})
	attrs := iteration.GetTypeAttributes()
	require.NotNil(t, attrs)
	require.NotNil(t, attrs.IterationIndex)
	require.Zero(t, attrs.GetIterationIndex())
	iterationInputs := iteration.GetInputs().GetParameters()
	require.Len(t, iterationInputs, 1)
	require.IsType(t, &structpb.Value_StringValue{}, iterationInputs[0].GetValue().GetKind())
	require.Equal(t, "one", iterationInputs[0].GetValue().GetStringValue())
	require.Equal(t, apiv2.IOType_ITERATOR_INPUT, iterationInputs[0].GetType())
	require.Equal(t, "for-loop-3", iterationInputs[0].GetProducer().GetTaskName())
	require.NotNil(t, iterationInputs[0].GetProducer().Iteration)
	require.Zero(t, iterationInputs[0].GetProducer().GetIteration())

	for _, run := range released.Expected.API {
		count, err := store.GetTaskCountForRun(run.RunID)
		require.NoError(t, err)
		require.Equal(t, len(run.TaskIDs), count, run.RunID)
		require.ElementsMatch(t, run.TaskIDs, apiTaskIDs[run.RunID], run.RunID)
		delete(apiTaskIDs, run.RunID)
	}
	require.Empty(t, apiTaskIDs)
}
