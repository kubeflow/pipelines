// Copyright 2025 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kfpapi

import (
	"context"
	"fmt"
	"maps"
	"time"

	gc "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// API is a minimal interface exposing KFP API operations needed by drivers and launchers.
// It abstracts over RunService, ArtifactService, and PipelineService.
//
// This indirection lets us unit test components and also evolve the underlying
// client without touching driver/launcher logic.
//
// Note: We intentionally do not expose the full apiclient.Client here.
// Only the small surface area needed is included.

type API interface {
	// Run operations
	GetRun(ctx context.Context, req *gc.GetRunRequest) (*gc.Run, error)
	ListRuns(ctx context.Context, req *gc.ListRunsRequest) (*gc.ListRunsResponse, error)

	// Task operations
	CreateTask(ctx context.Context, req *gc.CreateTaskRequest) (*gc.PipelineTask, error)
	UpdateTask(ctx context.Context, req *gc.UpdateTaskRequest) (*gc.PipelineTask, error)
	UpdateTasksBulk(ctx context.Context, req *gc.UpdateTasksBulkRequest) (*gc.UpdateTasksBulkResponse, error)
	GetTask(ctx context.Context, req *gc.GetTaskRequest) (*gc.PipelineTask, error)
	ListTasks(ctx context.Context, req *gc.ListTasksRequest) (*gc.ListTasksResponse, error)
	FindCachedTask(ctx context.Context, req *gc.FindCachedTaskRequest) (*gc.FindCachedTaskResponse, error)

	// Artifact operations
	CreateArtifact(ctx context.Context, req *gc.CreateArtifactRequest) (*gc.Artifact, error)
	CreateArtifactsBulk(ctx context.Context, req *gc.CreateArtifactsBulkRequest) (*gc.CreateArtifactsBulkResponse, error)
	ListArtifactsByURI(ctx context.Context, uri, namespace string) ([]*gc.Artifact, error)
	ListArtifactTasks(ctx context.Context, req *gc.ListArtifactTasksRequest) (*gc.ListArtifactTasksResponse, error)
	CreateArtifactTask(ctx context.Context, req *gc.CreateArtifactTaskRequest) (*gc.ArtifactTask, error)
	CreateArtifactTasks(ctx context.Context, req *gc.CreateArtifactTasksBulkRequest) (*gc.CreateArtifactTasksBulkResponse, error)

	// Pipeline version operations
	GetPipelineVersion(ctx context.Context, req *gc.GetPipelineVersionRequest) (*gc.PipelineVersion, error)
	FetchPipelineSpecFromRun(ctx context.Context, run *gc.Run) (*structpb.Struct, error)

	// Propagate status updates up the DAG
	UpdateStatuses(ctx context.Context, run *gc.Run, pipelineSpec *structpb.Struct, currentTask *gc.PipelineTask) error
}

// clientAdapter adapts apiclient.Client to API.
// It is a thin wrapper delegating to the generated gRPC clients.

type clientAdapter struct {
	c           *apiclient.Client
	retryPolicy RetryPolicy
	retryEnv    retryEnv
}

// New wraps the apiclient.Client into an API interface using the default retry policy.
func New(c *apiclient.Client) API {
	return NewWithRetryPolicy(c, defaultRetryPolicy)
}

// NewWithRetryPolicy wraps the apiclient.Client using the provided retry policy.
func NewWithRetryPolicy(c *apiclient.Client, policy RetryPolicy) API {
	return newWithRetryEnv(c, policy, defaultRetryEnv)
}

// newWithRetryEnv lets tests replace the backoff sleep and jitter of reads.
func newWithRetryEnv(c *apiclient.Client, policy RetryPolicy, env retryEnv) API {
	return &clientAdapter{c: c, retryPolicy: policy, retryEnv: env}
}

// Implement API by forwarding calls to typed clients.

func (k *clientAdapter) GetRun(ctx context.Context, req *gc.GetRunRequest) (*gc.Run, error) {
	return retryReadWithEnv(ctx, k.retryEnv, "GetRun", k.retryPolicy, func(callCtx context.Context) (*gc.Run, error) {
		return k.c.Run.GetRun(callCtx, req)
	})
}

func (k *clientAdapter) ListRuns(ctx context.Context, req *gc.ListRunsRequest) (*gc.ListRunsResponse, error) {
	return retryReadWithEnv(ctx, k.retryEnv, "ListRuns", k.retryPolicy, func(callCtx context.Context) (*gc.ListRunsResponse, error) {
		return k.c.Run.ListRuns(callCtx, req)
	})
}

// Preserve fields from newer API versions on the read-only copies below.
func withUnknownFields[T proto.Message](original, filtered T) T {
	if unknown := original.ProtoReflect().GetUnknown(); len(unknown) > 0 {
		filtered.ProtoReflect().SetUnknown(unknown)
	}
	return filtered
}

// Task artifacts are output-only. The runtime links artifacts separately,
// then often reuses a task from a FULL read for a cache or parameter update.
// Keep that snapshot intact and avoid cloning its entire artifact graph.
func taskForWrite(task *gc.PipelineTask) *gc.PipelineTask {
	if len(task.GetInputs().GetArtifacts()) == 0 && len(task.GetOutputs().GetArtifacts()) == 0 {
		return task
	}
	parameters := func(io *gc.PipelineTask_InputOutputs) *gc.PipelineTask_InputOutputs {
		if len(io.GetArtifacts()) == 0 {
			return io
		}
		return withUnknownFields(io, &gc.PipelineTask_InputOutputs{Parameters: io.GetParameters()})
	}
	return withUnknownFields(task, &gc.PipelineTask{
		Name: task.Name, DisplayName: task.DisplayName, TaskId: task.TaskId, RunId: task.RunId,
		Pods: task.Pods, CacheFingerprint: task.CacheFingerprint, CachedTaskId: task.CachedTaskId,
		CreateTime: task.CreateTime, EndTime: task.EndTime, State: task.State,
		StatusMetadata: task.StatusMetadata, StateHistory: task.StateHistory,
		Type: task.Type, TypeAttributes: task.TypeAttributes, ScopePath: task.ScopePath,
		ParentTaskId: task.ParentTaskId, ChildTasks: task.ChildTasks,
		LifecycleMessage: task.LifecycleMessage, LifecycleCategory: task.LifecycleCategory,
		Inputs: parameters(task.Inputs), Outputs: parameters(task.Outputs),
	})
}

func (k *clientAdapter) CreateTask(ctx context.Context, req *gc.CreateTaskRequest) (*gc.PipelineTask, error) {
	if task := taskForWrite(req.GetTask()); task != req.GetTask() {
		req = withUnknownFields(req, &gc.CreateTaskRequest{RunId: req.GetRunId(), Task: task})
	}
	return boundedWrite(ctx, "CreateTask", k.retryPolicy, func(callCtx context.Context) (*gc.PipelineTask, error) {
		return k.c.Run.CreateTask(callCtx, req)
	})
}

func (k *clientAdapter) UpdateTask(ctx context.Context, req *gc.UpdateTaskRequest) (*gc.PipelineTask, error) {
	if task := taskForWrite(req.GetTask()); task != req.GetTask() {
		req = withUnknownFields(req, &gc.UpdateTaskRequest{RunId: req.GetRunId(), TaskId: req.GetTaskId(), Task: task})
	}
	return boundedWrite(ctx, "UpdateTask", k.retryPolicy, func(callCtx context.Context) (*gc.PipelineTask, error) {
		return k.c.Run.UpdateTask(callCtx, req)
	})
}

func (k *clientAdapter) UpdateTasksBulk(ctx context.Context, req *gc.UpdateTasksBulkRequest) (*gc.UpdateTasksBulkResponse, error) {
	var tasks map[string]*gc.PipelineTask
	for id, original := range req.GetTasks() {
		if task := taskForWrite(original); task != original {
			if tasks == nil {
				tasks = maps.Clone(req.GetTasks())
			}
			tasks[id] = task
		}
	}
	if tasks != nil {
		req = withUnknownFields(req, &gc.UpdateTasksBulkRequest{RunId: req.GetRunId(), Tasks: tasks})
	}
	return boundedWrite(ctx, "UpdateTasksBulk", k.retryPolicy, func(callCtx context.Context) (*gc.UpdateTasksBulkResponse, error) {
		return k.c.Run.UpdateTasksBulk(callCtx, req)
	})
}

func (k *clientAdapter) GetTask(ctx context.Context, req *gc.GetTaskRequest) (*gc.PipelineTask, error) {
	return retryReadWithEnv(ctx, k.retryEnv, "GetTask", k.retryPolicy, func(callCtx context.Context) (*gc.PipelineTask, error) {
		return k.c.Run.GetTask(callCtx, req)
	})
}

func (k *clientAdapter) ListTasks(ctx context.Context, req *gc.ListTasksRequest) (*gc.ListTasksResponse, error) {
	return retryReadWithEnv(ctx, k.retryEnv, "ListTasks", k.retryPolicy, func(callCtx context.Context) (*gc.ListTasksResponse, error) {
		return k.c.Run.ListTasks(callCtx, req)
	})
}

// FindCachedTask is mapped to HTTP POST but only looks up a cached task, so it
// is retried like the other reads.
func (k *clientAdapter) FindCachedTask(ctx context.Context, req *gc.FindCachedTaskRequest) (*gc.FindCachedTaskResponse, error) {
	return retryReadWithEnv(ctx, k.retryEnv, "FindCachedTask", k.retryPolicy, func(callCtx context.Context) (*gc.FindCachedTaskResponse, error) {
		return k.c.Run.FindCachedTask(callCtx, req)
	})
}

func (k *clientAdapter) CreateArtifact(ctx context.Context, req *gc.CreateArtifactRequest) (*gc.Artifact, error) {
	return boundedWrite(ctx, "CreateArtifact", k.retryPolicy, func(callCtx context.Context) (*gc.Artifact, error) {
		return k.c.Artifact.CreateArtifact(callCtx, req)
	})
}

func (k *clientAdapter) CreateArtifactsBulk(ctx context.Context, req *gc.CreateArtifactsBulkRequest) (*gc.CreateArtifactsBulkResponse, error) {
	return boundedWrite(ctx, "CreateArtifactsBulk", k.retryPolicy, func(callCtx context.Context) (*gc.CreateArtifactsBulkResponse, error) {
		return k.c.Artifact.CreateArtifactsBulk(callCtx, req)
	})
}

func (k *clientAdapter) ListArtifactsByURI(ctx context.Context, uri, namespace string) ([]*gc.Artifact, error) {
	// Prefer the ArtifactServer fast path for exact URI equality (dedicated
	// Namespace+URI WHERE query, no COUNT/pagination). Keep a single request
	// rather than an unbounded page loop; the server returns all matches.
	predicates := []*gc.Predicate{
		{Key: "uri", Operation: gc.Predicate_EQUALS, Value: &gc.Predicate_StringValue{StringValue: uri}},
	}
	filter := &gc.Filter{
		Predicates: predicates,
	}
	mo := protojson.MarshalOptions{
		UseProtoNames:   true,
		EmitUnpopulated: false,
	}
	filterJSON, err := mo.Marshal(filter)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal filter: %v", err)
	}

	artifactsResponse, err := retryReadWithEnv(ctx, k.retryEnv, "ListArtifacts", k.retryPolicy, func(callCtx context.Context) (*gc.ListArtifactResponse, error) {
		return k.c.Artifact.ListArtifacts(callCtx, &gc.ListArtifactRequest{
			Namespace: namespace,
			Filter:    string(filterJSON),
			// Large enough for typical URI match cardinality; server URI fast path
			// ignores pagination and returns the full equality result set.
			PageSize: 1000,
		})
	})
	if err != nil {
		return nil, err
	}
	return artifactsResponse.GetArtifacts(), nil
}

