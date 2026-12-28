// Copyright 2021 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	sq "github.com/Masterminds/squirrel"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/filter"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	testUUID1 = "123e4567-e89b-12d3-a456-426655441011"
	testUUID2 = "123e4567-e89b-12d3-a456-426655441012"
	testUUID3 = "123e4567-e89b-12d3-a456-426655441013"
	testUUID4 = "123e4567-e89b-12d3-a456-426655441014"
	testUUID5 = "123e4567-e89b-12d3-a456-426655441015"
)

// initializeTaskStore sets up a fake DB with a couple of runs and returns a TaskStore ready for testing.
func TestNativeArtifactInsertDialect(t *testing.T) {
	for _, name := range []string{"mysql", "pgx", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			d := dialect.NewDBDialect(name)
			store := NewArtifactStore(nil, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), d)
			var query string
			exec := func(sql string, args ...any) (sql.Result, error) {
				query = sql
				assert.NotEmpty(t, args)
				return nil, nil
			}
			_, err := store.createArtifactWithExecutor(exec, &model.Artifact{Namespace: "ns1", Name: "artifact"})
			assert.NoError(t, err)
			assert.Contains(t, query, "INSERT INTO "+d.QuoteIdentifier("artifacts"))
			assert.Contains(t, query, d.QuoteIdentifier("Namespace"))
			if name == "pgx" {
				assert.Contains(t, query, "$1")
				assert.NotContains(t, query, "?")
			} else {
				assert.Contains(t, query, "?")
			}
			_, err = createArtifactTaskWithExecutor(exec, util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil), &model.ArtifactTask{TaskID: testUUID1, ArtifactID: testUUID3}, d)
			assert.NoError(t, err)
			assert.Contains(t, query, "INSERT INTO "+d.QuoteIdentifier("artifact_tasks"))
			assert.Contains(t, query, d.QuoteIdentifier("ArtifactID"))
			if name == "pgx" {
				assert.Contains(t, query, "$1")
				assert.NotContains(t, query, "?")
			}
		})
	}
}

func initializeTaskStore() (*sql.DB, *TaskStore, *RunStore) {
	db, testDialect := NewFakeDBOrFatal()
	fakeTime := util.NewFakeTimeForEpoch()
	// Seed a couple of runs to satisfy Task foreign key constraint.
	runStore := NewRunStore(db, fakeTime, testDialect)
	run1 := &model.Run{
		UUID:         "run-1",
		ExperimentId: "exp-1",
		K8SName:      "run1",
		DisplayName:  "run1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			Conditions:       "Running",
			State:            model.RuntimeStateRunning,
		},
	}
	run2 := &model.Run{
		UUID:         "run-2",
		ExperimentId: "exp-2",
		K8SName:      "run2",
		DisplayName:  "run2",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns2",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   2,
			ScheduledAtInSec: 2,
			Conditions:       "Succeeded",
			State:            model.RuntimeStateSucceeded,
		},
	}
	_, _ = runStore.CreateRun(run1)
	_, _ = runStore.CreateRun(run2)

	// Create task store with controllable UUID generator
	taskStore := NewTaskStore(db, fakeTime, util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), testDialect)
	return db, taskStore, runStore
}

func createTaskPod(name, uid string, typ apiv2.PipelineTask_TaskPodType) *apiv2.PipelineTask_TaskPod {
	return &apiv2.PipelineTask_TaskPod{
		Name: name,
		Uid:  uid,
		Type: typ,
	}
}

func createTaskPodsAsJSONSlice(pods ...*apiv2.PipelineTask_TaskPod) model.JSONSlice {
	podsAsSlice, err := model.ProtoSliceToJSONSlice(pods)
	if err != nil {
		panic(err)
	}
	return podsAsSlice
}

// Minimal test to ensure model<->DB mapping remains valid.
func TestTaskAPIFieldMap(t *testing.T) {
	for _, modelField := range (&model.Task{}).APIToModelFieldMap() {
		assert.Contains(t, taskColumns, modelField)
	}
}

func TestTaskStoreOperatesWithDeferredCacheColumn(t *testing.T) {
	db, original, _ := initializeTaskStore()
	defer db.Close()
	_, err := db.Exec("ALTER TABLE tasks DROP COLUMN CachedTaskUUID")
	require.NoError(t, err)
	store := NewTaskStore(db, original.time, original.uuid, original.dbDialect)

	producer := testUUID2
	created, err := store.CreateTask(&model.Task{
		RunUUID: "run-1", Namespace: "ns1", Name: "cache-hit",
		State: model.TaskStatus(apiv2.PipelineTask_CACHED), Fingerprint: "cache-key", CachedTaskUUID: &producer,
	})
	require.NoError(t, err)
	fetched, err := store.GetTask(created.UUID)
	require.NoError(t, err)
	require.Nil(t, fetched.CachedTaskUUID)
	batch, err := store.GetTasksByIDs([]string{created.UUID})
	require.NoError(t, err)
	require.Nil(t, batch[created.UUID].CachedTaskUUID)

	updated, err := store.UpdateTask(&model.Task{
		UUID: created.UUID, StatusMetadata: model.JSONData{"customProperties": map[string]any{"note": "keep"}},
	})
	require.NoError(t, err)
	require.Nil(t, updated.CachedTaskUUID)

	_, err = db.Exec("ALTER TABLE tasks ADD COLUMN CachedTaskUUID varchar(191)")
	require.NoError(t, err)
	seedDeferredCacheProducer(t, store, producer)
	updated, err = store.UpdateTask(&model.Task{UUID: created.UUID, Name: "updated", CachedTaskUUID: &producer})
	require.NoError(t, err)
	require.Equal(t, &producer, updated.CachedTaskUUID)
	var stored string
	require.NoError(t, db.QueryRow("SELECT CachedTaskUUID FROM tasks WHERE UUID=?", created.UUID).Scan(&stored))
	require.Equal(t, producer, stored)
	require.Equal(t, "keep", updated.StatusMetadata["customProperties"].(map[string]any)["note"])
}

func TestTaskStoreRetriesFailedCacheColumnInspection(t *testing.T) {
	db, original, _ := initializeTaskStore()
	defer db.Close()
	existing, err := original.CreateTask(&model.Task{RunUUID: "run-1", Namespace: "ns1", Name: "existing"})
	require.NoError(t, err)
	_, err = db.Exec("ALTER TABLE tasks DROP COLUMN CachedTaskUUID")
	require.NoError(t, err)

	// Hold the only connection until the constructor's schema probe times out.
	db.SetMaxOpenConns(1)
	connection, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer connection.Close()
	store := NewTaskStore(db, original.time, util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil), original.dbDialect)
	require.NoError(t, connection.Close())

	fetched, err := store.GetTask(existing.UUID)
	require.NoError(t, err)
	assert.Nil(t, fetched.CachedTaskUUID, "reads must use the compatible projection after a failed probe")
	producer := testUUID3
	created, err := store.CreateTask(&model.Task{
		RunUUID: "run-1", Namespace: "ns1", Name: "cache-hit",
		State: model.TaskStatus(apiv2.PipelineTask_CACHED), Fingerprint: "cache-key", CachedTaskUUID: &producer,
	})
	require.NoError(t, err)
	require.Nil(t, created.CachedTaskUUID)

	_, err = db.Exec("ALTER TABLE tasks ADD COLUMN CachedTaskUUID varchar(191)")
	require.NoError(t, err)
	seedDeferredCacheProducer(t, store, producer)
	_, err = store.UpdateTask(&model.Task{UUID: created.UUID, CachedTaskUUID: &producer})
	require.NoError(t, err)
	fetched, err = store.GetTask(created.UUID)
	require.NoError(t, err)
	require.Equal(t, &producer, fetched.CachedTaskUUID)
}

func seedDeferredCacheProducer(t *testing.T, store *TaskStore, id string) {
	t.Helper()
	producerStore := NewTaskStore(store.db, store.time, util.NewFakeUUIDGeneratorOrFatal(id, nil), store.dbDialect)
	_, err := producerStore.CreateTask(&model.Task{
		RunUUID: "run-2", Namespace: "ns2", Name: "cache-producer",
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), Fingerprint: "cache-key",
	})
	require.NoError(t, err)
}

func TestCreateTask_Success(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	pods := createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR))
	task := &model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             pods,
		Fingerprint:      "fp-1",
		Name:             "taskA",
		ParentTaskUUID:   strPTR(""),
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData(map[string]interface{}{"k": "v"}),
	}

	created, err := taskStore.CreateTask(task)
	assert.NoError(t, err)
	assert.Equal(t, testUUID1, created.UUID)
	// CreatedAt and StartedInSec should be auto-populated to the same timestamp (fake time starts from 0 -> 1)
	assert.Equal(t, created.CreatedAtInSec, created.StartedInSec)
	assert.Greater(t, created.CreatedAtInSec, int64(0))

	// Verify it can be fetched back
	fetched, err := taskStore.GetTask(created.UUID)
	assert.NoError(t, err)
	assert.Equal(t, created.UUID, fetched.UUID)
	assert.Equal(t, "ns1", fetched.Namespace)
	assert.Equal(t, "run-1", fetched.RunUUID)
	assert.Equal(t, pods, fetched.Pods)
	assert.Equal(t, "fp-1", fetched.Fingerprint)
	assert.Equal(t, "taskA", fetched.Name)
	assert.Equal(t, model.TaskStatus(1), fetched.State)
	assert.Equal(t, model.TaskType(0), fetched.Type)
}

func TestCreateTask_ReusesExistingLogicalIdentity(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	firstTask, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_DRIVER)),
		Fingerprint:      "fp-1",
		Name:             "taskA",
		ScopePath:        "root.pipeline.taskA",
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             model.TaskType(apiv2.PipelineTask_RUNTIME),
		TypeAttrs:        model.JSONData{},
	})
	require.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil)
	retriedTask, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p2", "uid2", apiv2.PipelineTask_DRIVER)),
		Fingerprint:      "fp-2",
		Name:             "taskA",
		ParentTaskUUID:   strPTR(""),
		ScopePath:        "root.pipeline.taskA",
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             model.TaskType(apiv2.PipelineTask_RUNTIME),
		TypeAttrs:        model.JSONData{},
	})
	require.NoError(t, err)

	assert.Equal(t, firstTask.UUID, retriedTask.UUID)
	require.NotNil(t, firstTask.LogicalKey)
	assert.Equal(t, firstTask.LogicalKey, retriedTask.LogicalKey)
	opts, _ := list.NewOptions(&model.Task{}, 10, "", nil)
	tasks, total, _, err := taskStore.ListTasks(&model.FilterContext{}, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, len(tasks))
	assert.Equal(t, 1, total)
}

func TestCreateTask_DifferentParentsCreateDistinctTasks(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	firstParentID := "parent-1"
	secondParentID := "parent-2"
	require.NoError(t, insertTaskForTest(db, firstParentID, "parent-one"))
	require.NoError(t, insertTaskForTest(db, secondParentID, "parent-two"))

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	firstTask, err := taskStore.CreateTask(logicalTaskForTest(strPTR(firstParentID)))
	require.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil)
	secondTask, err := taskStore.CreateTask(logicalTaskForTest(strPTR(secondParentID)))
	require.NoError(t, err)

	assert.NotEqual(t, firstTask.UUID, secondTask.UUID)
	assert.NotEqual(t, firstTask.LogicalKey, secondTask.LogicalKey)
}

func TestCreateTask_ConcurrentRetriesCreateOneTask(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	db.SetMaxOpenConns(1)

	firstStore := NewTaskStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), taskStore.dbDialect)
	secondStore := NewTaskStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil), taskStore.dbDialect)
	stores := []*TaskStore{firstStore, secondStore}

	start := make(chan struct{})
	results := make(chan *model.Task, len(stores))
	errors := make(chan error, len(stores))
	var waitGroup sync.WaitGroup
	for _, store := range stores {
		waitGroup.Add(1)
		go func(taskStore *TaskStore) {
			defer waitGroup.Done()
			<-start
			createdTask, err := taskStore.CreateTask(logicalTaskForTest(nil))
			results <- createdTask
			errors <- err
		}(store)
	}
	close(start)
	waitGroup.Wait()
	close(results)
	close(errors)

	for err := range errors {
		require.NoError(t, err)
	}
	var taskID string
	for createdTask := range results {
		require.NotNil(t, createdTask)
		if taskID == "" {
			taskID = createdTask.UUID
		} else {
			assert.Equal(t, taskID, createdTask.UUID)
		}
	}
	opts, err := list.NewOptions(&model.Task{}, 10, "", nil)
	require.NoError(t, err)
	tasks, total, _, err := firstStore.ListTasks(&model.FilterContext{}, opts)
	require.NoError(t, err)
	assert.Len(t, tasks, 1)
	assert.Equal(t, 1, total)
}

func logicalTaskForTest(parentTaskUUID *string) *model.Task {
	return &model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             model.JSONSlice{},
		Name:             "nested-task",
		ParentTaskUUID:   parentTaskUUID,
		ScopePath:        "root.outer.inner.nested-task",
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             model.TaskType(apiv2.PipelineTask_RUNTIME),
		TypeAttrs:        model.JSONData{"iterationIndex": float64(0)},
	}
}

func insertTaskForTest(db *sql.DB, taskID, name string) error {
	_, err := db.Exec(
		`INSERT INTO tasks (
			UUID, Namespace, RunUUID, pods, CreatedAtInSec, StartedInSec,
			FinishedInSec, Fingerprint, Name, State, StateHistory,
			InputParameters, OutputParameters, Type, TypeAttrs, ScopePath
		) VALUES (?, 'ns1', 'run-1', '[]', 1, 1, 0, '', ?, ?, '[]', '[]', '[]', ?, '{}', ?)`,
		taskID,
		name,
		apiv2.PipelineTask_RUNNING,
		apiv2.PipelineTask_DAG,
		"root."+name,
	)
	return err
}

func TestCreateTask_DifferentIterationIndexCreatesDistinctTasks(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	firstTask, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_DRIVER)),
		Name:             "loop-body",
		ScopePath:        "root.loop-body",
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             model.TaskType(apiv2.PipelineTask_RUNTIME),
		TypeAttrs:        model.JSONData{"iterationIndex": float64(0)},
	})
	require.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil)
	secondTask, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p2", "uid2", apiv2.PipelineTask_DRIVER)),
		Name:             "loop-body",
		ScopePath:        "root.loop-body",
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             model.TaskType(apiv2.PipelineTask_RUNTIME),
		TypeAttrs:        model.JSONData{"iterationIndex": float64(1)},
	})
	require.NoError(t, err)

	assert.NotEqual(t, firstTask.UUID, secondTask.UUID)
}

