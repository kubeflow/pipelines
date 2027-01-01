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
	"context"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func lifecycleTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	return db
}

func TestMigrationLegacyRunLifecycle(t *testing.T) {
	db := lifecycleTestDB(t)
	require.NoError(t, db.Exec("CREATE TABLE experiments (UUID TEXT, Namespace TEXT)").Error)
	require.NoError(t, db.Exec(`CREATE TABLE run_details (
		UUID TEXT, Namespace TEXT, ExperimentUUID TEXT, State TEXT, Conditions TEXT, FinishedAtInSec INTEGER)`).Error)

	cases := []struct {
		name              string
		state, conditions any
		finished          any
		wantState         model.RuntimeState
		wantError         string
	}{
		{name: "NULL state with succeeded conditions", conditions: "Succeeded", finished: 123, wantState: model.RuntimeStateSucceeded},
		{name: "empty state with done conditions", state: "", conditions: "Done", finished: 123, wantState: model.RuntimeStateSucceeded},
		{name: "error conditions", state: "", conditions: "Error", finished: 123, wantState: model.RuntimeStateFailed},
		{name: "disabled conditions", conditions: "Disabled", finished: 123, wantState: model.RuntimeStateCanceled},
		{name: "terminal state wins", state: "FAILED", conditions: "Running", finished: 123, wantState: model.RuntimeStateFailed},
		{name: "active state wins", state: "RUNNING", conditions: "Succeeded", finished: 123, wantError: "not terminal"},
		{name: "populated unknown state wins", state: "UNKNOWN", conditions: "Succeeded", finished: 123, wantError: "not terminal"},
		{name: "null finish", conditions: "Succeeded", wantError: "no persisted finish time"},
		{name: "zero finish", conditions: "Succeeded", finished: 0, wantError: "no persisted finish time"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, db.Exec("DELETE FROM run_details").Error)
			require.NoError(t, db.Exec("INSERT INTO run_details VALUES ('run', 'ns', '', ?, ?, ?)", tc.state, tc.conditions, tc.finished).Error)
			runs, terminal, err := loadRuns(context.Background(), db)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "ns", runs["run"])
			require.Equal(t, string(tc.wantState), string(terminal["run"].state))
			require.EqualValues(t, 123, terminal["run"].finishedAt)

			if tc.wantState == model.RuntimeStateCanceled {
				return
			}
			root := &pb.Execution{
				Id: proto.Int64(1), Type: proto.String("system.DAGExecution"),
				Name: proto.String("run/run"), LastKnownState: pb.Execution_RUNNING.Enum(),
			}
			snapshot := lifecycleSnapshot(root)
			plan := buildPlan(snapshot, runs, resolveExecutionOwnership(snapshot, runs), nil, terminal, true)
			require.Len(t, plan.Tasks, 1)
			require.Equal(t, tc.wantState.ToString(), apiv2.PipelineTask_TaskState(plan.Tasks[0].State).String())
			require.EqualValues(t, 123, plan.Tasks[0].FinishedInSec)
		})
	}
}

func TestMigrationNullableLegacyTaskTimes(t *testing.T) {
	db := lifecycleTestDB(t)
	require.NoError(t, db.Exec(`CREATE TABLE tasks (
		UUID TEXT, MLMDExecutionID TEXT, RunUUID TEXT, Namespace TEXT, PodName TEXT, State TEXT, StateHistory TEXT,
		CreatedTimestamp INTEGER, StartedTimestamp INTEGER, FinishedTimestamp INTEGER, Fingerprint TEXT,
		Name TEXT, ParentTaskUUID TEXT, PipelineName TEXT, MLMDInputs TEXT, MLMDOutputs TEXT, ChildrenPods TEXT, Payload TEXT)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO tasks (UUID, MLMDExecutionID, RunUUID, Namespace, PodName, CreatedTimestamp,
		StartedTimestamp, FinishedTimestamp, Fingerprint, PipelineName)
		VALUES ('first','1','run','ns','first-pod',101,NULL,110,'',''),
		       ('second','2','run','ns','second-pod',201,205,NULL,'','')`).Error)

	rows, skipped, err := loadLegacyTasks(context.Background(), db, "tasks")
	require.NoError(t, err)
	require.Empty(t, skipped)
	for _, want := range []struct{ id, created, started, finished int64 }{{1, 101, 0, 110}, {2, 201, 205, 0}} {
		require.Len(t, rows[want.id], 1)
		source := rows[want.id][0]
		execution := lifecycleContainer(want.id)
		plan := BuildPlan(lifecycleSnapshot(execution), map[string]string{"run": "ns"}, map[int64]LegacyTask{want.id: source})
		require.Len(t, plan.Tasks, 1)
		task := plan.Tasks[0]
		require.Equal(t, want.created, task.CreatedAtInSec)
		require.Equal(t, want.started, task.StartedInSec)
		require.Equal(t, want.finished, task.FinishedInSec)
		require.Equal(t, model.JSONSlice{map[string]any{"name": source.PodName}}, task.Pods)
	}
}