func (k *clientAdapter) ListArtifactTasks(ctx context.Context, req *gc.ListArtifactTasksRequest) (*gc.ListArtifactTasksResponse, error) {
	return retryReadWithEnv(ctx, k.retryEnv, "ListArtifactTasks", k.retryPolicy, func(callCtx context.Context) (*gc.ListArtifactTasksResponse, error) {
		return k.c.Artifact.ListArtifactTasks(callCtx, req)
	})
}

func (k *clientAdapter) CreateArtifactTask(ctx context.Context, req *gc.CreateArtifactTaskRequest) (*gc.ArtifactTask, error) {
	return boundedWrite(ctx, "CreateArtifactTask", k.retryPolicy, func(callCtx context.Context) (*gc.ArtifactTask, error) {
		return k.c.Artifact.CreateArtifactTask(callCtx, req)
	})
}

func (k *clientAdapter) CreateArtifactTasks(ctx context.Context, req *gc.CreateArtifactTasksBulkRequest) (*gc.CreateArtifactTasksBulkResponse, error) {
	return boundedWrite(ctx, "CreateArtifactTasks", k.retryPolicy, func(callCtx context.Context) (*gc.CreateArtifactTasksBulkResponse, error) {
		return k.c.Artifact.CreateArtifactTasksBulk(callCtx, req)
	})
}