func TestGetTask_NotFound(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	_, err := taskStore.GetTask(testUUID1)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
}

func TestListTasks_BasicAndFilters(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	// Create a parent task and two child tasks under different runs/namespaces
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	parent, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-parent",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData{},
	})
	assert.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil)
	_, err = taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		ParentTaskUUID:   strPTR(parent.UUID),
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p2", "uid2", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-c1",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData{},
	})
	assert.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID3, nil)
	_, err = taskStore.CreateTask(&model.Task{
		Namespace:        "ns2",
		RunUUID:          "run-2",
		ParentTaskUUID:   strPTR(parent.UUID),
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p3", "uid3", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-c2",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData{},
	})
	assert.NoError(t, err)

	// List all tasks
	opts, _ := list.NewOptions(&model.Task{}, 10, "", nil)
	all, total, npt, err := taskStore.ListTasks(&model.FilterContext{}, opts)
	assert.NoError(t, err)
	assert.Equal(t, 3, len(all))
	assert.Equal(t, 3, total)
	assert.Equal(t, "", npt)

	// Filter by RunUUID
	opts2, _ := list.NewOptions(&model.Task{}, 10, "", nil)
	runFiltered, total2, _, err := taskStore.ListTasks(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.RunResourceType, ID: "run-1"}}, opts2)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(runFiltered))
	assert.Equal(t, 2, total2)

	// Filter by ParentTaskUUID (child tasks)
	opts3, _ := list.NewOptions(&model.Task{}, 10, "", nil)
	children, total3, _, err := taskStore.ListTasks(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.TaskResourceType, ID: parent.UUID}}, opts3)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(children))
	assert.Equal(t, 2, total3)
}

func TestUpdateTask_Success(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	pod1 := createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)
	pod2 := createTaskPod("p2", "uid2", apiv2.PipelineTask_EXECUTOR)
	// Create a task
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	created, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(pod1),
		Fingerprint:      "fp-0",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)

	// Deep copy the task for updates
	updatedTask := &model.Task{
		UUID:             created.UUID,
		Namespace:        created.Namespace,
		RunUUID:          created.RunUUID,
		Pods:             created.Pods,
		Fingerprint:      created.Fingerprint,
		Name:             created.Name,
		DisplayName:      created.DisplayName,
		ParentTaskUUID:   created.ParentTaskUUID,
		State:            created.State,
		StateHistory:     created.StateHistory,
		InputParameters:  created.InputParameters,
		OutputParameters: created.OutputParameters,
		Type:             created.Type,
		TypeAttrs:        created.TypeAttrs,
		CreatedAtInSec:   created.CreatedAtInSec,
		StartedInSec:     created.StartedInSec,
	}

	// Update some fields
	updatedTask.Name = "updatedName"
	updatedTask.Fingerprint = "fp-1"
	updatedTask.Pods = createTaskPodsAsJSONSlice(pod1, pod2)
	updatedTask.State = 2
	updated, err := taskStore.UpdateTask(updatedTask)
	assert.NoError(t, err)
	assert.Equal(t, created.UUID, updated.UUID)
	assert.Equal(t, "updatedName", updated.Name)
	assert.Equal(t, "fp-1", updated.Fingerprint)
	assert.Equal(t, createTaskPodsAsJSONSlice(pod1, pod2), updated.Pods)
	assert.Equal(t, model.TaskStatus(2), updated.State)
}

func TestUpdateTask_LifecycleMessageSetAndCleared(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	created, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-0",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		TypeAttrs:        map[string]interface{}{},
	})
	require.NoError(t, err)

	lmSet := model.LargeText("ImagePullBackOff")
	updated, err := taskStore.UpdateTask(&model.Task{
		UUID:             created.UUID,
		LifecycleMessage: &lmSet,
	})
	require.NoError(t, err)
	require.NotNil(t, updated.LifecycleMessage)
	assert.Equal(t, model.LargeText("ImagePullBackOff"), *updated.LifecycleMessage)

	renamed, err := taskStore.UpdateTask(&model.Task{
		UUID: created.UUID,
		Name: "keep-message",
	})
	require.NoError(t, err)
	assert.Equal(t, "keep-message", renamed.Name)
	require.NotNil(t, renamed.LifecycleMessage)
	assert.Equal(t, model.LargeText("ImagePullBackOff"), *renamed.LifecycleMessage)

	lmClear := model.LargeText("")
	cleared, err := taskStore.UpdateTask(&model.Task{
		UUID:             created.UUID,
		LifecycleMessage: &lmClear,
	})
	require.NoError(t, err)
	assert.Nil(t, cleared.LifecycleMessage)
}

func TestUpdateTask_LifecycleCategorySetAndCleared(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	created, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-0",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		TypeAttrs:        map[string]interface{}{},
	})
	require.NoError(t, err)

	category := string(util.FailureCategoryImagePull)
	updated, err := taskStore.UpdateTask(&model.Task{
		UUID:              created.UUID,
		LifecycleCategory: &category,
	})
	require.NoError(t, err)
	require.NotNil(t, updated.LifecycleCategory)
	assert.Equal(t, string(util.FailureCategoryImagePull), *updated.LifecycleCategory)

	renamed, err := taskStore.UpdateTask(&model.Task{
		UUID: created.UUID,
		Name: "keep-category",
	})
	require.NoError(t, err)
	assert.Equal(t, "keep-category", renamed.Name)
	require.NotNil(t, renamed.LifecycleCategory)
	assert.Equal(t, string(util.FailureCategoryImagePull), *renamed.LifecycleCategory)

	clearedCategory := ""
	cleared, err := taskStore.UpdateTask(&model.Task{
		UUID:              created.UUID,
		LifecycleCategory: &clearedCategory,
	})
	require.NoError(t, err)
	assert.Nil(t, cleared.LifecycleCategory)
}

func TestUpdateTask_MergesParameters(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	// Create a task with initial input parameters
	val1, _ := structpb.NewValue("initial-input")
	initialParam := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val1,
		ParameterKey: "common-param",
		Type:         apiv2.IOType_COMPONENT_INPUT,
	}
	initialParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{initialParam})
	assert.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	created, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-0",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  initialParams,
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)

	// Simulate first update from iteration 0
	valIter0, _ := structpb.NewValue("output-from-iter-0")
	iter0Param := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        valIter0,
		ParameterKey: "loop-output",
		Type:         apiv2.IOType_ITERATOR_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName:  "loop-task",
			Iteration: int64PTR(0),
		},
	}
	iter0Params, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{iter0Param})
	assert.NoError(t, err)

	update1 := &model.Task{
		UUID:             created.UUID,
		OutputParameters: iter0Params,
	}
	updated1, err := taskStore.UpdateTask(update1)
	assert.NoError(t, err)

	// Verify first update has both initial input param and iter0 output param
	assert.Equal(t, 1, len(updated1.InputParameters))
	assert.Equal(t, 1, len(updated1.OutputParameters))

	// Simulate second update from iteration 1
	valIter1, _ := structpb.NewValue("output-from-iter-1")
	iter1Param := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        valIter1,
		ParameterKey: "loop-output",
		Type:         apiv2.IOType_ITERATOR_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName:  "loop-task",
			Iteration: int64PTR(1),
		},
	}
	iter1Params, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{iter1Param})
	assert.NoError(t, err)

	update2 := &model.Task{
		UUID:             created.UUID,
		OutputParameters: iter1Params,
	}
	updated2, err := taskStore.UpdateTask(update2)
	assert.NoError(t, err)

	// Verify second update preserves both iter0 and iter1 output params
	assert.Equal(t, 1, len(updated2.InputParameters))
	assert.Equal(t, 2, len(updated2.OutputParameters), "Should have both iteration 0 and 1 output parameters")

	// Verify both iterations are present
	typeFunc := func() *apiv2.PipelineTask_InputOutputs_IOParameter {
		return &apiv2.PipelineTask_InputOutputs_IOParameter{}
	}
	outputProtos, err := model.JSONSliceToProtoSlice(updated2.OutputParameters, typeFunc)
	assert.NoError(t, err)

	iterations := make(map[int64]bool)
	for _, p := range outputProtos {
		if p.Producer != nil && p.Producer.Iteration != nil {
			iterations[*p.Producer.Iteration] = true
		}
	}
	assert.True(t, iterations[0], "Should have iteration 0 parameter")
	assert.True(t, iterations[1], "Should have iteration 1 parameter")
}

func TestResetTasksForRetry_ClearsAttemptLocalStateAndPreservesHistory(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "old-pod", Uid: "old-uid", Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)
	outputs, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{{
		ParameterKey: "result",
		Value:        structpb.NewStringValue("stale"),
		Type:         apiv2.IOType_OUTPUT,
	}})
	require.NoError(t, err)

	created, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Name:             "retry-me",
		ScopePath:        "root.retry-me",
		Type:             model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:            model.TaskStatus(apiv2.PipelineTask_FAILED),
		Fingerprint:      "fp-retry",
		Pods:             pods,
		StatusMetadata:   model.JSONData{"message": "old failure"},
		OutputParameters: outputs,
		TypeAttrs:        model.JSONData{},
		FinishedInSec:    10,
	})
	require.NoError(t, err)

	err = taskStore.ResetTasksForRetry("run-1", 0, []string{created.UUID})
	require.NoError(t, err)

	retried, err := taskStore.GetTask(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), retried.State)
	assert.Equal(t, int64(0), retried.FinishedInSec)
	assert.Nil(t, retried.StatusMetadata)
	assert.Empty(t, retried.Pods)
	assert.Empty(t, retried.OutputParameters)
	require.NotEmpty(t, retried.StateHistory)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), getLastTaskState(retried.StateHistory))
}

func TestGetChildTasks_ReturnsChildren(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	parent, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Name:             "parent",
		DisplayName:      "Parent Task",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-p",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil)
	_, err = taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		ParentTaskUUID:   strPTR(parent.UUID),
		Name:             "child-a",
		DisplayName:      "First Child",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-a",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID3, nil)
	_, err = taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		ParentTaskUUID:   strPTR(parent.UUID),
		Name:             "child-b",
		DisplayName:      "Second Child",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-b",
		State:            2,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)

	children, err := taskStore.GetChildTasks(parent.UUID)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(children))
}

func TestListTasks_FilterPredicates_EqualsOnColumns(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	// Seed 3 tasks across 2 runs with differing names, statuses and fingerprints.
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	_, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Name:             "alpha",
		DisplayName:      "Alpha Task",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-alpha",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil)
	_, err = taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Name:             "beta",
		DisplayName:      "Beta Task",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-beta",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID3, nil)
	_, err = taskStore.CreateTask(&model.Task{
		Namespace:        "ns2",
		RunUUID:          "run-2",
		Name:             "gamma",
		DisplayName:      "Gamma Task",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-gamma",
		State:            2,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)

	// name == "beta"
	f1Proto := &apiv2.Filter{
		Predicates: []*apiv2.Predicate{
			{Key: "name", Operation: apiv2.Predicate_EQUALS, Value: &apiv2.Predicate_StringValue{StringValue: "beta"}},
		}}
	f1, err := filter.New(f1Proto)
	assert.NoError(t, err)
	opts1, err := list.NewOptions(&model.Task{}, 20, "", f1)
	assert.NoError(t, err)
	res1, total1, _, err := taskStore.ListTasks(&model.FilterContext{}, opts1)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(res1))
	assert.Equal(t, 1, total1)
	assert.Equal(t, "beta", res1[0].Name)

	// status == 2
	f2Proto := &apiv2.Filter{
		Predicates: []*apiv2.Predicate{
			{Key: "status", Operation: apiv2.Predicate_EQUALS, Value: &apiv2.Predicate_IntValue{IntValue: 2}},
		},
	}
	f2, err := filter.New(f2Proto)
	assert.NoError(t, err)
	opts2, err := list.NewOptions(&model.Task{}, 20, "", f2)
	assert.NoError(t, err)
	res2, total2, _, err := taskStore.ListTasks(&model.FilterContext{}, opts2)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(res2))
	assert.Equal(t, 1, total2)
	assert.Equal(t, model.TaskStatus(2), res2[0].State)

	// cache_fingerprint == "fp-alpha"
	f3Proto := &apiv2.Filter{
		Predicates: []*apiv2.Predicate{
			{Key: "cache_fingerprint", Operation: apiv2.Predicate_EQUALS, Value: &apiv2.Predicate_StringValue{StringValue: "fp-alpha"}},
		}}
	f3, err := filter.New(f3Proto)
	assert.NoError(t, err)
	opts3, err := list.NewOptions(&model.Task{}, 20, "", f3)
	assert.NoError(t, err)
	res3, total3, _, err := taskStore.ListTasks(&model.FilterContext{}, opts3)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(res3))
	assert.Equal(t, 1, total3)
	assert.Equal(t, "fp-alpha", res3[0].Fingerprint)

	// Combined: run_id == "run-1" AND status == 1
	f4Proto := &apiv2.Filter{
		Predicates: []*apiv2.Predicate{
			{Key: "run_id", Operation: apiv2.Predicate_EQUALS, Value: &apiv2.Predicate_StringValue{StringValue: "run-1"}},
			{Key: "status", Operation: apiv2.Predicate_EQUALS, Value: &apiv2.Predicate_IntValue{IntValue: 1}},
		}}
	f4, err := filter.New(f4Proto)
	assert.NoError(t, err)
	opts4, err := list.NewOptions(&model.Task{}, 20, "", f4)
	assert.NoError(t, err)
	res4, total4, _, err := taskStore.ListTasks(&model.FilterContext{}, opts4)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(res4))
	assert.Equal(t, 2, total4)
}

