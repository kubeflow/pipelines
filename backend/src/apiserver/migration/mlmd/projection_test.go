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
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestMigrationProjectsStaleNestedDAGStates(t *testing.T) {
	for _, tc := range []struct {
		name       string
		run        model.RuntimeState
		leaf       pb.Execution_State
		childCount int64
		want       apiv2.PipelineTask_TaskState
	}{
		{"cached", model.RuntimeStateSucceeded, pb.Execution_CACHED, 1, apiv2.PipelineTask_CACHED},
		{"skipped", model.RuntimeStateSucceeded, pb.Execution_CANCELED, 1, apiv2.PipelineTask_SKIPPED},
		{"failed", model.RuntimeStateFailed, pb.Execution_FAILED, 1, apiv2.PipelineTask_FAILED},
		{"missing child", model.RuntimeStateSucceeded, pb.Execution_CACHED, 2, apiv2.PipelineTask_RUNNING},
		{"active child", model.RuntimeStateFailed, pb.Execution_RUNNING, 1, apiv2.PipelineTask_RUNNING},
		{"active run", model.RuntimeStateRunning, pb.Execution_CACHED, 1, apiv2.PipelineTask_RUNNING},
	} {
		t.Run(tc.name, func(t *testing.T) {
			intValue := func(value int64) *pb.Value { return &pb.Value{Value: &pb.Value_IntValue{IntValue: value}} }
			run := &pb.Context{Type: proto.String("system.PipelineRun"), Name: proto.String("run")}
			snapshot := &Snapshot{
				Executions: []*pb.Execution{
					{Id: proto.Int64(1), Type: proto.String("system.DAGExecution"), Name: proto.String("run/run"), LastKnownState: pb.Execution_RUNNING.Enum()},
					{Id: proto.Int64(2), Type: proto.String("system.DAGExecution"), LastKnownState: pb.Execution_RUNNING.Enum(), CustomProperties: map[string]*pb.Value{"parent_dag_id": intValue(1), "iteration_count": intValue(1), "total_dag_tasks": intValue(2)}},
					{Id: proto.Int64(3), Type: proto.String("system.DAGExecution"), LastKnownState: pb.Execution_RUNNING.Enum(), CustomProperties: map[string]*pb.Value{"parent_dag_id": intValue(2), "total_dag_tasks": intValue(tc.childCount)}},
					{Id: proto.Int64(4), Type: proto.String("system.ContainerExecution"), LastKnownState: tc.leaf.Enum(), CustomProperties: map[string]*pb.Value{"parent_dag_id": intValue(3)}},
				},
				Contexts: map[int64][]*pb.Context{1: {run}, 2: {run}, 3: {run}, 4: {run}},
			}
			runs := map[string]string{"run": "team"}
			plan := buildPlan(snapshot, runs, resolveExecutionOwnership(snapshot, runs), nil, map[string]terminalRun{"run": {state: tc.run}}, false)
			require.Len(t, plan.Tasks, 4)
			for _, task := range plan.Tasks[1:3] {
				require.Equal(t, model.TaskStatus(tc.want), task.State)
				require.Nil(t, task.CachedTaskUUID)
				require.Zero(t, task.FinishedInSec)
			}
		})
	}
}
