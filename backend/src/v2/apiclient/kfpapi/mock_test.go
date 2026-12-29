// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kfpapi

import (
	"context"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestMockAPI_CreateTask_DifferentParentsCreateDistinctTasks(t *testing.T) {
	api := NewMockAPI()
	parentA := "parent-a"
	parentB := "parent-b"

	first, err := api.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: "run-1",
		Task: &apiv2.PipelineTask{
			RunId:        "run-1",
			Name:         "child",
			ScopePath:    "root.child",
			Type:         apiv2.PipelineTask_RUNTIME,
			ParentTaskId: &parentA,
		},
	})
	require.NoError(t, err)

	second, err := api.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: "run-1",
		Task: &apiv2.PipelineTask{
			RunId:        "run-1",
			Name:         "child",
			ScopePath:    "root.child",
			Type:         apiv2.PipelineTask_RUNTIME,
			ParentTaskId: &parentB,
		},
	})
	require.NoError(t, err)

	require.NotEqual(t, first.GetTaskId(), second.GetTaskId())
	require.Equal(t, parentA, first.GetParentTaskId())
	require.Equal(t, parentB, second.GetParentTaskId())
}

func TestSameLogicalTaskIdentity_NormalizesEmptyParent(t *testing.T) {
	emptyParent := ""
	existing := &apiv2.PipelineTask{
		RunId:     "run-1",
		Name:      "task",
		ScopePath: "root.task",
		Type:      apiv2.PipelineTask_RUNTIME,
	}
	candidateWithEmpty := &apiv2.PipelineTask{
		RunId:        "run-1",
		Name:         "task",
		ScopePath:    "root.task",
		Type:         apiv2.PipelineTask_RUNTIME,
		ParentTaskId: &emptyParent,
	}
	require.True(t, sameLogicalTaskIdentity(existing, candidateWithEmpty, "run-1"))

	parent := "parent-1"
	candidateWithParent := &apiv2.PipelineTask{
		RunId:        "run-1",
		Name:         "task",
		ScopePath:    "root.task",
		Type:         apiv2.PipelineTask_RUNTIME,
		ParentTaskId: &parent,
	}
	require.False(t, sameLogicalTaskIdentity(existing, candidateWithParent, "run-1"))
}

func TestMockAPI_CreateArtifact_IteratorCreateHydrateParity(t *testing.T) {
	api := NewMockAPI()
	run := &apiv2.Run{RunId: "run-iter"}
	api.AddRun(run)

	task, err := api.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: run.GetRunId(),
		Task: &apiv2.PipelineTask{
			TaskId:    "loop-body",
			RunId:     run.GetRunId(),
			Name:      "loop-body",
			Type:      apiv2.PipelineTask_RUNTIME,
			ScopePath: "root.loop-body",
		},
	})
	require.NoError(t, err)

	iter0 := int64(0)
	iter1 := int64(1)
	_, err = api.CreateArtifact(context.Background(), &apiv2.CreateArtifactRequest{
		Artifact:       &apiv2.Artifact{ArtifactId: "art-0a", Name: "out-0a", Uri: strPtr("gs://b/0a")},
		TaskId:         task.GetTaskId(),
		RunId:          run.GetRunId(),
		ProducerKey:    "models",
		IterationIndex: &iter0,
	})
	require.NoError(t, err)
	_, err = api.CreateArtifact(context.Background(), &apiv2.CreateArtifactRequest{
		Artifact:       &apiv2.Artifact{ArtifactId: "art-0b", Name: "out-0b", Uri: strPtr("gs://b/0b")},
		TaskId:         task.GetTaskId(),
		RunId:          run.GetRunId(),
		ProducerKey:    "models",
		IterationIndex: &iter0,
	})
	require.NoError(t, err)
	_, err = api.CreateArtifactsBulk(context.Background(), &apiv2.CreateArtifactsBulkRequest{
		Artifacts: []*apiv2.CreateArtifactRequest{
			{
				Artifact:       &apiv2.Artifact{ArtifactId: "art-1a", Name: "out-1a", Uri: strPtr("gs://b/1a")},
				TaskId:         task.GetTaskId(),
				RunId:          run.GetRunId(),
				ProducerKey:    "models",
				IterationIndex: &iter1,
			},
		},
	})
	require.NoError(t, err)

	// Reuse path should also preserve ITERATOR_OUTPUT.
	_, err = api.CreateArtifact(context.Background(), &apiv2.CreateArtifactRequest{
		Artifact:       &apiv2.Artifact{Name: "out-0a", Uri: strPtr("gs://b/0a")},
		TaskId:         task.GetTaskId(),
		RunId:          run.GetRunId(),
		ProducerKey:    "models",
		IterationIndex: &iter0,
		ReuseIfExists:  true,
	})
	require.NoError(t, err)

	hydrated, err := api.GetTask(context.Background(), &apiv2.GetTaskRequest{TaskId: task.GetTaskId(), RunId: run.GetRunId()})
	require.NoError(t, err)
	require.NotNil(t, hydrated.GetOutputs())
	require.Len(t, hydrated.GetOutputs().GetArtifacts(), 2)

	byIteration := map[int64]*apiv2.PipelineTask_InputOutputs_IOArtifact{}
	for _, artifactIO := range hydrated.GetOutputs().GetArtifacts() {
		require.Equal(t, apiv2.IOType_ITERATOR_OUTPUT, artifactIO.GetType())
		require.Equal(t, "models", artifactIO.GetArtifactKey())
		require.NotNil(t, artifactIO.GetProducer())
		require.NotNil(t, artifactIO.GetProducer().Iteration)
		byIteration[artifactIO.GetProducer().GetIteration()] = artifactIO
	}
	require.Contains(t, byIteration, int64(0))
	require.Contains(t, byIteration, int64(1))
	require.Len(t, byIteration[0].GetArtifacts(), 2)
	require.Len(t, byIteration[1].GetArtifacts(), 1)
}