func TestListTasks_PaginationWithToken(t *testing.T) {
	// Setup
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	// Seed 5 tasks. FakeTime.Now() increments per call, so CreatedAtInSec/StartedInSec are strictly increasing
	uuids := []string{testUUID1, testUUID2, testUUID3, testUUID4, testUUID5}
	for i, id := range uuids {
		// Control UUID so key tie-breaker is predictable if same timestamp ever occurred
		taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(id, nil)
		_, err := taskStore.CreateTask(&model.Task{
			Namespace:        "ns1",
			RunUUID:          "run-1",
			Name:             fmt.Sprintf("task-%d", i+1),
			Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
			Fingerprint:      fmt.Sprintf("fp-%d", i+1),
			State:            1,
			StateHistory:     model.JSONSlice{},
			InputParameters:  model.JSONSlice{},
			OutputParameters: model.JSONSlice{},
			Type:             0,
			TypeAttrs:        map[string]interface{}{},
		})
		assert.NoError(t, err)
	}

	// Page 1
	opts1, _ := list.NewOptions(&model.Task{}, 2, "", nil)
	page1, total1, token1, err := taskStore.ListTasks(&model.FilterContext{}, opts1)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(page1))
	assert.Equal(t, 5, total1)
	assert.NotEmpty(t, token1)

	// Page 2 using token
	opts2, err := list.NewOptionsFromToken(token1, 2)
	assert.NoError(t, err)
	page2, total2, token2, err := taskStore.ListTasks(&model.FilterContext{}, opts2)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(page2))
	assert.Equal(t, 5, total2)
	assert.NotEmpty(t, token2)

	// Page 3 using token (should be the last 1 item, then empty token)
	opts3, err := list.NewOptionsFromToken(token2, 2)
	assert.NoError(t, err)
	page3, total3, token3, err := taskStore.ListTasks(&model.FilterContext{}, opts3)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(page3))
	assert.Equal(t, 5, total3)
	assert.Empty(t, token3)
}

// A task with no parent has a NULL ParentTaskUUID. Paging by parent_task_id has
// to walk the tasks with a parent first and then the NULL block, in both
// directions, without repeating or skipping a task.
func TestListTasks_SortByParentTaskIdPaginatesThroughNulls(t *testing.T) {
	const (
		parentOne  = "123e4567-e89b-12d3-a456-426655442090"
		parentTwo  = "123e4567-e89b-12d3-a456-426655442010"
		lone       = "123e4567-e89b-12d3-a456-426655442050"
		childOneA  = "123e4567-e89b-12d3-a456-426655442061"
		childOneB  = "123e4567-e89b-12d3-a456-426655442071"
		childTwoA  = "123e4567-e89b-12d3-a456-426655442021"
		childTwoB  = "123e4567-e89b-12d3-a456-426655442031"
		otherRunID = "123e4567-e89b-12d3-a456-426655442080"
	)
	type seed struct{ id, parentID, runID string }

	// Seeds are created in an order that matches neither the parent order nor
	// the UUID order. The task in run-2 must never show up.
	scenarios := []struct {
		name     string
		seeds    []seed
		wantAsc  []string
		wantDesc []string
	}{
		{
			name:     "all parentless",
			seeds:    []seed{{testUUID3, "", "run-1"}, {testUUID1, "", "run-1"}, {otherRunID, "", "run-2"}, {testUUID2, "", "run-1"}},
			wantAsc:  []string{testUUID1, testUUID2, testUUID3},
			wantDesc: []string{testUUID3, testUUID2, testUUID1},
		},
		{
			name: "mixed with shared parents",
			seeds: []seed{
				{parentOne, "", "run-1"},
				{parentTwo, "", "run-1"},
				{lone, "", "run-1"},
				{childOneB, parentOne, "run-1"},
				{childTwoA, parentTwo, "run-1"},
				{otherRunID, "", "run-2"},
				{childOneA, parentOne, "run-1"},
				{childTwoB, parentTwo, "run-1"},
			},
			// Two children per parent, then the NULL block, which sorts last either way.
			wantAsc:  []string{childTwoA, childTwoB, childOneA, childOneB, parentTwo, lone, parentOne},
			wantDesc: []string{childOneB, childOneA, childTwoB, childTwoA, parentOne, lone, parentTwo},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			db, taskStore, _ := initializeTaskStore()
			defer db.Close()

			for i, s := range sc.seeds {
				task := &model.Task{
					Namespace:        "ns1",
					RunUUID:          s.runID,
					Name:             fmt.Sprintf("task-%d", i),
					Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
					Fingerprint:      fmt.Sprintf("fp-%d", i),
					State:            1,
					StateHistory:     model.JSONSlice{},
					InputParameters:  model.JSONSlice{},
					OutputParameters: model.JSONSlice{},
					TypeAttrs:        model.JSONData{},
				}
				if s.parentID != "" {
					parentID := s.parentID
					task.ParentTaskUUID = &parentID
				}
				taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(s.id, nil)
				_, err := taskStore.CreateTask(task)
				require.NoError(t, err)
			}

			runOne := &model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.RunResourceType, ID: "run-1"}}
			for _, order := range []struct {
				sortBy string
				want   []string
			}{
				{"parent_task_id", sc.wantAsc},
				{"parent_task_id desc", sc.wantDesc},
			} {
				// Page sizes 1 to 3 put the first NULL row both at the start of a
				// page and in the middle of one.
				for pageSize := 1; pageSize <= 3; pageSize++ {
					t.Run(fmt.Sprintf("%s/page size %d", order.sortBy, pageSize), func(t *testing.T) {
						got := listTaskIDs(t, taskStore, runOne, order.sortBy, pageSize, len(order.want)+1)
						assert.Equal(t, order.want, got)
					})
				}
			}
		})
	}
}

// listTaskIDs follows page tokens until they run out and fails if that takes
// more than maxPages.
func listTaskIDs(t *testing.T, taskStore *TaskStore, filterContext *model.FilterContext, sortBy string, pageSize, maxPages int) []string {
	t.Helper()
	opts, err := list.NewOptions(&model.Task{}, pageSize, sortBy, nil)
	require.NoError(t, err)

	var ids []string
	for page := 0; page < maxPages; page++ {
		tasks, _, nextPageToken, err := taskStore.ListTasks(filterContext, opts)
		require.NoError(t, err)
		for _, task := range tasks {
			ids = append(ids, task.UUID)
		}
		if nextPageToken == "" {
			return ids
		}
		opts, err = list.NewOptionsFromToken(nextPageToken, pageSize)
		require.NoError(t, err)
	}
	t.Fatalf("sorting by %q with page size %d still had a page token after %d pages, got %v", sortBy, pageSize, maxPages, ids)
	return nil
}

func TestTaskParameters_PersistAndFetch(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	// Build two simple IOParameter protos for inputs and outputs
	inVal, _ := structpb.NewValue("in-val")
	outVal, _ := structpb.NewValue("out-val")
	inParam := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        inVal,
		ParameterKey: "in-name",
	}
	outParam := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        outVal,
		ParameterKey: "param-y",
		Producer: &apiv2.IOProducer{
			TaskName: "task-x",
		},
	}
	inParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{inParam})
	assert.NoError(t, err)
	outParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{outParam})
	assert.NoError(t, err)

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	created, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-param",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  inParams,
		OutputParameters: outParams,
		Type:             0,
		TypeAttrs:        model.JSONData{},
	})
	assert.NoError(t, err)

	fetched, err := taskStore.GetTask(created.UUID)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(fetched.InputParameters))
	assert.Equal(t, 1, len(fetched.OutputParameters))
}

func TestHydrateArtifactsForTask_GetAndList(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	// Create a task under run-1
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	task, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-art",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData{},
	})
	assert.NoError(t, err)

	// Create two artifacts via the ArtifactStore
	artifactStore := NewArtifactStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil), taskStore.dbDialect)
	artIn, err := artifactStore.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      0,
		URI:       strPTR("s3://bucket/in"),
		Name:      "in-art",
	})
	assert.NoError(t, err)
	artifactStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID3, nil)
	artOut, err := artifactStore.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      0,
		URI:       strPTR("s3://bucket/out"),
		Name:      "out-art",
	})
	assert.NoError(t, err)

	// Link artifacts to task via artifact_tasks
	ats1 := NewArtifactTaskStore(db, util.NewFakeUUIDGeneratorOrFatal("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaa1", nil), taskStore.dbDialect)
	// Input link with no producer fields -> ResolvedValue
	_, err = ats1.CreateArtifactTask(&model.ArtifactTask{
		ArtifactID:  artIn.UUID,
		TaskID:      task.UUID,
		Type:        model.IOType(apiv2.IOType_COMPONENT_INPUT),
		RunUUID:     task.RunUUID,
		ArtifactKey: "input-key",
	})
	assert.NoError(t, err)
	// Output link with producer fields -> PipelineChannel
	ats2 := NewArtifactTaskStore(db, util.NewFakeUUIDGeneratorOrFatal("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaa2", nil), taskStore.dbDialect)
	_, err = ats2.CreateArtifactTask(&model.ArtifactTask{
		ArtifactID: artOut.UUID,
		TaskID:     task.UUID,
		Type:       model.IOType(apiv2.IOType_OUTPUT),
		RunUUID:    task.RunUUID,
		Producer: model.JSONData{
			"taskName": "producer-task",
		},
		ArtifactKey: "output-key",
	})
	assert.NoError(t, err)

	// Verify GetTask hydrates artifacts
	fetched, err := taskStore.GetTask(task.UUID)
	assert.NoError(t, err)
	if assert.Equal(t, 1, len(fetched.InputArtifactsHydrated)) {
		ia := fetched.InputArtifactsHydrated[0]
		assert.Equal(t, "input-key", ia.Key)
		if assert.NotNil(t, ia.Value) {
			assert.Equal(t, "in-art", ia.Value.Name)
		}
	}
	if assert.Equal(t, 1, len(fetched.OutputArtifactsHydrated)) {
		oa := fetched.OutputArtifactsHydrated[0]
		assert.NotNil(t, oa.Producer)
		assert.Equal(t, "producer-task", oa.Producer.TaskName)
		assert.Equal(t, "output-key", oa.Key)
		if assert.NotNil(t, oa.Value) {
			assert.Equal(t, "out-art", oa.Value.Name)
		}
	}

	// Verify ListTasks hydrates artifacts as well
	opts, _ := list.NewOptions(&model.Task{}, 10, "", nil)
	tasks, _, _, err := taskStore.ListTasks(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.RunResourceType, ID: task.RunUUID}}, opts)
	assert.NoError(t, err)
	var found *model.Task
	for _, tsk := range tasks {
		if tsk.UUID == task.UUID {
			found = tsk
			break
		}
	}
	if assert.NotNil(t, found) {
		assert.Equal(t, 1, len(found.InputArtifactsHydrated))
		assert.Equal(t, 1, len(found.OutputArtifactsHydrated))
	}
}

func TestHydrateArtifactsForTasks_ClearsExistingSlicesAndOrdersByKey(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	task, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-art-order",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData{},
	})
	assert.NoError(t, err)

	artifactStore := NewArtifactStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil), taskStore.dbDialect)
	artifactA, err := artifactStore.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      0,
		URI:       strPTR("s3://bucket/a"),
		Name:      "artifact-a",
	})
	assert.NoError(t, err)
	artifactStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID3, nil)
	artifactB, err := artifactStore.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      0,
		URI:       strPTR("s3://bucket/b"),
		Name:      "artifact-b",
	})
	assert.NoError(t, err)

	artifactTaskStore := NewArtifactTaskStore(db, util.NewFakeUUIDGeneratorOrFatal("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbb1", nil), taskStore.dbDialect)
	_, err = artifactTaskStore.CreateArtifactTask(&model.ArtifactTask{
		ArtifactID:  artifactB.UUID,
		TaskID:      task.UUID,
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		RunUUID:     task.RunUUID,
		ArtifactKey: "z-key",
	})
	assert.NoError(t, err)
	artifactTaskStore.uuid = util.NewFakeUUIDGeneratorOrFatal("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbb2", nil)
	_, err = artifactTaskStore.CreateArtifactTask(&model.ArtifactTask{
		ArtifactID:  artifactA.UUID,
		TaskID:      task.UUID,
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		RunUUID:     task.RunUUID,
		ArtifactKey: "a-key",
	})
	assert.NoError(t, err)

	unhydratedTasks, err := taskStore.GetTasksByIDs([]string{task.UUID})
	assert.NoError(t, err)
	hydratedTask := unhydratedTasks[task.UUID]
	if assert.NotNil(t, hydratedTask) {
		hydratedTask.OutputArtifactsHydrated = []model.TaskArtifactHydrated{{
			Key: "stale",
		}}

		err = hydrateArtifactsForTasks(db, []*model.Task{hydratedTask}, taskStore.dbDialect)
		assert.NoError(t, err)
		if assert.Equal(t, 2, len(hydratedTask.OutputArtifactsHydrated)) {
			assert.Equal(t, "a-key", hydratedTask.OutputArtifactsHydrated[0].Key)
			assert.Equal(t, "z-key", hydratedTask.OutputArtifactsHydrated[1].Key)
		}

		err = hydrateArtifactsForTasks(db, []*model.Task{hydratedTask}, taskStore.dbDialect)
		assert.NoError(t, err)
		if assert.Equal(t, 2, len(hydratedTask.OutputArtifactsHydrated)) {
			assert.Equal(t, "a-key", hydratedTask.OutputArtifactsHydrated[0].Key)
			assert.Equal(t, "z-key", hydratedTask.OutputArtifactsHydrated[1].Key)
		}
	}
}