func (k *clientAdapter) GetPipelineVersion(ctx context.Context, req *gc.GetPipelineVersionRequest) (*gc.PipelineVersion, error) {
	return retryReadWithEnv(ctx, k.retryEnv, "GetPipelineVersion", k.retryPolicy, func(callCtx context.Context) (*gc.PipelineVersion, error) {
		return k.c.Pipeline.GetPipelineVersion(callCtx, req)
	})
}

func (k *clientAdapter) FetchPipelineSpecFromRun(ctx context.Context, run *gc.Run) (*structpb.Struct, error) {
	var pipelineSpecStruct *structpb.Struct
	if run.GetPipelineSpec() != nil {
		pipelineSpecStruct = run.GetPipelineSpec()
	} else if run.GetPipelineVersionReference() != nil {
		// Runtime pods authenticate with run-scoped tokens and cannot call
		// GetPipelineVersion. GetRun(FULL) prefers an embedded pipeline_spec
		// when the run stores a manifest; this fallback remains for non-runtime
		// callers that still receive a version reference only.
		pvr := run.GetPipelineVersionReference()
		pipeline, err := k.GetPipelineVersion(ctx, &gc.GetPipelineVersionRequest{
			PipelineId:        pvr.GetPipelineId(),
			PipelineVersionId: pvr.GetPipelineVersionId(),
		})
		if err != nil {
			return nil, err
		}
		pipelineSpecStruct = pipeline.GetPipelineSpec()
	} else {
		return nil, fmt.Errorf("pipeline spec is not set")
	}
	// When platform_spec is included, then the structure of the PipelineSpec is different.
	if spec, ok := pipelineSpecStruct.GetFields()["pipeline_spec"]; ok {
		return spec.GetStructValue(), nil
	}
	return pipelineSpecStruct, nil
}