func TestMigrationRejectsUnreadableLegacyTaskHistory(t *testing.T) {
	execution := lifecycleContainer(1)
	cases := []struct {
		name, history string
		skip          bool
		wantStates    []apiv2.PipelineTask_TaskState
	}{
		{name: "scalar", history: "[1]", skip: true},
		{name: "null entry", history: "[null]", skip: true},
		{name: "invalid timestamp", history: `[{"updateTime":"invalid","state":"FAILED"}]`, skip: true},
		{name: "unknown field", history: `[{"state":"FAILED","attempt":2}]`, skip: true},
		{name: "invalid outer object", history: "{}", skip: true},
		{name: "null history", history: "null"},
		{name: "empty history", history: "[]"},
		{name: "native history", history: `[{"updateTime":"2025-01-01T00:00:00Z","state":"RUNNING"},{"update_time":"2025-01-01T00:00:01Z","state":"FAILED"}]`,
			wantStates: []apiv2.PipelineTask_TaskState{apiv2.PipelineTask_RUNNING, apiv2.PipelineTask_FAILED}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := LegacyTask{UUID: "legacy", RunUUID: "run", Namespace: "ns", State: "FAILED", StartedInSec: 123, StateHistory: tc.history}
			plan := BuildPlan(lifecycleSnapshot(execution), map[string]string{"run": "ns"}, map[int64]LegacyTask{1: source})
			require.Len(t, plan.Tasks, 1)
			task := plan.Tasks[0]
			if tc.skip {
				require.Len(t, plan.Skipped, 1)
				require.Equal(t, "legacy", plan.Skipped[0].Source)
				require.Contains(t, plan.Skipped[0].Reason, "decode KFP state history")
				require.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), task.State)
				require.Zero(t, task.StartedInSec)
				require.Empty(t, task.StateHistory)
				return
			}
			require.Empty(t, plan.Skipped)
			require.Equal(t, model.TaskStatus(apiv2.PipelineTask_FAILED), task.State)
			require.EqualValues(t, 123, task.StartedInSec)
			history, err := model.JSONSliceToProtoSlice(task.StateHistory, func() *apiv2.PipelineTask_TaskStatus {
				return &apiv2.PipelineTask_TaskStatus{}
			})
			require.NoError(t, err)
			require.Len(t, history, len(tc.wantStates))
			for i, state := range tc.wantStates {
				require.Equal(t, state, history[i].GetState())
				require.EqualValues(t, 1735689600+i, history[i].GetUpdateTime().GetSeconds())
			}
		})
	}
}

func lifecycleSnapshot(execution *pb.Execution) *Snapshot {
	return &Snapshot{
		Executions: []*pb.Execution{execution},
		Contexts: map[int64][]*pb.Context{
			execution.GetId(): {{Name: proto.String("run"), Type: proto.String("system.PipelineRun")}},
		},
	}
}

func lifecycleContainer(id int64) *pb.Execution {
	return &pb.Execution{
		Id: proto.Int64(id), Type: proto.String("system.ContainerExecution"),
		Name: proto.String("worker"), LastKnownState: pb.Execution_COMPLETE.Enum(),
	}
}