func TestGetTasksByIDs_CaseSensitivityAndNOCASE(t *testing.T) {
	// 1. Standard SQLite: case-sensitive matching by default
	dbStandard, taskStoreStandard, _ := initializeTaskStore()
	defer dbStandard.Close()

	task, err := taskStoreStandard.CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "run-1",
		Name:      "test-task",
		State:     1,
	})
	require.NoError(t, err)

	// Exact match succeeds
	exactBatch, err := taskStoreStandard.GetTasksByIDs([]string{task.UUID})
	require.NoError(t, err)
	assert.Equal(t, 1, len(exactBatch))

	// Mixed-case ID fails on exact-matching database
	upperID := strings.ToUpper(task.UUID)
	upperBatch, err := taskStoreStandard.GetTasksByIDs([]string{upperID})
	require.NoError(t, err)
	assert.Empty(t, upperBatch, "expected no match for mixed-case ID on case-sensitive database")

	// Trailing whitespace fails on exact-matching database
	spaceBatch, err := taskStoreStandard.GetTasksByIDs([]string{task.UUID + "   "})
	require.NoError(t, err)
	assert.Empty(t, spaceBatch, "expected no match for trailing-space ID on exact-matching database")

	// 2. Case-insensitive database: SQLite table defined with COLLATE NOCASE
	dbNocase, testDialect := NewFakeDBOrFatal()
	defer dbNocase.Close()
	var schema string
	err = dbNocase.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='tasks'").Scan(&schema)
	require.NoError(t, err)
	_, err = dbNocase.Exec("DROP TABLE tasks")
	require.NoError(t, err)
	schemaNocase := schema
	for _, target := range []string{"`UUID` varchar(191)", "\"UUID\" varchar(191)", "UUID varchar(191)", "`UUID` text", "\"UUID\" text", "UUID text"} {
		if strings.Contains(schemaNocase, target) {
			schemaNocase = strings.Replace(schemaNocase, target, target+" COLLATE NOCASE", 1)
			break
		}
	}
	_, err = dbNocase.Exec(schemaNocase)
	require.NoError(t, err)

	runStoreNocase := NewRunStore(dbNocase, util.NewFakeTimeForEpoch(), testDialect)
	_, err = runStoreNocase.CreateRun(&model.Run{
		UUID:         "run-1",
		K8SName:      "run1",
		DisplayName:  "run1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
	})
	require.NoError(t, err)

	taskStoreNocase := NewTaskStore(dbNocase, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), testDialect)
	taskNocase, err := taskStoreNocase.CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "run-1",
		Name:      "test-task-nocase",
		State:     1,
	})
	require.NoError(t, err)

	// On case-insensitive database, mixed-case ID matches
	upperNocaseID := strings.ToUpper(taskNocase.UUID)
	nocaseBatch, err := taskStoreNocase.GetTasksByIDs([]string{upperNocaseID})
	require.NoError(t, err)
	assert.NotEmpty(t, nocaseBatch, "expected mixed-case ID to match on case-insensitive database")
	assert.NotNil(t, nocaseBatch[upperNocaseID])
	assert.Equal(t, taskNocase.UUID, nocaseBatch[upperNocaseID].UUID)

	// 3. Mixed-column table: UUID is case-sensitive (BINARY), but Name uses COLLATE NOCASE.
	// UUID comparison is governed by UUID column collation, unaffected by NOCASE on Name.
	dbMixed, testDialectMixed := NewFakeDBOrFatal()
	defer dbMixed.Close()
	var mixedSchema string
	err = dbMixed.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='tasks'").Scan(&mixedSchema)
	require.NoError(t, err)
	_, err = dbMixed.Exec("DROP TABLE tasks")
	require.NoError(t, err)
	for _, target := range []string{"`Name` varchar(128)", "\"Name\" varchar(128)", "Name varchar(128)"} {
		if strings.Contains(mixedSchema, target) {
			mixedSchema = strings.Replace(mixedSchema, target, target+" COLLATE NOCASE", 1)
			break
		}
	}
	_, err = dbMixed.Exec(mixedSchema)
	require.NoError(t, err)

	runStoreMixed := NewRunStore(dbMixed, util.NewFakeTimeForEpoch(), testDialectMixed)
	_, err = runStoreMixed.CreateRun(&model.Run{
		UUID:         "run-1",
		K8SName:      "run1",
		DisplayName:  "run1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
	})
	require.NoError(t, err)

	taskStoreMixed := NewTaskStore(dbMixed, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), testDialectMixed)
	taskMixed, err := taskStoreMixed.CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "run-1",
		Name:      "test-task-mixed",
		State:     1,
	})
	require.NoError(t, err)

	upperMixedID := strings.ToUpper(taskMixed.UUID)
	mixedBatch, err := taskStoreMixed.GetTasksByIDs([]string{taskMixed.UUID, upperMixedID})
	require.NoError(t, err)
	assert.Equal(t, 1, len(mixedBatch))
	assert.NotNil(t, mixedBatch[taskMixed.UUID])
	assert.Nil(t, mixedBatch[upperMixedID], "expected nonexistent uppercase ID not to resolve when only Name has NOCASE")

	// 4. Multiline SQLite column definition with COLLATE NOCASE.
	dbMultiline, testDialectMultiline := NewFakeDBOrFatal()
	defer dbMultiline.Close()
	var multilineSchema string
	err = dbMultiline.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='tasks'").Scan(&multilineSchema)
	require.NoError(t, err)
	_, err = dbMultiline.Exec("DROP TABLE tasks")
	require.NoError(t, err)
	for _, target := range []string{"`UUID` varchar(191)", "\"UUID\" varchar(191)", "UUID varchar(191)", "`UUID` text", "\"UUID\" text", "UUID text"} {
		if strings.Contains(multilineSchema, target) {
			multilineSchema = strings.Replace(multilineSchema, target, target+"\n\t\tCOLLATE NOCASE", 1)
			break
		}
	}
	_, err = dbMultiline.Exec(multilineSchema)
	require.NoError(t, err)

	runStoreMultiline := NewRunStore(dbMultiline, util.NewFakeTimeForEpoch(), testDialectMultiline)
	_, err = runStoreMultiline.CreateRun(&model.Run{
		UUID:         "run-1",
		K8SName:      "run1",
		DisplayName:  "run1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
	})
	require.NoError(t, err)

	taskStoreMultiline := NewTaskStore(dbMultiline, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), testDialectMultiline)
	taskMultiline, err := taskStoreMultiline.CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "run-1",
		Name:      "test-task-multiline",
		State:     1,
	})
	require.NoError(t, err)

	upperMultilineID := strings.ToUpper(taskMultiline.UUID)
	multilineBatch, err := taskStoreMultiline.GetTasksByIDs([]string{upperMultilineID})
	require.NoError(t, err)
	assert.NotEmpty(t, multilineBatch, "expected mixed-case ID to match on multiline NOCASE column definition")
	assert.NotNil(t, multilineBatch[upperMultilineID])
	assert.Equal(t, taskMultiline.UUID, multilineBatch[upperMultilineID].UUID)

	// 5. Quoted SQLite column definition with COLLATE "NOCASE".
	dbQuoted, testDialectQuoted := NewFakeDBOrFatal()
	defer dbQuoted.Close()
	var quotedSchema string
	err = dbQuoted.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='tasks'").Scan(&quotedSchema)
	require.NoError(t, err)
	_, err = dbQuoted.Exec("DROP TABLE tasks")
	require.NoError(t, err)
	for _, target := range []string{"`UUID` varchar(191)", "\"UUID\" varchar(191)", "UUID varchar(191)", "`UUID` text", "\"UUID\" text", "UUID text"} {
		if strings.Contains(quotedSchema, target) {
			quotedSchema = strings.Replace(quotedSchema, target, target+" COLLATE \"NOCASE\"", 1)
			break
		}
	}
	_, err = dbQuoted.Exec(quotedSchema)
	require.NoError(t, err)

	runStoreQuoted := NewRunStore(dbQuoted, util.NewFakeTimeForEpoch(), testDialectQuoted)
	_, err = runStoreQuoted.CreateRun(&model.Run{
		UUID:         "run-1",
		K8SName:      "run1",
		DisplayName:  "run1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
	})
	require.NoError(t, err)

	taskStoreQuoted := NewTaskStore(dbQuoted, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), testDialectQuoted)
	taskQuoted, err := taskStoreQuoted.CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "run-1",
		Name:      "test-task-quoted",
		State:     1,
	})
	require.NoError(t, err)

	upperQuotedID := strings.ToUpper(taskQuoted.UUID)
	quotedBatch, err := taskStoreQuoted.GetTasksByIDs([]string{upperQuotedID})
	require.NoError(t, err)
	assert.NotEmpty(t, quotedBatch, "expected mixed-case ID to match on quoted NOCASE column definition")
	assert.NotNil(t, quotedBatch[upperQuotedID])
	assert.Equal(t, taskQuoted.UUID, quotedBatch[upperQuotedID].UUID)

	// 6. Collation comparison semantics (e.g. SQLite COLLATE RTRIM):
	// When table column has COLLATE RTRIM, trailing whitespace in request ID matches the stored UUID.
	// Both single-row lookup and batch lookup must succeed and return the map keyed by the requested spelling.
	dbRtrim, testDialectRtrim := NewFakeDBOrFatal()
	defer dbRtrim.Close()
	var rtrimSchema string
	err = dbRtrim.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='tasks'").Scan(&rtrimSchema)
	require.NoError(t, err)
	_, err = dbRtrim.Exec("DROP TABLE tasks")
	require.NoError(t, err)
	for _, target := range []string{"`UUID` varchar(191)", "\"UUID\" varchar(191)", "UUID varchar(191)", "`UUID` text", "\"UUID\" text", "UUID text"} {
		if strings.Contains(rtrimSchema, target) {
			rtrimSchema = strings.Replace(rtrimSchema, target, target+" COLLATE RTRIM", 1)
			break
		}
	}
	_, err = dbRtrim.Exec(rtrimSchema)
	require.NoError(t, err)

	runStoreRtrim := NewRunStore(dbRtrim, util.NewFakeTimeForEpoch(), testDialectRtrim)
	_, err = runStoreRtrim.CreateRun(&model.Run{
		UUID:         "run-1",
		K8SName:      "run1",
		DisplayName:  "run1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
	})
	require.NoError(t, err)

	taskStoreRtrim := NewTaskStore(dbRtrim, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), testDialectRtrim)
	taskRtrim, err := taskStoreRtrim.CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "run-1",
		Name:      "test-task-rtrim",
		State:     1,
	})
	require.NoError(t, err)

	// Single lookup with trailing spaces matches under RTRIM
	var singleUUID string
	err = dbRtrim.QueryRow("SELECT UUID FROM tasks WHERE UUID = ?", taskRtrim.UUID+"   ").Scan(&singleUUID)
	require.NoError(t, err)
	assert.Equal(t, taskRtrim.UUID, singleUUID)

	// Batch lookup with trailing spaces matches under RTRIM and keys result by requested spelling
	rtrimReqID := taskRtrim.UUID + "   "
	rtrimBatch, err := taskStoreRtrim.GetTasksByIDs([]string{rtrimReqID})
	require.NoError(t, err)
	assert.NotEmpty(t, rtrimBatch, "expected trailing-space ID to match under COLLATE RTRIM")
	assert.NotNil(t, rtrimBatch[rtrimReqID])
	assert.Equal(t, taskRtrim.UUID, rtrimBatch[rtrimReqID].UUID)
}

func TestGetTasksByIDs_MoreThan500IDs(t *testing.T) {
	dbRtrim, testDialectRtrim := NewFakeDBOrFatal()
	defer dbRtrim.Close()
	var rtrimSchema string
	err := dbRtrim.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='tasks'").Scan(&rtrimSchema)
	require.NoError(t, err)
	_, err = dbRtrim.Exec("DROP TABLE tasks")
	require.NoError(t, err)
	for _, target := range []string{"`UUID` varchar(191)", "\"UUID\" varchar(191)", "UUID varchar(191)", "`UUID` text", "\"UUID\" text", "UUID text"} {
		if strings.Contains(rtrimSchema, target) {
			rtrimSchema = strings.Replace(rtrimSchema, target, target+" COLLATE RTRIM", 1)
			break
		}
	}
	_, err = dbRtrim.Exec(rtrimSchema)
	require.NoError(t, err)

	runStoreRtrim := NewRunStore(dbRtrim, util.NewFakeTimeForEpoch(), testDialectRtrim)
	_, err = runStoreRtrim.CreateRun(&model.Run{
		UUID:         "run-1",
		K8SName:      "run1",
		DisplayName:  "run1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
	})
	require.NoError(t, err)

	taskStoreRtrim := NewTaskStore(dbRtrim, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), testDialectRtrim)
	taskRtrim, err := taskStoreRtrim.CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "run-1",
		Name:      "test-task-rtrim-501",
		State:     1,
	})
	require.NoError(t, err)

	// Construct at least 501 distinct IDs: 500 non-existent IDs, followed by the requested spelling past the 500th ID.
	// On SQLite, compound SELECT without batching fails at 501 terms with "too many terms in compound SELECT".
	requestedSpelling := taskRtrim.UUID + "   "
	ids := make([]string, 505)
	for i := 0; i < 500; i++ {
		ids[i] = fmt.Sprintf("non-existent-task-%d", i)
	}
	ids[500] = requestedSpelling
	for i := 501; i < 505; i++ {
		ids[i] = fmt.Sprintf("non-existent-task-%d", i)
	}

	batch, err := taskStoreRtrim.GetTasksByIDs(ids)
	require.NoError(t, err)
	assert.Equal(t, 1, len(batch))
	assert.NotNil(t, batch[requestedSpelling])
	assert.Equal(t, taskRtrim.UUID, batch[requestedSpelling].UUID)
}

func TestGetTaskCountsForRuns(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	_, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-1",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData{},
	})
	assert.NoError(t, err)
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil)
	_, err = taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p2", "uid2", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-2",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData{},
	})
	assert.NoError(t, err)
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID3, nil)
	_, err = taskStore.CreateTask(&model.Task{
		Namespace:        "ns2",
		RunUUID:          "run-2",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p3", "uid3", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-3",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData{},
	})
	assert.NoError(t, err)

	counts, err := taskStore.GetTaskCountsForRuns([]string{"run-1", "run-2", "run-3", "run-1"})
	assert.NoError(t, err)
	assert.Equal(t, 2, counts["run-1"])
	assert.Equal(t, 1, counts["run-2"])
	assert.Equal(t, 0, counts["run-3"])
}

func int64PTR(i int64) *int64 { return &i }

func TestMergeParameters_EmptySlices(t *testing.T) {
	// Test merging nil slices - returns empty slice (semantically equivalent to nil)
	result, err := mergeParameters(nil, nil)
	assert.NoError(t, err)
	assert.Equal(t, 0, len(result))

	// Test merging empty slices
	result, err = mergeParameters(model.JSONSlice{}, model.JSONSlice{})
	assert.NoError(t, err)
	assert.Equal(t, 0, len(result))

	// Test merging nil with non-empty
	val1, _ := structpb.NewValue("value1")
	param1 := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val1,
		ParameterKey: "param1",
		Type:         apiv2.IOType_COMPONENT_INPUT,
	}
	params1, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{param1})
	assert.NoError(t, err)

	result, err = mergeParameters(nil, params1)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(result))

	result, err = mergeParameters(params1, nil)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(result))
}