func strPtr(value string) *string {
	return &value
}

func TestMockAPI_UpdateTask_KeepsOmittedIdentity(t *testing.T) {
	api := NewMockAPI()
	iteration := int64(0)
	created, err := api.CreateTask(context.Background(), &apiv2.CreateTaskRequest{
		RunId: "run-1",
		Task: &apiv2.PipelineTask{
			RunId:          "run-1",
			Name:           "child",
			Type:           apiv2.PipelineTask_RUNTIME,
			TypeAttributes: &apiv2.PipelineTask_TypeAttributes{IterationIndex: &iteration},
		},
	})
	require.NoError(t, err)

	updated, err := api.UpdateTask(context.Background(), &apiv2.UpdateTaskRequest{
		TaskId: created.GetTaskId(),
		Task:   &apiv2.PipelineTask{State: apiv2.PipelineTask_SUCCEEDED},
	})
	require.NoError(t, err)

	require.Equal(t, "child", updated.GetName())
	require.Equal(t, "run-1", updated.GetRunId())
	require.Equal(t, apiv2.PipelineTask_RUNTIME, updated.GetType())
	require.NotNil(t, updated.GetTypeAttributes().IterationIndex)
	require.Equal(t, iteration, updated.GetTypeAttributes().GetIterationIndex())
	require.Equal(t, apiv2.PipelineTask_SUCCEEDED, updated.GetState())
}

func TestMockAPI_StatusUpdateKeepsParameters(t *testing.T) {
	api := NewMockAPI()
	params := func(key string) *apiv2.PipelineTask_InputOutputs {
		return &apiv2.PipelineTask_InputOutputs{
			Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{ParameterKey: key}},
		}
	}
	created, err := api.CreateTask(t.Context(), &apiv2.CreateTaskRequest{
		RunId: "run",
		Task:  &apiv2.PipelineTask{RunId: "run", Inputs: params("source"), Outputs: params("collected")},
	})
	require.NoError(t, err)
	_, err = api.UpdateTask(t.Context(), &apiv2.UpdateTaskRequest{
		RunId: "run", TaskId: created.GetTaskId(), Task: &apiv2.PipelineTask{State: apiv2.PipelineTask_SUCCEEDED},
	})
	require.NoError(t, err)
	stored, err := api.GetTask(t.Context(), &apiv2.GetTaskRequest{RunId: "run", TaskId: created.GetTaskId()})
	require.NoError(t, err)
	require.Equal(t, apiv2.PipelineTask_SUCCEEDED, stored.GetState())
	require.Len(t, stored.GetInputs().GetParameters(), 1)
	require.Equal(t, "source", stored.GetInputs().GetParameters()[0].GetParameterKey())
	require.Len(t, stored.GetOutputs().GetParameters(), 1)
	require.Equal(t, "collected", stored.GetOutputs().GetParameters()[0].GetParameterKey())
}

func TestMockAPI_ParentStatusPatchKeepsTaskDetails(t *testing.T) {
	api := NewMockAPI()
	created, err := api.CreateTask(t.Context(), &apiv2.CreateTaskRequest{
		RunId: "run",
		Task: &apiv2.PipelineTask{
			RunId: "run", Name: "parent", State: apiv2.PipelineTask_RUNNING,
			CreateTime:       &timestamppb.Timestamp{Seconds: 1},
			Pods:             []*apiv2.PipelineTask_TaskPod{{Name: "driver"}},
			CacheFingerprint: "fingerprint", CachedTaskId: strPtr("source"),
			StatusMetadata:   &apiv2.PipelineTask_StatusMetadata{Message: "waiting"},
			StateHistory:     []*apiv2.PipelineTask_TaskStatus{{State: apiv2.PipelineTask_RUNNING}},
			LifecycleMessage: strPtr("pending"), LifecycleCategory: strPtr("scheduling"),
		},
	})
	require.NoError(t, err)
	get := &apiv2.GetTaskRequest{RunId: "run", TaskId: created.GetTaskId()}
	parent, err := api.GetTask(t.Context(), get)
	require.NoError(t, err)
	run := &apiv2.Run{Tasks: []*apiv2.PipelineTask{parent, {ParentTaskId: &parent.TaskId, State: apiv2.PipelineTask_SUCCEEDED}}}
	require.NoError(t, evaluateAndUpdateParentStatus(t.Context(), run, parent, api))

	stored, err := api.GetTask(t.Context(), get)
	require.NoError(t, err)
	require.Equal(t, apiv2.PipelineTask_SUCCEEDED, stored.GetState())
	require.NotNil(t, stored.GetEndTime())
	require.True(t, proto.Equal(parent, stored), "parent status patch lost task details: %v", stored)
}