// UpdateStatuses Traverse up the dag until we find a parent task that still has other children with "RUNNING" status
// or when we have reached Root. If the parent task has other children in running that means this parent is also running.
// However, if the currentTask is a parent task, and all children tasks have been created (though not necessarily completed):
//   - if all children in this DAG are all CACHED, then the currentTask should be updated to be "CACHED"
//   - if any of the children in this DAG are FAILED, then the currentTask should be updated to be "FAILED"
//   - if all children in this DAG were SKIPPED, then the currentTask should be updated to be "SKIPPED"
//   - In any other case the state is SUCCEEDED
//
// TODO(HumairAK): Let's have API Server handle this call instead of doing it here.
func (k *clientAdapter) UpdateStatuses(ctx context.Context, run *gc.Run, pipelineSpec *structpb.Struct, currentTask *gc.PipelineTask) error {
	return updateStatuses(ctx, run, k, pipelineSpec, currentTask)
}

// updateStatuses traverses up the dag until we find a parent task that still has other children with "RUNNING" status
// or when we have reached Root.
// This function is separated from UpdateStatuses so that it can be used by the mock api client in tests.
func updateStatuses(ctx context.Context, run *gc.Run, kfpAPIClient API, pipelineSpec *structpb.Struct, currentTask *gc.PipelineTask) error {
	// Create a map of task IDs to tasks for quick lookup
	taskMap := taskMapByID(run)

	baseScope, err := util.NewScopePathFromStruct(pipelineSpec)
	if err != nil {
		return fmt.Errorf("failed to parse pipeline spec for status updates: %w", err)
	}

	// Start with the current task and traverse up
	for {
		// If current task has no parent, we've reached the root
		if currentTask.ParentTaskId == nil || *currentTask.ParentTaskId == "" {
			// Evaluate the root task's status based on its children
			if err := evaluateAndUpdateParentStatus(ctx, run, currentTask, kfpAPIClient); err != nil {
				return fmt.Errorf("failed to evaluate root task %s status: %w", currentTask.GetTaskId(), err)
			}
			break
		}

		// Get the parent task
		parentTask, exists := taskMap[*currentTask.ParentTaskId]
		if !exists {
			return fmt.Errorf("parent task %s not found for task %s", *currentTask.ParentTaskId, currentTask.GetTaskId())
		}

		// Determine the total number of child tasks by inspecting the parent dag's
		// task count within it's component spec.
		// We need to use the parent task's scope path, not the current task's scope path
		// Note this doesn't factor in the number of iterations of these child tasks when in a loop.
		getScopePath, err := baseScope.WithDotNotation(parentTask.GetScopePath())
		if err != nil {
			return fmt.Errorf("failed to get scope path for parent task %s: %w", parentTask.GetTaskId(), err)
		}
		if getScopePath.GetLast() == nil || getScopePath.GetLast().GetComponentSpec() == nil || getScopePath.GetLast().GetComponentSpec().GetDag() == nil {
			return fmt.Errorf("failed to get dag for parent task %s (scope: %s): component spec or dag is nil", parentTask.GetTaskId(), parentTask.GetScopePath())
		}
		getScopePath.GetLast().GetComponentSpec().GetDag().GetTasks()
		numberOfTasksInThisDag := len(getScopePath.GetLast().GetComponentSpec().GetDag().GetTasks())

		// Before we proceed to update this parent task's status, we need to ensure that all child tasks have been
		// created (irrespective of their status).
		var expectedTotalChildTasks int
		if parentTask.GetType() == gc.PipelineTask_LOOP {
			typeAttrs := parentTask.GetTypeAttributes()
			if typeAttrs == nil || typeAttrs.IterationCount == nil {
				return fmt.Errorf("loop task %s is missing iteration_count attribute", parentTask.GetTaskId())
			}
			expectedTotalChildTasks = int(*typeAttrs.IterationCount) * numberOfTasksInThisDag
		} else {
			expectedTotalChildTasks = numberOfTasksInThisDag
		}
		// Now count the actual number of child tasks created.
		var childCount int
		var anyFailed bool
		var anyRunning bool
		for _, task := range run.GetTasks() {
			if task.ParentTaskId != nil && *task.ParentTaskId == parentTask.GetTaskId() {
				if task.GetState() == gc.PipelineTask_RUNNING {
					anyRunning = true
				}
				if task.GetState() == gc.PipelineTask_FAILED {
					anyFailed = true
				}
				childCount++
			}
		}

		// Propagate FAILED immediately instead of waiting for every expected child
		// to exist; in fail-fast/sequential DAGs, downstream siblings may never be
		// created after the first failure. A RUNNING sibling must not block this
		// propagation — fail-fast means some siblings may never reach a terminal
		// state after a definitive failure.
		if anyFailed {
			if err := evaluateAndUpdateParentStatus(ctx, run, parentTask, kfpAPIClient); err != nil {
				return fmt.Errorf("failed to evaluate parent task %s status: %w", parentTask.GetTaskId(), err)
			}
			// Stop traversal after updating a root parent to avoid a redundant
			// second evaluation in the no-parent branch below.
			if parentTask.ParentTaskId == nil || *parentTask.ParentTaskId == "" {
				return nil
			}
			refreshedRun, err := refreshRunSnapshot(ctx, kfpAPIClient, run)
			if err != nil {
				return err
			}
			run = refreshedRun
			taskMap = taskMapByID(run)
			currentTask = taskMap[parentTask.GetTaskId()]
			if currentTask == nil {
				return fmt.Errorf("updated parent task %s not found after refresh", parentTask.GetTaskId())
			}
			continue
		}

		// Wait for running children to finish before aggregating terminal states.
		if anyRunning {
			return nil
		}

		// If not all children created yet, exit traversal
		if childCount < expectedTotalChildTasks {
			return nil
		}

		// Evaluate and update parent's status based on its children
		if err := evaluateAndUpdateParentStatus(ctx, run, parentTask, kfpAPIClient); err != nil {
			return fmt.Errorf("failed to evaluate parent task %s status: %w", parentTask.GetTaskId(), err)
		}
		// Stop traversal after updating a root parent to avoid a redundant
		// second evaluation in the no-parent branch below.
		if parentTask.ParentTaskId == nil || *parentTask.ParentTaskId == "" {
			return nil
		}
		refreshedRun, err := refreshRunSnapshot(ctx, kfpAPIClient, run)
		if err != nil {
			return err
		}
		run = refreshedRun
		taskMap = taskMapByID(run)

		// Move to the parent for next iteration
		currentTask = taskMap[parentTask.GetTaskId()]
		if currentTask == nil {
			return fmt.Errorf("updated parent task %s not found after refresh", parentTask.GetTaskId())
		}
	}
	return nil
}