func TestMergeParameters_NoOverlap(t *testing.T) {
	// Create two parameters with different keys
	val1, _ := structpb.NewValue("value1")
	param1 := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val1,
		ParameterKey: "param1",
		Type:         apiv2.IOType_COMPONENT_INPUT,
	}

	val2, _ := structpb.NewValue("value2")
	param2 := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val2,
		ParameterKey: "param2",
		Type:         apiv2.IOType_OUTPUT,
	}

	oldParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{param1})
	assert.NoError(t, err)
	newParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{param2})
	assert.NoError(t, err)

	result, err := mergeParameters(oldParams, newParams)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(result))

	// Convert back to verify both parameters are present
	typeFunc := func() *apiv2.PipelineTask_InputOutputs_IOParameter {
		return &apiv2.PipelineTask_InputOutputs_IOParameter{}
	}
	resultProtos, err := model.JSONSliceToProtoSlice(result, typeFunc)
	assert.NoError(t, err)

	keys := make(map[string]bool)
	for _, p := range resultProtos {
		keys[p.ParameterKey] = true
	}
	assert.True(t, keys["param1"])
	assert.True(t, keys["param2"])
}

func TestMergeParameters_WithProducer_NoIteration(t *testing.T) {
	// Create parameters with producer but no iteration
	val1, _ := structpb.NewValue("value-from-task1")
	param1 := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val1,
		ParameterKey: "output-param",
		Type:         apiv2.IOType_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName: "task1",
		},
	}

	val2, _ := structpb.NewValue("value-from-task2")
	param2 := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val2,
		ParameterKey: "output-param",
		Type:         apiv2.IOType_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName: "task2",
		},
	}

	oldParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{param1})
	assert.NoError(t, err)
	newParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{param2})
	assert.NoError(t, err)

	result, err := mergeParameters(oldParams, newParams)
	assert.NoError(t, err)
	// Different task names create different keys, so we should have 2 parameters
	assert.Equal(t, 2, len(result))

	typeFunc := func() *apiv2.PipelineTask_InputOutputs_IOParameter {
		return &apiv2.PipelineTask_InputOutputs_IOParameter{}
	}
	resultProtos, err := model.JSONSliceToProtoSlice(result, typeFunc)
	assert.NoError(t, err)

	taskNames := make(map[string]bool)
	for _, p := range resultProtos {
		taskNames[p.Producer.TaskName] = true
	}
	assert.True(t, taskNames["task1"])
	assert.True(t, taskNames["task2"])
}

func TestMergeParameters_WithProducer_WithIteration(t *testing.T) {
	// Create parameters with producer including iteration
	val1, _ := structpb.NewValue("value-iteration-0")
	param1 := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val1,
		ParameterKey: "loop-output",
		Type:         apiv2.IOType_ITERATOR_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName:  "loop-task",
			Iteration: int64PTR(0),
		},
	}

	val2, _ := structpb.NewValue("value-iteration-1")
	param2 := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val2,
		ParameterKey: "loop-output",
		Type:         apiv2.IOType_ITERATOR_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName:  "loop-task",
			Iteration: int64PTR(1),
		},
	}

	oldParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{param1})
	assert.NoError(t, err)
	newParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{param2})
	assert.NoError(t, err)

	result, err := mergeParameters(oldParams, newParams)
	assert.NoError(t, err)
	// Different iterations create different keys, so we should have 2 parameters
	assert.Equal(t, 2, len(result))

	typeFunc := func() *apiv2.PipelineTask_InputOutputs_IOParameter {
		return &apiv2.PipelineTask_InputOutputs_IOParameter{}
	}
	resultProtos, err := model.JSONSliceToProtoSlice(result, typeFunc)
	assert.NoError(t, err)

	iterations := make(map[int64]bool)
	for _, p := range resultProtos {
		if p.Producer != nil && p.Producer.Iteration != nil {
			iterations[*p.Producer.Iteration] = true
		}
	}
	assert.True(t, iterations[0])
	assert.True(t, iterations[1])
}

func TestMergeParameters_RaceConditionScenario(t *testing.T) {
	// Simulate a race condition where two driver tasks from different iterations
	// within a loop try to update parameters simultaneously

	// Initial state - task already has some parameters
	valExisting, _ := structpb.NewValue("existing-param")
	existingParam := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        valExisting,
		ParameterKey: "common-param",
		Type:         apiv2.IOType_COMPONENT_INPUT,
	}

	// Update from iteration 0
	valIter0, _ := structpb.NewValue("output-from-iter-0")
	iter0Param := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        valIter0,
		ParameterKey: "loop-output",
		Type:         apiv2.IOType_ITERATOR_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName:  "loop-task",
			Iteration: int64PTR(0),
		},
	}

	// Update from iteration 1 (happening concurrently)
	valIter1, _ := structpb.NewValue("output-from-iter-1")
	iter1Param := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        valIter1,
		ParameterKey: "loop-output",
		Type:         apiv2.IOType_ITERATOR_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName:  "loop-task",
			Iteration: int64PTR(1),
		},
	}

	existingParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{existingParam})
	assert.NoError(t, err)

	// First update: merge existing with iteration 0
	iter0Update, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{iter0Param})
	assert.NoError(t, err)

	result1, err := mergeParameters(existingParams, iter0Update)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(result1))

	// Second update: merge result1 with iteration 1
	iter1Update, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{iter1Param})
	assert.NoError(t, err)

	result2, err := mergeParameters(result1, iter1Update)
	assert.NoError(t, err)
	// Should have 3 parameters: existing + iter0 + iter1
	assert.Equal(t, 3, len(result2))

	// Verify all three parameters are present
	typeFunc := func() *apiv2.PipelineTask_InputOutputs_IOParameter {
		return &apiv2.PipelineTask_InputOutputs_IOParameter{}
	}
	resultProtos, err := model.JSONSliceToProtoSlice(result2, typeFunc)
	assert.NoError(t, err)

	hasExisting := false
	hasIter0 := false
	hasIter1 := false

	for _, p := range resultProtos {
		if p.ParameterKey == "common-param" && p.Producer == nil {
			hasExisting = true
		}
		if p.Producer != nil && p.Producer.Iteration != nil {
			if *p.Producer.Iteration == 0 {
				hasIter0 = true
			}
			if *p.Producer.Iteration == 1 {
				hasIter1 = true
			}
		}
	}

	assert.True(t, hasExisting, "Should preserve existing parameter")
	assert.True(t, hasIter0, "Should preserve iteration 0 parameter")
	assert.True(t, hasIter1, "Should preserve iteration 1 parameter")
}

func TestMergeParameters_OrdinaryOutputLaterWins(t *testing.T) {
	val1, err := structpb.NewValue("value1")
	require.NoError(t, err)
	val2, err := structpb.NewValue("value2")
	require.NoError(t, err)

	oldParam := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val1,
		ParameterKey: "result",
		Type:         apiv2.IOType_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName: "task1",
		},
	}
	newParam := &apiv2.PipelineTask_InputOutputs_IOParameter{
		Value:        val2,
		ParameterKey: "result",
		Type:         apiv2.IOType_OUTPUT,
		Producer: &apiv2.IOProducer{
			TaskName: "task1",
		},
	}

	oldParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{oldParam})
	require.NoError(t, err)
	newParams, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{newParam})
	require.NoError(t, err)

	result, err := mergeParameters(oldParams, newParams)
	require.NoError(t, err)
	require.Equal(t, 1, len(result), "ordinary output updates must replace earlier values")

	typeFunc := func() *apiv2.PipelineTask_InputOutputs_IOParameter {
		return &apiv2.PipelineTask_InputOutputs_IOParameter{}
	}
	resultProtos, err := model.JSONSliceToProtoSlice(result, typeFunc)
	require.NoError(t, err)
	require.Len(t, resultProtos, 1)
	assert.Equal(t, "value2", resultProtos[0].GetValue().GetStringValue())
}

// TestCreateTask_AutoPopulatesStateHistory verifies that state_history is automatically
// populated when creating a task with a state (mirrors Run behavior).
func TestCreateTask_AutoPopulatesStateHistory(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	pods := createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR))
	task := &model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             pods,
		Fingerprint:      "fp-1",
		Name:             "taskA",
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		StateHistory:     model.JSONSlice{}, // Empty state history
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        model.JSONData(map[string]interface{}{"k": "v"}),
	}

	created, err := taskStore.CreateTask(task)
	assert.NoError(t, err)

	// Verify state_history was auto-populated with initial state
	assert.NotNil(t, created.StateHistory)
	assert.Equal(t, 1, len(created.StateHistory), "Should have exactly 1 state history entry")

	// Fetch task from DB to verify persistence
	fetched, err := taskStore.GetTask(created.UUID)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(fetched.StateHistory), "Fetched task should have 1 state history entry")

	// Convert and verify state
	typeFunc := func() *apiv2.PipelineTask_TaskStatus {
		return &apiv2.PipelineTask_TaskStatus{}
	}
	histProtos, err := model.JSONSliceToProtoSlice(fetched.StateHistory, typeFunc)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(histProtos))
	assert.Equal(t, apiv2.PipelineTask_RUNNING, histProtos[0].GetState())
	assert.NotNil(t, histProtos[0].GetUpdateTime())
	assert.Greater(t, histProtos[0].GetUpdateTime().GetSeconds(), int64(0))
}

// TestUpdateTask_AutoPopulatesStateHistory verifies that state transitions
// are automatically tracked in state_history when updating a task.
func TestUpdateTask_AutoPopulatesStateHistory(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	// Create initial task in RUNNING state
	pods := createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR))
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	created, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             pods,
		Fingerprint:      "fp-0",
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)
	assert.Equal(t, 1, len(created.StateHistory), "Should have 1 entry after creation")

	// Update to SUCCEEDED state
	update := &model.Task{
		UUID:  created.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
	}
	updated, err := taskStore.UpdateTask(update)
	assert.NoError(t, err)

	// Should now have 2 entries: RUNNING and SUCCEEDED
	assert.Equal(t, 2, len(updated.StateHistory), "Should have 2 state history entries after state change")

	// Verify states in order
	typeFunc := func() *apiv2.PipelineTask_TaskStatus {
		return &apiv2.PipelineTask_TaskStatus{}
	}
	histProtos, err := model.JSONSliceToProtoSlice(updated.StateHistory, typeFunc)
	assert.NoError(t, err)
	assert.Equal(t, apiv2.PipelineTask_RUNNING, histProtos[0].GetState())
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, histProtos[1].GetState())
	assert.Greater(t, histProtos[1].GetUpdateTime().GetSeconds(), histProtos[0].GetUpdateTime().GetSeconds(),
		"Second state timestamp should be after first")
}

// TestUpdateTask_StateHistory_MultipleTransitions verifies that multiple
// state transitions are all captured in history.
func TestUpdateTask_StateHistory_MultipleTransitions(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	pods := createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR))
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	created, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             pods,
		Fingerprint:      "fp-0",
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		Type:             0,
		TypeAttrs:        map[string]interface{}{},
	})
	assert.NoError(t, err)

	// Transition: RUNNING → SUCCEEDED
	update1 := &model.Task{
		UUID:  created.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
	}
	updated1, err := taskStore.UpdateTask(update1)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(updated1.StateHistory))

	// Transition: SUCCEEDED → FAILED (hypothetical retry scenario)
	update2 := &model.Task{
		UUID:  created.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_FAILED),
	}
	updated2, err := taskStore.UpdateTask(update2)
	assert.NoError(t, err)
	assert.Equal(t, 3, len(updated2.StateHistory))

	// Verify all states are preserved
	typeFunc := func() *apiv2.PipelineTask_TaskStatus {
		return &apiv2.PipelineTask_TaskStatus{}
	}
	histProtos, err := model.JSONSliceToProtoSlice(updated2.StateHistory, typeFunc)
	assert.NoError(t, err)
	assert.Equal(t, apiv2.PipelineTask_RUNNING, histProtos[0].GetState())
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, histProtos[1].GetState())
	assert.Equal(t, apiv2.PipelineTask_FAILED, histProtos[2].GetState())
}

// Test helper function getLastTaskState
func TestGetLastTaskState(t *testing.T) {
	// Empty history
	assert.Equal(t, model.TaskStatus(0), getLastTaskState(model.JSONSlice{}))
	assert.Equal(t, model.TaskStatus(0), getLastTaskState(nil))

	// Valid history with one entry
	status1 := &apiv2.PipelineTask_TaskStatus{
		UpdateTime: &timestamppb.Timestamp{Seconds: 100},
		State:      apiv2.PipelineTask_RUNNING,
	}
	history1, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskStatus{status1})
	assert.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), getLastTaskState(history1))

	// Valid history with multiple entries
	status2 := &apiv2.PipelineTask_TaskStatus{
		UpdateTime: &timestamppb.Timestamp{Seconds: 200},
		State:      apiv2.PipelineTask_SUCCEEDED,
	}
	history2, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskStatus{status1, status2})
	assert.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), getLastTaskState(history2))
}