func TestMockAPI_BulkUpdateKeepsOmittedParameters(t *testing.T) {
	api := NewMockAPI()
	params := func(key string) *apiv2.PipelineTask_InputOutputs {
		return &apiv2.PipelineTask_InputOutputs{Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{ParameterKey: key}}}
	}
	created, err := api.CreateTask(t.Context(), &apiv2.CreateTaskRequest{
		RunId: "run",
		Task: &apiv2.PipelineTask{
			RunId: "run", Inputs: params("source"), Outputs: params("collected"),
			LifecycleMessage: strPtr("pending"), LifecycleCategory: strPtr("scheduling"),
			StatusMetadata: &apiv2.PipelineTask_StatusMetadata{Message: "waiting"},
			Pods:           []*apiv2.PipelineTask_TaskPod{{Name: "old"}},
		},
	})
	require.NoError(t, err)
	patch := &apiv2.PipelineTask{
		Inputs:           &apiv2.PipelineTask_InputOutputs{},
		Outputs:          &apiv2.PipelineTask_InputOutputs{Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{{ArtifactKey: "model"}}},
		LifecycleMessage: strPtr(""), StatusMetadata: &apiv2.PipelineTask_StatusMetadata{},
		Pods: []*apiv2.PipelineTask_TaskPod{{Name: "new"}},
	}
	response, err := api.UpdateTasksBulk(t.Context(), &apiv2.UpdateTasksBulkRequest{
		RunId: "run", Tasks: map[string]*apiv2.PipelineTask{created.GetTaskId(): patch},
	})
	require.NoError(t, err)
	updated := response.GetTasks()[created.GetTaskId()]
	require.True(t, proto.Equal(created.GetInputs(), updated.GetInputs()))
	require.True(t, proto.Equal(created.GetOutputs(), updated.GetOutputs()))
	require.Empty(t, updated.GetLifecycleMessage())
	require.Empty(t, updated.GetLifecycleCategory())
	require.Empty(t, updated.GetStatusMetadata().GetMessage())
	require.Len(t, updated.GetPods(), 1)
	require.Equal(t, "new", updated.GetPods()[0].GetName())
}

func TestMockAPI_PartialParameterPatch(t *testing.T) {
	api := NewMockAPI()
	type parameter = apiv2.PipelineTask_InputOutputs_IOParameter
	values := func(p ...*parameter) *apiv2.PipelineTask_InputOutputs {
		return &apiv2.PipelineTask_InputOutputs{Parameters: p}
	}
	first := &parameter{ParameterKey: "input", Value: structpb.NewStringValue("first")}
	other := &parameter{ParameterKey: "other", Value: structpb.NewStringValue("retain")}
	iter := func(index int64, value string) *parameter {
		return &parameter{ParameterKey: "out", Type: apiv2.IOType_ITERATOR_OUTPUT, Value: structpb.NewStringValue(value),
			Producer: &apiv2.IOProducer{TaskName: "child", Iteration: proto.Int64(index)}}
	}
	created, err := api.CreateTask(t.Context(), &apiv2.CreateTaskRequest{
		RunId: "run", Task: &apiv2.PipelineTask{RunId: "run", Inputs: values(first, other), Outputs: values(iter(0, "zero"), iter(1, "one"))},
	})
	require.NoError(t, err)
	id := created.GetTaskId()
	update := &parameter{ParameterKey: "input", Value: structpb.NewStringValue("updated")}
	updated, err := api.UpdateTask(t.Context(), &apiv2.UpdateTaskRequest{
		RunId: "run", TaskId: id, Task: &apiv2.PipelineTask{Inputs: values(update)},
	})
	require.NoError(t, err)
	require.True(t, proto.Equal(values(update, other), updated.Inputs), "got inputs %v", updated.Inputs)
	bulk, err := api.UpdateTasksBulk(t.Context(), &apiv2.UpdateTasksBulkRequest{
		RunId: "run", Tasks: map[string]*apiv2.PipelineTask{id: {Outputs: values(iter(1, "updated"), iter(2, "two"))}},
	})
	require.NoError(t, err)
	got := bulk.GetTasks()[id]
	require.True(t, proto.Equal(values(iter(0, "zero"), iter(1, "updated"), iter(2, "two")), got.Outputs), "got outputs %v", got.Outputs)
	require.True(t, proto.Equal(updated.Inputs, got.Inputs))
}