func taskMapByID(run *gc.Run) map[string]*gc.PipelineTask {
	taskMap := make(map[string]*gc.PipelineTask)
	for _, task := range run.GetTasks() {
		taskMap[task.GetTaskId()] = task
	}
	return taskMap
}

func refreshRunSnapshot(ctx context.Context, kfpAPIClient API, run *gc.Run) (*gc.Run, error) {
	fullView := gc.GetRunRequest_FULL
	refreshedRun, err := kfpAPIClient.GetRun(ctx, &gc.GetRunRequest{
		RunId: run.GetRunId(),
		View:  &fullView,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to refresh run while propagating parent task status: %w", err)
	}
	return refreshedRun, nil
}

// evaluateAndUpdateParentStatus evaluates a parent task's status based on its direct children and updates it accordingly
func evaluateAndUpdateParentStatus(
	ctx context.Context,
	run *gc.Run,
	parentTask *gc.PipelineTask,
	kfpAPIClient API,
) error {
	// Collect all direct children of this parent
	var children []*gc.PipelineTask
	for _, task := range run.GetTasks() {
		if task.ParentTaskId != nil && *task.ParentTaskId == parentTask.GetTaskId() {
			children = append(children, task)
		}
	}

	// If no children, nothing to evaluate
	if len(children) == 0 {
		return nil
	}

	// Evaluate child statuses
	allCached := true
	allSkipped := true
	anyFailed := false

	for _, child := range children {
		status := child.GetState()

		// Check for FAILED
		if status == gc.PipelineTask_FAILED {
			anyFailed = true
		}

		// Check if all are CACHED
		if status != gc.PipelineTask_CACHED {
			allCached = false
		}

		// Check if all are SKIPPED
		if status != gc.PipelineTask_SKIPPED {
			allSkipped = false
		}
	}

	// Determine the new status for the parent
	var newStatus gc.PipelineTask_TaskState
	if anyFailed {
		newStatus = gc.PipelineTask_FAILED
	} else if allCached {
		newStatus = gc.PipelineTask_CACHED
	} else if allSkipped {
		newStatus = gc.PipelineTask_SKIPPED
	} else {
		newStatus = gc.PipelineTask_SUCCEEDED
	}

	// Update the parent task status
	parentTask.State = newStatus
	parentTask.EndTime = timestamppb.New(time.Now())
	// UpdateTask merges the supplied fields. Echoing the FULL read would
	// re-send every artifact and could overwrite newer parent metadata.
	_, err := kfpAPIClient.UpdateTask(ctx, &gc.UpdateTaskRequest{
		TaskId: parentTask.GetTaskId(),
		RunId:  parentTask.GetRunId(),
		Task:   &gc.PipelineTask{State: newStatus, EndTime: parentTask.EndTime},
	})
	if err != nil {
		return fmt.Errorf("failed to update parent task %s status to %s: %w", parentTask.GetTaskId(), newStatus, err)
	}

	return nil
}