func TestListTasks_SortByStartTimeAndRunIdPaginates(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()

	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	_, err = expStore.CreateExperiment(&model.Experiment{Name: "e1", Namespace: "ns1"})
	require.NoError(t, err)
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	taskStore := NewTaskStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), testDialect)

	// Both sorted columns, the creation time and the UUID are each in a different
	// order, so a sort that silently fell back to another field would be visible.
	tasks := []struct {
		name, taskID, runID string
		startedInSec        int64
	}{
		{"task-b", testUUID1, "ts-run-b", 20},
		{"task-c", testUUID2, "ts-run-c", 30},
		{"task-a", testUUID3, "ts-run-a", 10},
	}
	for i, task := range tasks {
		_, err := runStore.CreateRun(&model.Run{
			UUID:         task.runID,
			ExperimentId: defaultFakeExpId,
			K8SName:      task.runID,
			DisplayName:  task.runID,
			StorageState: model.StorageStateAvailable,
			Namespace:    "ns1",
			RunDetails: model.RunDetails{
				CreatedAtInSec: int64(i + 1),
				Conditions:     "Succeeded",
				State:          model.RuntimeStateSucceeded,
			},
		})
		require.NoError(t, err)

		taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(task.taskID, nil)
		_, err = taskStore.CreateTask(&model.Task{
			Namespace:        "ns1",
			RunUUID:          task.runID,
			Name:             task.name,
			Pods:             createTaskPodsAsJSONSlice(createTaskPod(task.name, task.name, apiv2.PipelineTask_EXECUTOR)),
			CreatedAtInSec:   int64(i + 1),
			StartedInSec:     task.startedInSec,
			Fingerprint:      task.name,
			State:            1,
			StateHistory:     model.JSONSlice{},
			InputParameters:  model.JSONSlice{},
			OutputParameters: model.JSONSlice{},
			TypeAttrs:        model.JSONData{},
		})
		require.NoError(t, err)
	}

	for _, sortBy := range []string{"start_time", "run_id"} {
		t.Run(sortBy, func(t *testing.T) {
			opts, err := list.NewOptions(&model.Task{}, 2, sortBy, nil)
			require.NoError(t, err)

			firstPage, totalSize, nextPageToken, err := taskStore.ListTasks(&model.FilterContext{}, opts)
			require.NoError(t, err)
			assert.Equal(t, 3, totalSize)
			require.Len(t, firstPage, 2)
			require.NotEmpty(t, nextPageToken, "a third task remains, so a page token must be issued")

			opts, err = list.NewOptionsFromToken(nextPageToken, 2)
			require.NoError(t, err)
			secondPage, _, _, err := taskStore.ListTasks(&model.FilterContext{}, opts)
			require.NoError(t, err)
			require.Len(t, secondPage, 1)

			var got []string
			for _, task := range append(firstPage, secondPage...) {
				got = append(got, task.Name)
			}
			assert.Equal(t, []string{"task-a", "task-b", "task-c"}, got)
		})
	}
}

var runningOnPod1 = TaskAttemptGuard{State: model.TaskStatus(apiv2.PipelineTask_RUNNING), ExecutorPod: "p1"}

func createRunningTaskForStateTest(t *testing.T, taskStore *TaskStore) *model.Task {
	t.Helper()
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	created, err := taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-1",
		Pods:             createTaskPodsAsJSONSlice(createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR)),
		Fingerprint:      "fp-state",
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		TypeAttrs:        map[string]interface{}{},
	})
	require.NoError(t, err)
	return created
}

func TestUpdateTaskIfAttempt_AppliesWhenStateMatches(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	created := createRunningTaskForStateTest(t, taskStore)

	metadata, err := model.ProtoMessageToJSONData(&apiv2.PipelineTask_StatusMetadata{Message: "main: OOMKilled (exit code 137)"})
	require.NoError(t, err)
	updated, applied, err := taskStore.UpdateTaskIfAttempt(runningOnPod1, &model.Task{
		UUID:           created.UUID,
		State:          model.TaskStatus(apiv2.PipelineTask_FAILED),
		FinishedInSec:  42,
		StatusMetadata: metadata,
	})
	require.NoError(t, err)
	assert.True(t, applied)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), updated.State)
	assert.Equal(t, int64(42), updated.FinishedInSec)
	assert.Equal(t, 2, len(updated.StateHistory), "RUNNING then FAILED")

	statusMetadata, err := model.JSONDataToProtoMessage(updated.StatusMetadata, func() *apiv2.PipelineTask_StatusMetadata {
		return &apiv2.PipelineTask_StatusMetadata{}
	})
	require.NoError(t, err)
	assert.Equal(t, "main: OOMKilled (exit code 137)", statusMetadata.GetMessage())
}

func TestUpdateTaskIfAttempt_DoesNotOverwriteALaterState(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	created := createRunningTaskForStateTest(t, taskStore)

	// The launcher reports success before the reconciler acts on older workflow evidence.
	_, err := taskStore.UpdateTask(&model.Task{
		UUID:          created.UUID,
		State:         model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		FinishedInSec: 10,
	})
	require.NoError(t, err)

	updated, applied, err := taskStore.UpdateTaskIfAttempt(runningOnPod1, &model.Task{
		UUID:          created.UUID,
		State:         model.TaskStatus(apiv2.PipelineTask_FAILED),
		FinishedInSec: 42,
	})
	require.NoError(t, err)
	assert.False(t, applied)
	assert.Nil(t, updated)

	stored, err := taskStore.GetTask(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), stored.State)
	assert.Equal(t, int64(10), stored.FinishedInSec)
	assert.Equal(t, 2, len(stored.StateHistory), "no FAILED entry was added")
}

func TestUpdateTaskIfAttempt_MissingTaskIsAnError(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	_, applied, err := taskStore.UpdateTaskIfAttempt(runningOnPod1, &model.Task{
		UUID:  testUUID2,
		State: model.TaskStatus(apiv2.PipelineTask_FAILED),
	})
	assert.Error(t, err)
	assert.False(t, applied)
}

func TestUpdateTaskIfAttempt_SkipsWhenRetryResetClearedThePods(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	created := createRunningTaskForStateTest(t, taskStore)

	// A retry reset clears the pods of the failed attempt and puts the task back to RUNNING.
	require.NoError(t, taskStore.ResetTasksForRetry("run-1", 0, []string{created.UUID}))

	updated, applied, err := taskStore.UpdateTaskIfAttempt(runningOnPod1, &model.Task{
		UUID:          created.UUID,
		State:         model.TaskStatus(apiv2.PipelineTask_FAILED),
		FinishedInSec: 42,
	})
	require.NoError(t, err)
	assert.False(t, applied)
	assert.Nil(t, updated)

	stored, err := taskStore.GetTask(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), stored.State)
	assert.Zero(t, stored.FinishedInSec)
}

func TestUpdateTaskIfAttempt_SkipsWhenANewerExecutorPodIsRecorded(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	created := createRunningTaskForStateTest(t, taskStore)

	// The next attempt recorded its own executor pod after the evidence for p1 was read.
	_, err := taskStore.UpdateTask(&model.Task{
		UUID: created.UUID,
		Pods: createTaskPodsAsJSONSlice(
			createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR),
			createTaskPod("p2", "uid2", apiv2.PipelineTask_EXECUTOR),
		),
	})
	require.NoError(t, err)

	_, applied, err := taskStore.UpdateTaskIfAttempt(runningOnPod1, &model.Task{
		UUID:  created.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_FAILED),
	})
	require.NoError(t, err)
	assert.False(t, applied)

	_, applied, err = taskStore.UpdateTaskIfAttempt(
		TaskAttemptGuard{State: model.TaskStatus(apiv2.PipelineTask_RUNNING), ExecutorPod: "p2"},
		&model.Task{UUID: created.UUID, State: model.TaskStatus(apiv2.PipelineTask_FAILED)},
	)
	require.NoError(t, err)
	assert.True(t, applied, "the latest executor pod is the one the guard may fail")
}

func TestUpdateTaskIfAttempt_IgnoresDriverPodsWhenMatchingTheExecutor(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	created := createRunningTaskForStateTest(t, taskStore)

	_, err := taskStore.UpdateTask(&model.Task{
		UUID: created.UUID,
		Pods: createTaskPodsAsJSONSlice(
			createTaskPod("p1", "uid1", apiv2.PipelineTask_EXECUTOR),
			createTaskPod("d1", "uid-d", apiv2.PipelineTask_DRIVER),
		),
	})
	require.NoError(t, err)

	_, applied, err := taskStore.UpdateTaskIfAttempt(runningOnPod1, &model.Task{
		UUID:  created.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_FAILED),
	})
	require.NoError(t, err)
	assert.True(t, applied)
}

func TestUpdateTaskIfAttempt_RequiresAnExecutorPod(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	created := createRunningTaskForStateTest(t, taskStore)

	_, applied, err := taskStore.UpdateTaskIfAttempt(
		TaskAttemptGuard{State: model.TaskStatus(apiv2.PipelineTask_RUNNING)},
		&model.Task{UUID: created.UUID, State: model.TaskStatus(apiv2.PipelineTask_FAILED)},
	)
	assert.Error(t, err)
	assert.False(t, applied)
}

func storedRetrySnapshots(t *testing.T, store *TaskStore, taskID string) []taskLogSnapshot {
	t.Helper()
	q := store.dbDialect.QuoteIdentifier
	query, args, err := store.dbDialect.QueryBuilder().Select(q("Snapshot")).From(q("task_log_history")).Where(sq.Eq{q("TaskID"): taskID}).OrderBy(q("BeforeRetryGeneration")).ToSql()
	require.NoError(t, err)
	rows, err := store.db.Query(query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var snapshots []taskLogSnapshot
	for rows.Next() {
		var encoded []byte
		require.NoError(t, rows.Scan(&encoded))
		var snapshot taskLogSnapshot
		require.NoError(t, json.Unmarshal(encoded, &snapshot))
		snapshots = append(snapshots, snapshot)
	}
	require.NoError(t, rows.Err())
	return snapshots
}

func TestGetRetryTaskIDs(t *testing.T) {
	db, store, _ := initializeTaskStore()
	defer db.Close()
	store.uuid = util.NewUUIDGenerator()
	var want []string
	for _, tc := range []struct {
		run   string
		state apiv2.PipelineTask_TaskState
		reset bool
	}{
		{"run-1", apiv2.PipelineTask_RUNTIME_STATE_UNSPECIFIED, true},
		{"run-1", apiv2.PipelineTask_FAILED, true},
		{"run-1", apiv2.PipelineTask_RUNNING, true},
		{"run-1", apiv2.PipelineTask_SUCCEEDED, false},
		{"run-1", apiv2.PipelineTask_CACHED, false},
		{"run-1", apiv2.PipelineTask_SKIPPED, false},
		{"run-2", apiv2.PipelineTask_FAILED, false},
	} {
		task, err := store.CreateTask(&model.Task{
			Namespace: "ns1", RunUUID: tc.run, Name: tc.state.String(), State: model.TaskStatus(tc.state),
		})
		require.NoError(t, err)
		if tc.reset {
			want = append(want, task.UUID)
		}
	}
	got, err := store.GetRetryTaskIDs(context.Background(), "run-1")
	require.NoError(t, err)
	require.ElementsMatch(t, want, got)
}

func TestRetryLogHistoryLifecycle(t *testing.T) {
	db, store, _ := initializeTaskStore()
	defer db.Close()
	task, err := store.CreateTask(&model.Task{Namespace: "ns1", RunUUID: "run-1", Name: "retry", ScopePath: "root.retry", State: model.TaskStatus(apiv2.PipelineTask_FAILED), StatusMetadata: model.JSONData{"futureField": true, "customProperties": map[string]any{"driver_logs_uri": "s3://logs/driver"}}, Pods: createTaskPodsAsJSONSlice(createTaskPod("pod-1", "uid-1", apiv2.PipelineTask_EXECUTOR))})
	require.NoError(t, err)
	// Include both log artifacts and ordinary output artifacts: only logs survive
	// in history, and neither remains a current-attempt output.
	artifacts := NewArtifactStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil), store.dbDialect)
	uri := "s3://logs/attempt-1/executor-logs-0"
	artifact, err := artifacts.CreateArtifact(&model.Artifact{Namespace: "ns1", Name: "logs", URI: &uri})
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO artifact_tasks (UUID, ArtifactID, TaskID, Type, RunUUID, ArtifactKey) VALUES (?, ?, ?, ?, ?, ?)", "log-link", artifact.UUID, task.UUID, int32(apiv2.IOType_OUTPUT), "run-1", "executor-logs")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO artifact_tasks (UUID, ArtifactID, TaskID, Type, RunUUID, ArtifactKey) VALUES (?, ?, ?, ?, ?, ?)", "data-link", artifact.UUID, task.UUID, int32(apiv2.IOType_OUTPUT), "run-1", "model")
	require.NoError(t, err)
	require.NoError(t, store.ResetTasksForRetry("run-1", 0, []string{task.UUID}))
	got, err := store.GetTask(task.UUID)
	require.NoError(t, err)
	snapshots := storedRetrySnapshots(t, store, task.UUID)
	require.Len(t, snapshots, 1)
	history := snapshots[0]
	require.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), history.State)
	require.Equal(t, "uid-1", history.Pods[0].(map[string]any)["uid"])
	require.Equal(t, "s3://logs/driver", history.DriverLogsURI)
	require.Len(t, history.LogArtifacts, 1)
	require.Equal(t, &uri, history.LogArtifacts[0].URI)
	require.Equal(t, artifact.UUID, history.LogArtifacts[0].ArtifactID)
	require.Empty(t, got.OutputArtifactsHydrated)
	// Repeated delivery cannot snapshot or erase data already written by the new attempt.
	_, err = db.Exec("UPDATE tasks SET pods = ? WHERE UUID = ?", `[{"name":"pod-2","uid":"uid-2"}]`, task.UUID)
	require.NoError(t, err)
	require.NoError(t, store.ResetTasksForRetry("run-1", 0, []string{task.UUID}))
	require.Len(t, storedRetrySnapshots(t, store, task.UUID), 1)
	got, err = store.GetTask(task.UUID)
	require.NoError(t, err)
	require.NotEmpty(t, got.Pods)
	// A later generation appends history. An older claimant may not reset it.
	_, err = db.Exec("UPDATE run_details SET RetryGeneration = 1 WHERE UUID = ?", "run-1")
	require.NoError(t, err)
	require.Error(t, store.ResetTasksForRetry("run-1", 0, []string{task.UUID}))
	require.NoError(t, store.ResetTasksForRetry("run-1", 1, []string{task.UUID}))
	snapshots = storedRetrySnapshots(t, store, task.UUID)
	require.Len(t, snapshots, 2)
	require.Equal(t, "uid-2", snapshots[1].Pods[0].(map[string]any)["uid"])
	// A new claim after reset but before workflow resume has no new references.
	_, err = db.Exec("UPDATE run_details SET RetryGeneration = 2 WHERE UUID = ?", "run-1")
	require.NoError(t, err)
	require.NoError(t, store.ResetTasksForRetry("run-1", 2, []string{task.UUID}))
	require.Len(t, storedRetrySnapshots(t, store, task.UUID), 3)
	require.NoError(t, store.ResetTasksForRetry("run-1", 2, []string{task.UUID}))
	// The retry attempt registers its executor pod before it may report a terminal state.
	_, err = store.UpdateTask(&model.Task{UUID: task.UUID, State: model.TaskStatus(apiv2.PipelineTask_RUNNING), Pods: createTaskPodsAsJSONSlice(createTaskPod("pod-3", "uid-3", apiv2.PipelineTask_EXECUTOR))})
	require.NoError(t, err)
	// Completing the retried task retains old logs separately from fresh output.
	output, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{{ParameterKey: "result", Type: apiv2.IOType_OUTPUT, Value: structpb.NewStringValue("fresh")}})
	require.NoError(t, err)
	_, err = store.UpdateTask(&model.Task{UUID: task.UUID, State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), OutputParameters: output, Pods: createTaskPodsAsJSONSlice(createTaskPod("pod-3", "uid-3", apiv2.PipelineTask_EXECUTOR))})
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO artifact_tasks (UUID, ArtifactID, TaskID, Type, RunUUID, ArtifactKey) VALUES (?, ?, ?, ?, ?, ?)", "new-output-link", artifact.UUID, task.UUID, int32(apiv2.IOType_OUTPUT), "run-1", "new-model")
	require.NoError(t, err)
	got, err = store.GetTask(task.UUID)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), got.State)
	require.Len(t, storedRetrySnapshots(t, store, task.UUID), 3)
	require.Len(t, got.OutputArtifactsHydrated, 1)
	require.Equal(t, "new-model", got.OutputArtifactsHydrated[0].Key)
	require.NotEmpty(t, got.OutputParameters)
	// Cross-run resets are refused without exposing or mutating another run.
	require.Error(t, store.ResetTasksForRetry("run-2", 0, []string{task.UUID}))
	require.NoError(t, store.DeleteTasksForRun(nil, "run-1"))
	var count int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM task_log_history").Scan(&count))
	require.Zero(t, count)
	// Retention records are references; deleting them never deletes object-store data.
	_, err = artifacts.GetArtifact(artifact.UUID)
	require.NoError(t, err)
}

func TestRetryLogHistoryResetRollsBackAtomically(t *testing.T) {
	db, store, _ := initializeTaskStore()
	defer db.Close()
	task, err := store.CreateTask(&model.Task{Namespace: "ns1", RunUUID: "run-1", Name: "retry", ScopePath: "root.retry", State: model.TaskStatus(apiv2.PipelineTask_FAILED), Pods: createTaskPodsAsJSONSlice(createTaskPod("old-pod", "old-uid", apiv2.PipelineTask_EXECUTOR))})
	require.NoError(t, err)
	// Fail after snapshot insertion and artifact unlinking, at the state reset.
	_, err = db.Exec("CREATE TRIGGER fail_reset BEFORE UPDATE ON tasks BEGIN SELECT RAISE(ABORT, 'injected reset failure'); END")
	require.NoError(t, err)
	require.Error(t, store.ResetTasksForRetry("run-1", 0, []string{task.UUID}))
	got, err := store.GetTask(task.UUID)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), got.State)
	require.Empty(t, storedRetrySnapshots(t, store, task.UUID))
	_, err = db.Exec("DROP TRIGGER fail_reset")
	require.NoError(t, err)
	require.NoError(t, store.ResetTasksForRetry("run-1", 0, []string{task.UUID}))
	require.Len(t, storedRetrySnapshots(t, store, task.UUID), 1)
}

// Uses the same disposable database configuration as the recurring-run tests so
// retry history exercises real MySQL and PostgreSQL transactions in backend CI.
// pgx cannot issue the hydration query on the snapshot connection while a
// previous count result is still open. An empty page bypasses hydration.
func TestTaskListHydrationPostgreSQL(t *testing.T) {
	dbs, d := recurringIntegrationDatabases(t, "pgx")
	clock := util.NewFakeTimeForEpoch()
	runs := NewRunStore(dbs[0], clock, d)
	run, err := runs.CreateRun(&model.Run{UUID: "listing-run", Namespace: "test", DisplayName: "listing", RunDetails: model.RunDetails{State: model.RuntimeStateFailed}})
	require.NoError(t, err)
	store := NewTaskStore(dbs[0], clock, util.NewUUIDGenerator(), d)
	parent, err := store.CreateTask(&model.Task{Namespace: "test", RunUUID: run.UUID, Name: "parent", TypeAttrs: model.JSONData{}})
	require.NoError(t, err)
	child, err := store.CreateTask(&model.Task{Namespace: "test", RunUUID: run.UUID, Name: "child", ParentTaskUUID: &parent.UUID, TypeAttrs: model.JSONData{}})
	require.NoError(t, err)
	opts, err := list.NewOptions(&model.Task{}, 10, "", nil)
	require.NoError(t, err)
	t.Run("run tasks", func(t *testing.T) {
		tasks, total, _, err := store.ListTasks(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.RunResourceType, ID: run.UUID}}, opts)
		require.NoError(t, err)
		require.Equal(t, 2, total)
		require.Len(t, tasks, 2)
	})
	t.Run("child tasks", func(t *testing.T) {
		tasks, total, _, err := store.ListChildTasksByParentAndRun(parent.UUID, run.UUID, opts)
		require.NoError(t, err)
		require.Equal(t, 1, total)
		require.Len(t, tasks, 1)
		require.Equal(t, child.UUID, tasks[0].UUID)
	})
}

func TestRetryLogHistoryProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			db := dbs[0]
			q := d.QuoteIdentifier
			qb := d.QueryBuilder()
			clock := util.NewFakeTimeForEpoch()
			runs := NewRunStore(db, clock, d)
			store := NewTaskStore(db, clock, util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil), d)
			_, err := runs.CreateRun(&model.Run{UUID: "retry-run", Namespace: "test", DisplayName: "retry", RunDetails: model.RunDetails{State: model.RuntimeStateFailed}})
			require.NoError(t, err)
			task, err := store.CreateTask(&model.Task{Namespace: "test", RunUUID: "retry-run", Name: "retry", ScopePath: "root.retry", State: model.TaskStatus(apiv2.PipelineTask_FAILED), Pods: createTaskPodsAsJSONSlice(createTaskPod("old", "uid-old", apiv2.PipelineTask_EXECUTOR))})
			require.NoError(t, err)
			ids, err := store.GetRetryTaskIDs(context.Background(), "retry-run")
			require.NoError(t, err)
			require.Equal(t, []string{task.UUID}, ids)
			artifacts := NewArtifactStore(db, clock, util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil), d)
			uri := "s3://test/immutable/executor-logs-0"
			artifact, err := artifacts.CreateArtifact(&model.Artifact{Namespace: "test", Name: "logs", URI: &uri})
			require.NoError(t, err)
			links := NewArtifactTaskStore(db, util.NewFakeUUIDGeneratorOrFatal(testUUID3, nil), d)
			_, err = links.CreateArtifactTask(&model.ArtifactTask{ArtifactID: artifact.UUID, TaskID: task.UUID, RunUUID: "retry-run", Type: model.IOType(apiv2.IOType_OUTPUT), ArtifactKey: "executor-logs"})
			require.NoError(t, err)
			// Inject a failure after snapshot/link changes to prove the entire boundary rolls back.
			if driver == "mysql" {
				_, err = db.Exec("CREATE TRIGGER reject_retry BEFORE UPDATE ON tasks FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'injected retry failure'")
			} else {
				_, err = db.Exec("CREATE FUNCTION reject_retry() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected retry failure'; END $$")
				require.NoError(t, err)
				_, err = db.Exec("CREATE TRIGGER reject_retry BEFORE UPDATE ON tasks FOR EACH ROW EXECUTE FUNCTION reject_retry()")
			}
			require.NoError(t, err)
			require.Error(t, store.ResetTasksForRetry("retry-run", 0, []string{task.UUID}))
			got, err := store.GetTask(task.UUID)
			require.NoError(t, err)
			require.Empty(t, storedRetrySnapshots(t, store, task.UUID))
			require.Len(t, got.OutputArtifactsHydrated, 1)
			require.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), got.State)
			if driver == "mysql" {
				_, err = db.Exec("DROP TRIGGER reject_retry")
			} else {
				_, err = db.Exec("DROP TRIGGER reject_retry ON tasks")
			}
			require.NoError(t, err)
			// Read the task while failed, commit a retry on the writer, then
			// hydrate the references using the same read snapshot as GetTask.
			read, err := beginTaskReadSnapshot(dbs[1])
			require.NoError(t, err)
			defer read.Rollback()
			statement, args, err := qb.Select(store.taskProjection("")...).From(q("tasks")).Where(sq.Eq{q("UUID"): task.UUID}).ToSql()
			require.NoError(t, err)
			prior, err := scanTaskRowWithProvenance(read.QueryRow(statement, args...))
			require.NoError(t, err)
			require.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), prior.State)
			require.NoError(t, store.ResetTasksForRetry("retry-run", 0, []string{task.UUID}))
			require.NoError(t, store.ResetTasksForRetry("retry-run", 0, []string{task.UUID}))
			require.NoError(t, hydrateArtifactsForTasks(read, []*model.Task{prior}, d))
			require.Len(t, prior.OutputArtifactsHydrated, 1)
			require.NoError(t, read.Commit())
			got, err = store.GetTask(task.UUID)
			require.NoError(t, err)
			snapshots := storedRetrySnapshots(t, store, task.UUID)
			require.Len(t, snapshots, 1)
			require.Len(t, snapshots[0].LogArtifacts, 1)
			require.Empty(t, got.OutputArtifactsHydrated)
			// Two concurrently delivered resets commit exactly one history row.
			statement, args, err = qb.Update(q("run_details")).Set(q("RetryGeneration"), 1).Where(sq.Eq{q("UUID"): "retry-run"}).ToSql()
			require.NoError(t, err)
			_, err = db.Exec(statement, args...)
			require.NoError(t, err)
			statement, args, err = qb.Update(q("tasks")).Set(q("pods"), `[{"name":"new","uid":"uid-new"}]`).Where(sq.Eq{q("UUID"): task.UUID}).ToSql()
			require.NoError(t, err)
			_, err = db.Exec(statement, args...)
			require.NoError(t, err)
			errs := recurringConcurrent(2, func(i int) error {
				other := NewTaskStore(dbs[i], clock, nil, d)
				return other.ResetTasksForRetry("retry-run", 1, []string{task.UUID})
			})
			for _, err := range errs {
				require.NoError(t, err)
			}
			require.Error(t, store.ResetTasksForRetry("retry-run", 0, []string{task.UUID}))
			require.Len(t, storedRetrySnapshots(t, store, task.UUID), 2)
			require.NoError(t, store.DeleteTasksForRun(nil, "retry-run"))
			var count int
			require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM task_log_history").Scan(&count))
			require.Zero(t, count)
		})
	}
}

func TestRetryLogHistoryIsolatedFromCurrentReads(t *testing.T) {
	db, store, runs := initializeTaskStore()
	defer db.Close()
	task, err := store.CreateTask(&model.Task{Namespace: "ns1", RunUUID: "run-1", Name: "retry", ScopePath: "root.retry", Fingerprint: "retry-key", State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED)})
	require.NoError(t, err)
	for _, snapshot := range []string{`{"beforeRetryGeneration":"1","futureField":true}`, `{invalid`} {
		_, err = db.Exec("INSERT OR REPLACE INTO task_log_history (TaskID, BeforeRetryGeneration, RunUUID, Snapshot) VALUES (?, ?, ?, ?)", task.UUID, 1, task.RunUUID, snapshot)
		require.NoError(t, err)
		_, err = store.GetTask(task.UUID)
		assert.NoError(t, err)
		_, err = runs.GetRun(task.RunUUID, true)
		assert.NoError(t, err)
	}
	// Even a cache hit needs only current artifacts, including on old schemas.
	_, err = db.Exec("DROP TABLE task_log_history")
	require.NoError(t, err)
	hit, err := store.FindLatestCachedTask(task.Namespace, "retry-key")
	require.NoError(t, err)
	require.NotNil(t, hit)
	require.Equal(t, task.UUID, hit.UUID)
}

func TestUpdateTaskWithRetryFence_StaleGenerationRejected(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	_, err := db.Exec("UPDATE run_details SET RetryGeneration = 2 WHERE UUID = 'run-1'")
	require.NoError(t, err)

	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "fence-task-1",
		Fingerprint: "fp-fence-1",
		State:       model.TaskStatus(apiv2.PipelineTask_RUNNING),
	})
	require.NoError(t, err)

	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
	}, 1)
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())

	updated, err := taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
	}, 2)
	require.NoError(t, err)
	assert.NotNil(t, updated)
}

func TestUpdateTaskWithRetryFence_RetiredPodUIDRejected(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "pod-gen0",
		Uid:  "uid-retired-123",
		Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)

	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "retire-task-1",
		Fingerprint: "fp-retire-1",
		State:       model.TaskStatus(apiv2.PipelineTask_FAILED),
		Pods:        pods,
	})
	require.NoError(t, err)

	err = taskStore.ResetTasksForRetry("run-1", 0, []string{task.UUID})
	require.NoError(t, err)

	incomingPods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "pod-gen0",
		Uid:  "uid-retired-123",
		Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)

	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		Pods:  incomingPods,
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
	}, -1)
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())
	assert.Contains(t, userErr.Error(), "retired pod")
}

func TestUpdateTaskWithRetryFence_IntraAttemptTerminalProtection(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "terminal-task-1",
		Fingerprint: "fp-term-1",
		State:       model.TaskStatus(apiv2.PipelineTask_FAILED),
	})
	require.NoError(t, err)

	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
	}, -1)
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())

	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
	}, -1)
	require.Error(t, err)
	userErr, ok = err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())
}

func TestUpdateTaskWithRetryFence_RetryGapProtection(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "pod-1",
		Uid:  "uid-1",
		Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)

	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "gap-task-1",
		Fingerprint: "fp-gap-1",
		Type:        model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:       model.TaskStatus(apiv2.PipelineTask_FAILED),
		Pods:        pods,
	})
	require.NoError(t, err)

	err = taskStore.ResetTasksForRetry("run-1", 0, []string{task.UUID})
	require.NoError(t, err)

	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:          task.UUID,
		State:         model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		FinishedInSec: 100,
	}, -1)
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())
	assert.Contains(t, userErr.Error(), "waiting for retry pod to register")

	// Establishing the new attempt in RUNNING state with active pod succeeds and clears the gap.
	activePods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "pod-2",
		Uid:  "uid-2",
		Type: apiv2.PipelineTask_DRIVER,
	}})
	require.NoError(t, err)
	registered, err := taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Pods:  activePods,
	}, -1)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), registered.State)

	// Subsequent terminal update (e.g. CACHED or SUCCEEDED) carrying the active pod identity is now accepted.
	cached, err := taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:          task.UUID,
		State:         model.TaskStatus(apiv2.PipelineTask_CACHED),
		FinishedInSec: 100,
		Pods:          activePods,
	}, -1)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_CACHED), cached.State)
}

func TestUpdateTaskWithRetryFence_ConcurrentRetryRace(t *testing.T) {
	db, taskStore, runStore := initializeTaskStore()
	defer db.Close()

	_, err := db.Exec("UPDATE run_details SET State = 'Failed', Conditions = 'Failed', FinishedAtInSec = 10 WHERE UUID = 'run-1'")
	require.NoError(t, err)

	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "race-task-1",
		Fingerprint: "fp-race-1",
		State:       model.TaskStatus(apiv2.PipelineTask_RUNNING),
	})
	require.NoError(t, err)

	_, _, _, claimGen, err := runStore.ClaimRunForRetry("run-1", false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), claimGen)

	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
	}, 0)
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())

	// Inspect final persisted task and run state
	persistedTask, err := taskStore.GetTask(task.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), persistedTask.State)
	assert.Equal(t, int64(0), persistedTask.FinishedInSec)
	assert.Empty(t, persistedTask.Pods)
	assert.NotEmpty(t, persistedTask.StateHistory)

	run, err := runStore.GetRun("run-1", false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), run.RetryGeneration)
}

func TestUpdateTaskWithRetryFence_AutomaticExecutorRetry_RecoversFromFailedToSucceeded(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	driverPod := createTaskPod("task-driver", "driver-uid-1", apiv2.PipelineTask_DRIVER)
	exec1Pod := createTaskPod("task-exec-1", "exec-uid-1", apiv2.PipelineTask_EXECUTOR)
	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "retry-task",
		Fingerprint: "fp-retry-1",
		State:       model.TaskStatus(apiv2.PipelineTask_FAILED),
		Pods:        createTaskPodsAsJSONSlice(driverPod, exec1Pod),
	})
	require.NoError(t, err)

	// Attempt 2 executor pod succeeds under the same run RetryGeneration (automatic task retry)
	exec2Pod := createTaskPod("task-exec-2", "exec-uid-2", apiv2.PipelineTask_EXECUTOR)
	updated, err := taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		Pods:  createTaskPodsAsJSONSlice(driverPod, exec1Pod, exec2Pod),
	}, -1)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), updated.State)
	assert.Len(t, updated.Pods, 3)
}

func TestUpdateTaskWithRetryFence_DelayedCallbackFromOlderExecutorAttempt_Rejected(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	driverPod := createTaskPod("task-driver", "driver-uid-1", apiv2.PipelineTask_DRIVER)
	exec1Pod := createTaskPod("task-exec-1", "exec-uid-1", apiv2.PipelineTask_EXECUTOR)
	exec2Pod := createTaskPod("task-exec-2", "exec-uid-2", apiv2.PipelineTask_EXECUTOR)

	// Task has already progressed to attempt 2
	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "retry-task",
		Fingerprint: "fp-retry-2",
		State:       model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Pods:        createTaskPodsAsJSONSlice(driverPod, exec1Pod, exec2Pod),
	})
	require.NoError(t, err)

	// Delayed callback arriving from attempt 1 (only carries attempt 1 executor)
	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_FAILED),
		Pods:  createTaskPodsAsJSONSlice(driverPod, exec1Pod),
	}, -1)
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())
}

func TestUpdateTaskWithRetryFence_SameAttempt_CannotOverwriteFailedWithSucceeded(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	driverPod := createTaskPod("task-driver", "driver-uid-1", apiv2.PipelineTask_DRIVER)
	exec1Pod := createTaskPod("task-exec-1", "exec-uid-1", apiv2.PipelineTask_EXECUTOR)
	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "failed-task",
		Fingerprint: "fp-failed-1",
		State:       model.TaskStatus(apiv2.PipelineTask_FAILED),
		Pods:        createTaskPodsAsJSONSlice(driverPod, exec1Pod),
	})
	require.NoError(t, err)

	// Attempting to overwrite FAILED with SUCCEEDED without advancing executor attempt
	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		Pods:  createTaskPodsAsJSONSlice(driverPod, exec1Pod),
	}, -1)
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())

	// Attempting to regress FAILED to RUNNING within same attempt
	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Pods:  createTaskPodsAsJSONSlice(driverPod, exec1Pod),
	}, -1)
	require.Error(t, err)
	userErr, ok = err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())
}

func TestUpdateTaskWithRetryFence_StructuralParentRecovery_AfterChildRetrySuccess(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	// 1. Create parent DAG task that initially failed
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	parentDag, err := taskStore.CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "run-1",
		Name:      "parent-dag",
		State:     model.TaskStatus(apiv2.PipelineTask_FAILED),
		Type:      model.TaskType(apiv2.PipelineTask_DAG),
		Pods:      model.JSONSlice{},
	})
	require.NoError(t, err)

	// 2. Create child task associated with parentDag (succeeded after retry)
	driverPod := createTaskPod("child-driver", "driver-uid-1", apiv2.PipelineTask_DRIVER)
	exec1Pod := createTaskPod("child-exec-1", "exec-uid-1", apiv2.PipelineTask_EXECUTOR)
	exec2Pod := createTaskPod("child-exec-2", "exec-uid-2", apiv2.PipelineTask_EXECUTOR)
	parentUUID := parentDag.UUID
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil)
	childTask, err := taskStore.CreateTask(&model.Task{
		Namespace:      "ns1",
		RunUUID:        "run-1",
		Name:           "child-task",
		ParentTaskUUID: &parentUUID,
		State:          model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		Type:           model.TaskType(apiv2.PipelineTask_RUNTIME),
		Pods:           createTaskPodsAsJSONSlice(driverPod, exec1Pod, exec2Pod),
	})
	require.NoError(t, err)
	_ = childTask

	// 3. Ordinary callback (expectedRetryGeneration = -1) recovers parent DAG from FAILED to SUCCEEDED
	updatedParent, err := taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  parentDag.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
	}, -1)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), updatedParent.State)
}

func TestUpdateTaskWithRetryFence_StructuralParentRecovery_RejectedWhileChildStillFailed(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	// 1. Create parent DAG task that is FAILED
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID1, nil)
	parentDag, err := taskStore.CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   "run-1",
		Name:      "parent-dag",
		State:     model.TaskStatus(apiv2.PipelineTask_FAILED),
		Type:      model.TaskType(apiv2.PipelineTask_DAG),
		Pods:      model.JSONSlice{},
	})
	require.NoError(t, err)

	// 2. Create child task associated with parentDag that is still FAILED
	driverPod := createTaskPod("child-driver", "driver-uid-1", apiv2.PipelineTask_DRIVER)
	exec1Pod := createTaskPod("child-exec-1", "exec-uid-1", apiv2.PipelineTask_EXECUTOR)
	parentUUID := parentDag.UUID
	taskStore.uuid = util.NewFakeUUIDGeneratorOrFatal(testUUID2, nil)
	_, err = taskStore.CreateTask(&model.Task{
		Namespace:      "ns1",
		RunUUID:        "run-1",
		Name:           "child-task",
		ParentTaskUUID: &parentUUID,
		State:          model.TaskStatus(apiv2.PipelineTask_FAILED),
		Type:           model.TaskType(apiv2.PipelineTask_RUNTIME),
		Pods:           createTaskPodsAsJSONSlice(driverPod, exec1Pod),
	})
	require.NoError(t, err)

	// 3. Attempting to update parent DAG to SUCCEEDED while a child is still FAILED must be rejected
	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  parentDag.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
	}, -1)
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())
}

// A reconciler that decided from a snapshot must not overwrite a state another writer stored
// in between, such as the launcher reporting SUCCEEDED.
func TestUpdateTaskWithRetryFenceIfState_SkipsWhenStateChanged(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	created := createRunningTaskForStateTest(t, taskStore)

	_, err := taskStore.UpdateTask(&model.Task{
		UUID:          created.UUID,
		State:         model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		FinishedInSec: 10,
	})
	require.NoError(t, err)

	_, applied, err := taskStore.UpdateTaskWithRetryFenceIfState(&model.Task{
		UUID:          created.UUID,
		State:         model.TaskStatus(apiv2.PipelineTask_FAILED),
		FinishedInSec: 11,
	}, -1, model.TaskStatus(apiv2.PipelineTask_RUNNING))
	require.NoError(t, err)
	assert.False(t, applied)

	stored, err := taskStore.GetTask(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), stored.State)
}

func TestUpdateTaskWithRetryFenceIfState_AppliesWhenStateMatches(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()
	created := createRunningTaskForStateTest(t, taskStore)

	updated, applied, err := taskStore.UpdateTaskWithRetryFenceIfState(&model.Task{
		UUID:          created.UUID,
		State:         model.TaskStatus(apiv2.PipelineTask_FAILED),
		FinishedInSec: 11,
	}, -1, model.TaskStatus(apiv2.PipelineTask_RUNNING))
	require.NoError(t, err)
	assert.True(t, applied)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), updated.State)
}

// On a retried task, an update without pods is normally rejected as unverified. A guard that
// names the current executor pod is verified under the row lock, so its update must apply.
func TestUpdateTaskIfAttempt_GuardVerifiesRetriedAttemptWithoutPods(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "retried-task",
		Fingerprint: "fp-retried",
		State:       model.TaskStatus(apiv2.PipelineTask_FAILED),
		Pods:        createTaskPodsAsJSONSlice(createTaskPod("pod-gen0", "uid-gen0", apiv2.PipelineTask_EXECUTOR)),
	})
	require.NoError(t, err)
	require.NoError(t, taskStore.ResetTasksForRetry("run-1", 0, []string{task.UUID}))

	_, err = taskStore.UpdateTask(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Pods:  createTaskPodsAsJSONSlice(createTaskPod("pod-gen1", "uid-gen1", apiv2.PipelineTask_EXECUTOR)),
	})
	require.NoError(t, err)

	updated, applied, err := taskStore.UpdateTaskIfAttempt(
		TaskAttemptGuard{State: model.TaskStatus(apiv2.PipelineTask_RUNNING), ExecutorPod: "pod-gen1"},
		&model.Task{
			UUID:          task.UUID,
			State:         model.TaskStatus(apiv2.PipelineTask_FAILED),
			FinishedInSec: 50,
		},
	)
	require.NoError(t, err)
	assert.True(t, applied)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), updated.State)

	// Without the guard the same pod-less terminal update is still rejected.
	_, err = taskStore.UpdateTask(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Pods:  createTaskPodsAsJSONSlice(createTaskPod("pod-gen2", "uid-gen2", apiv2.PipelineTask_EXECUTOR)),
	})
	require.NoError(t, err)
	_, err = taskStore.UpdateTask(&model.Task{
		UUID:          task.UUID,
		State:         model.TaskStatus(apiv2.PipelineTask_FAILED),
		FinishedInSec: 60,
	})
	require.Error(t, err)
}

// A driver pod retried by Argo (for example after an eviction) registers a new driver on a
// driver-only row. The new driver takes over the row, and a late write from the old driver is
// then rejected.
func TestUpdateTaskWithRetryFence_RetriedDriverPodTakesOverDriverOnlyRow(t *testing.T) {
	db, taskStore, _ := initializeTaskStore()
	defer db.Close()

	driver1 := createTaskPod("task-driver-1", "driver-uid-1", apiv2.PipelineTask_DRIVER)
	driver2 := createTaskPod("task-driver-2", "driver-uid-2", apiv2.PipelineTask_DRIVER)
	task, err := taskStore.CreateTask(&model.Task{
		Namespace:   "ns1",
		RunUUID:     "run-1",
		Name:        "driver-retry",
		Fingerprint: "fp-driver-retry",
		State:       model.TaskStatus(apiv2.PipelineTask_FAILED),
		Pods:        createTaskPodsAsJSONSlice(driver1),
	})
	require.NoError(t, err)

	updated, err := taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Pods:  createTaskPodsAsJSONSlice(driver1, driver2),
	}, -1)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), updated.State)

	_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
		UUID:  task.UUID,
		State: model.TaskStatus(apiv2.PipelineTask_FAILED),
		Pods:  createTaskPodsAsJSONSlice(driver1),
	}, -1)
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, userErr.ExternalStatusCode())
}

// The launcher of an automatic retry first registers its executor pod, then reports the result.
// Registered as RUNNING, the new attempt can complete. Registered with its pod only, the row
// stays FAILED and the later SUCCEEDED looks like the failed attempt changing its result.
func TestUpdateTaskWithRetryFence_AutomaticRetryRegistrationThenCompletion(t *testing.T) {
	driverPod := createTaskPod("task-driver", "driver-uid-1", apiv2.PipelineTask_DRIVER)
	exec1Pod := createTaskPod("task-exec-1", "exec-uid-1", apiv2.PipelineTask_EXECUTOR)
	exec2Pod := createTaskPod("task-exec-2", "exec-uid-2", apiv2.PipelineTask_EXECUTOR)

	for _, tc := range []struct {
		name              string
		registrationState apiv2.PipelineTask_TaskState
		wantCompletionErr bool
	}{
		{"registered as RUNNING", apiv2.PipelineTask_RUNNING, false},
		{"registered with pods only", apiv2.PipelineTask_RUNTIME_STATE_UNSPECIFIED, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, taskStore, _ := initializeTaskStore()
			defer db.Close()
			task, err := taskStore.CreateTask(&model.Task{
				Namespace:   "ns1",
				RunUUID:     "run-1",
				Name:        "retry-task",
				Fingerprint: "fp-retry-registration",
				State:       model.TaskStatus(apiv2.PipelineTask_FAILED),
				Pods:        createTaskPodsAsJSONSlice(driverPod, exec1Pod),
			})
			require.NoError(t, err)

			pods := createTaskPodsAsJSONSlice(driverPod, exec1Pod, exec2Pod)
			_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
				UUID: task.UUID, State: model.TaskStatus(tc.registrationState), Pods: pods,
			}, -1)
			require.NoError(t, err)

			_, err = taskStore.UpdateTaskWithRetryFence(&model.Task{
				UUID: task.UUID, State: model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), Pods: pods, FinishedInSec: 10,
			}, -1)
			if tc.wantCompletionErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			got, err := taskStore.GetTask(task.UUID)
			require.NoError(t, err)
			assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), got.State)
		})
	}
}
