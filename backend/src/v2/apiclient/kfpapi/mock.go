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

// Package kfpapi provides KFP API client implementation.
package kfpapi

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/structpb"
)

// MockAPI provides a mock implementation of API for testing
type MockAPI struct {
	runs             map[string]*apiv2.Run
	tasks            map[string]*apiv2.PipelineTask
	artifacts        map[string]*apiv2.Artifact
	artifactTasks    map[string]*apiv2.ArtifactTask
	pipelineVersions map[string]*apiv2.PipelineVersion
	// artifactWrites mirrors the server's artifact_write_identities.
	artifactWrites map[artifactWriteIdentity]artifactWrite
}

// artifactWriteIdentity is what the server tells artifact writes apart by.
type artifactWriteIdentity struct{ namespace, runID, taskID, operationID string }

type artifactWrite struct {
	request    *apiv2.CreateArtifactRequest
	artifactID string
}

func artifactWriteIdentityOf(req *apiv2.CreateArtifactRequest) artifactWriteIdentity {
	return artifactWriteIdentity{req.GetArtifact().GetNamespace(), req.GetRunId(), req.GetTaskId(), req.GetOperationId()}
}

// replayedArtifact returns the artifact created earlier with the same operation
// ID, or nil. Like the server, it rejects a repeated ID with a different
// payload.
func (m *MockAPI) replayedArtifact(req *apiv2.CreateArtifactRequest) (*apiv2.Artifact, error) {
	if req.GetOperationId() == "" {
		return nil, nil
	}
	earlier, found := m.artifactWrites[artifactWriteIdentityOf(req)]
	if !found {
		return nil, nil
	}
	payload := func(req *apiv2.CreateArtifactRequest) *apiv2.CreateArtifactRequest {
		stripped := proto.Clone(req).(*apiv2.CreateArtifactRequest)
		if stripped.Artifact != nil {
			stripped.Artifact.ArtifactId, stripped.Artifact.CreatedAt = "", nil
		}
		return stripped
	}
	if !proto.Equal(payload(earlier.request), payload(req)) {
		return nil, fmt.Errorf("artifact write %q already exists with a different payload", req.GetOperationId())
	}
	return m.artifacts[earlier.artifactID], nil
}

// rememberArtifactWrite records the artifact created for an operation ID.
func (m *MockAPI) rememberArtifactWrite(req *apiv2.CreateArtifactRequest, artifactID string) {
	if req.GetOperationId() == "" {
		return
	}
	if m.artifactWrites == nil {
		m.artifactWrites = map[artifactWriteIdentity]artifactWrite{}
	}
	m.artifactWrites[artifactWriteIdentityOf(req)] = artifactWrite{request: proto.Clone(req).(*apiv2.CreateArtifactRequest), artifactID: artifactID}
}

// NewMockAPI creates a new mock API
func NewMockAPI() *MockAPI {
	return &MockAPI{
		runs:             make(map[string]*apiv2.Run),
		tasks:            make(map[string]*apiv2.PipelineTask),
		artifacts:        make(map[string]*apiv2.Artifact),
		artifactTasks:    make(map[string]*apiv2.ArtifactTask),
		pipelineVersions: make(map[string]*apiv2.PipelineVersion),
	}
}

func (m *MockAPI) GetRun(_ context.Context, req *apiv2.GetRunRequest) (*apiv2.Run, error) {
	if run, exists := m.runs[req.RunId]; exists {
		// Create a copy of the run to populate with tasks
		populatedRun := &apiv2.Run{
			RunId:          run.RunId,
			DisplayName:    run.DisplayName,
			PipelineSource: &apiv2.Run_PipelineSpec{PipelineSpec: run.GetPipelineSpec()},
			RuntimeConfig:  run.RuntimeConfig,
			State:          run.State,
			Tasks:          []*apiv2.PipelineTask{},
		}

		// Find all tasks for this run
		for _, task := range m.tasks {
			if task.RunId == req.RunId {
				// Create a copy of the task to populate with artifacts
				populatedTask := m.hydrateTask(task)
				populatedRun.Tasks = append(populatedRun.Tasks, populatedTask)
			}
		}
		return populatedRun, nil
	}
	return nil, fmt.Errorf("run not found: %s", req.RunId)
}

func (m *MockAPI) ListRuns(_ context.Context, req *apiv2.ListRunsRequest) (*apiv2.ListRunsResponse, error) {
	runs := make([]*apiv2.Run, 0, len(m.runs))
	for _, run := range m.runs {
		populatedRun, err := m.GetRun(context.Background(), &apiv2.GetRunRequest{RunId: run.GetRunId()})
		if err != nil {
			return nil, err
		}
		runs = append(runs, populatedRun)
	}
	return &apiv2.ListRunsResponse{
		Runs:      runs,
		TotalSize: int32(len(runs)),
	}, nil
}

func (m *MockAPI) hydrateTask(task *apiv2.PipelineTask) *apiv2.PipelineTask {
	// Create a copy of the task to populate with artifacts
	populatedTask := proto.CloneOf(taskForWrite(task))
	if populatedTask.Inputs == nil {
		populatedTask.Inputs = &apiv2.PipelineTask_InputOutputs{}
	}
	if populatedTask.Outputs == nil {
		populatedTask.Outputs = &apiv2.PipelineTask_InputOutputs{}
	}

	type hydratedArtifact struct {
		artifact *apiv2.Artifact
		task     *apiv2.ArtifactTask
	}
	type groupKey struct {
		artifactKey  string
		ioType       apiv2.IOType
		producerTask string
		hasIteration bool
		iterationVal int64
	}
	makeKey := func(artifactTask *apiv2.ArtifactTask) groupKey {
		key := groupKey{
			artifactKey: artifactTask.GetKey(),
			ioType:      artifactTask.GetType(),
		}
		if producer := artifactTask.GetProducer(); producer != nil {
			key.producerTask = producer.GetTaskName()
			// Only split by iteration for ITERATOR_OUTPUT; ordinary outputs
			// consolidate all same-key artifacts into a single IOArtifact.
			if artifactTask.GetType() == apiv2.IOType_ITERATOR_OUTPUT && producer.Iteration != nil {
				key.hasIteration = true
				key.iterationVal = producer.GetIteration()
			}
		}
		return key
	}

	inputGrouped := make(map[groupKey][]hydratedArtifact)
	outputGrouped := make(map[groupKey][]hydratedArtifact)
	for _, artifactTask := range m.artifactTasks {
		if artifactTask.TaskId != task.TaskId {
			continue
		}
		artifact, exists := m.artifacts[artifactTask.ArtifactId]
		if !exists {
			continue
		}
		entry := hydratedArtifact{artifact: artifact, task: artifactTask}
		key := makeKey(artifactTask)
		switch artifactTask.Type {
		case apiv2.IOType_COMPONENT_INPUT,
			apiv2.IOType_ITERATOR_INPUT,
			apiv2.IOType_RUNTIME_VALUE_INPUT,
			apiv2.IOType_COMPONENT_DEFAULT_INPUT,
			apiv2.IOType_TASK_OUTPUT_INPUT,
			apiv2.IOType_COLLECTED_INPUTS,
			apiv2.IOType_ITERATOR_INPUT_RAW:
			inputGrouped[key] = append(inputGrouped[key], entry)
		case apiv2.IOType_OUTPUT,
			apiv2.IOType_ITERATOR_OUTPUT,
			apiv2.IOType_ONE_OF_OUTPUT,
			apiv2.IOType_TASK_FINAL_STATUS_OUTPUT:
			outputGrouped[key] = append(outputGrouped[key], entry)
		}
	}

	groupToIOArtifacts := func(grouped map[groupKey][]hydratedArtifact) []*apiv2.PipelineTask_InputOutputs_IOArtifact {
		if len(grouped) == 0 {
			return nil
		}
		keys := make([]groupKey, 0, len(grouped))
		for key := range grouped {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			left := keys[i]
			right := keys[j]
			if left.artifactKey != right.artifactKey {
				return left.artifactKey < right.artifactKey
			}
			if left.ioType != right.ioType {
				return left.ioType < right.ioType
			}
			if left.producerTask != right.producerTask {
				return left.producerTask < right.producerTask
			}
			if left.hasIteration != right.hasIteration {
				return !left.hasIteration && right.hasIteration
			}
			return left.iterationVal < right.iterationVal
		})
		out := make([]*apiv2.PipelineTask_InputOutputs_IOArtifact, 0, len(keys))
		for _, key := range keys {
			entries := grouped[key]
			artifacts := make([]*apiv2.Artifact, 0, len(entries))
			for _, entry := range entries {
				artifacts = append(artifacts, entry.artifact)
			}
			first := entries[0].task
			ioArtifact := &apiv2.PipelineTask_InputOutputs_IOArtifact{
				Artifacts:   artifacts,
				ArtifactKey: first.GetKey(),
				Type:        first.GetType(),
				Producer:    first.GetProducer(),
			}
			out = append(out, ioArtifact)
		}
		return out
	}

	populatedTask.Inputs.Artifacts = groupToIOArtifacts(inputGrouped)
	populatedTask.Outputs.Artifacts = groupToIOArtifacts(outputGrouped)

	return populatedTask
}

func taskIterationIndex(task *apiv2.PipelineTask) *int64 {
	if task == nil || task.GetTypeAttributes() == nil || task.GetTypeAttributes().IterationIndex == nil {
		return nil
	}
	return task.GetTypeAttributes().IterationIndex
}

func sameLogicalTaskIdentity(existingTask, candidateTask *apiv2.PipelineTask, runID string) bool {
	if existingTask == nil || candidateTask == nil {
		return false
	}
	if existingTask.GetRunId() != runID ||
		normalizedParentTaskID(existingTask) != normalizedParentTaskID(candidateTask) ||
		existingTask.GetScopePath() != candidateTask.GetScopePath() ||
		existingTask.GetName() != candidateTask.GetName() ||
		existingTask.GetType() != candidateTask.GetType() {
		return false
	}
	existingIterationIndex := taskIterationIndex(existingTask)
	candidateIterationIndex := taskIterationIndex(candidateTask)
	if existingIterationIndex == nil && candidateIterationIndex == nil {
		return true
	}
	if existingIterationIndex == nil || candidateIterationIndex == nil {
		return false
	}
	return *existingIterationIndex == *candidateIterationIndex
}

func normalizedParentTaskID(task *apiv2.PipelineTask) string {
	if task == nil {
		return ""
	}
	return task.GetParentTaskId()
}

func (m *MockAPI) CreateTask(_ context.Context, req *apiv2.CreateTaskRequest) (*apiv2.PipelineTask, error) {
	task := req.Task
	if task != nil && task.GetRunId() != "" && task.GetScopePath() != "" && task.GetName() != "" && task.GetType() != apiv2.PipelineTask_TASK_TYPE_UNSPECIFIED {
		for _, existingTask := range m.tasks {
			if sameLogicalTaskIdentity(existingTask, task, req.GetRunId()) {
				return existingTask, nil
			}
		}
	}
	if task.TaskId == "" {
		uuid, _ := uuid.NewRandom()
		task.TaskId = uuid.String()
	}
	m.tasks[task.TaskId] = task
	return task, nil
}

func (m *MockAPI) UpdateTask(_ context.Context, req *apiv2.UpdateTaskRequest) (*apiv2.PipelineTask, error) {
	if _, exists := m.tasks[req.TaskId]; !exists {
		return nil, fmt.Errorf("task not found: %s", req.TaskId)
	}
	task, err := mergeMockTaskUpdate(m.tasks[req.TaskId], req.Task)
	if err != nil {
		return nil, err
	}
	task.TaskId = req.TaskId
	m.tasks[req.TaskId] = task
	return m.hydrateTask(task), nil
}

func (m *MockAPI) UpdateTasksBulk(_ context.Context, req *apiv2.UpdateTasksBulkRequest) (*apiv2.UpdateTasksBulkResponse, error) {
	response := &apiv2.UpdateTasksBulkResponse{
		Tasks: make(map[string]*apiv2.PipelineTask),
	}

	for taskID, patch := range req.Tasks {
		if _, exists := m.tasks[taskID]; !exists {
			return nil, fmt.Errorf("task not found: %s", taskID)
		}
		task, err := mergeMockTaskUpdate(m.tasks[taskID], patch)
		if err != nil {
			return nil, err
		}
		task.TaskId = taskID
		m.tasks[taskID] = task
		response.Tasks[taskID] = m.hydrateTask(task)
	}

	return response, nil
}

// A task update patches only supplied fields. An I/O wrapper without
// parameters does not change stored parameters. Artifacts are linked separately.
func mergeMockTaskUpdate(existing, update *apiv2.PipelineTask) (*apiv2.PipelineTask, error) {
	task := proto.CloneOf(taskForWrite(existing))
	patch := proto.CloneOf(taskForWrite(update))
	var err error
	patch.Inputs, err = mergeMockParameters(task.Inputs, patch.Inputs)
	if err != nil {
		return nil, err
	}
	patch.Outputs, err = mergeMockParameters(task.Outputs, patch.Outputs)
	if err != nil {
		return nil, err
	}

	// Replace each supplied field. proto.Merge would append pods and
	// retain stale status fields when given an empty metadata message.
	fields := task.ProtoReflect()
	patch.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		fields.Set(field, value)
		return true
	})
	if patch.LifecycleMessage != nil && patch.GetLifecycleMessage() == "" {
		task.LifecycleMessage, task.LifecycleCategory = nil, nil
	}
	return task, nil
}

// Both messages are private clones. Replace existing keys in place so task
// reads remain deterministic, and append only newly supplied keys.
func mergeMockParameters(stored, patch *apiv2.PipelineTask_InputOutputs) (*apiv2.PipelineTask_InputOutputs, error) {
	if len(patch.GetParameters()) == 0 {
		return nil, nil
	}
	positions := make(map[string]int)
	merged := &apiv2.PipelineTask_InputOutputs{}
	for _, p := range append(stored.GetParameters(), patch.Parameters...) {
		key, err := util.TaskParameterMergeKey(p)
		if err != nil {
			return nil, err
		}
		if i, ok := positions[key]; ok {
			merged.Parameters[i] = p
		} else {
			positions[key] = len(merged.Parameters)
			merged.Parameters = append(merged.Parameters, p)
		}
	}
	return merged, nil
}

func (m *MockAPI) GetTask(_ context.Context, req *apiv2.GetTaskRequest) (*apiv2.PipelineTask, error) {
	if _, exists := m.tasks[req.TaskId]; exists {
		task := m.hydrateTask(m.tasks[req.TaskId])
		return task, nil
	}

	return nil, fmt.Errorf("task not found: %s", req.TaskId)
}

func (m *MockAPI) ListTasks(_ context.Context, req *apiv2.ListTasksRequest) (*apiv2.ListTasksResponse, error) {
	var tasks []*apiv2.PipelineTask

	var predicates []*apiv2.Predicate
	if req.GetFilter() != "" {
		raw := strings.TrimSpace(req.GetFilter())
		filter := &apiv2.Filter{}

		// First, try parsing as proto text format (matches filter.String()).
		if err := prototext.Unmarshal([]byte(raw), filter); err != nil {
			// Fallback to JSON. Support raw array of predicates by wrapping.
			if len(raw) > 0 && raw[0] == '[' {
				raw = `{"predicates":` + raw + `}`
			}
			if jerr := protojson.Unmarshal([]byte(raw), filter); jerr != nil {
				return nil, fmt.Errorf("failed to parse filter; textproto error: %v; json error: %v", err, jerr)
			}
		}
		predicates = filter.GetPredicates()
	}

	// Filter by run ID and optional parent task ID. When both are set, require both.
	runID := req.GetRunId()
	parentID := req.GetParentId()
	for _, task := range m.tasks {
		if runID != "" && task.RunId != runID {
			continue
		}
		if parentID != "" && (task.ParentTaskId == nil || *task.ParentTaskId != parentID) {
			continue
		}
		tasks = append(tasks, task)
	}

	// Just handle cache case for now
	if len(predicates) == 2 {
		var statusPredicate *apiv2.Predicate
		var fingerprintPredicate *apiv2.Predicate

		switch {
		case predicates[0].Key == "status" && predicates[1].Key == "cache_fingerprint":
			statusPredicate = predicates[0]
			fingerprintPredicate = predicates[1]
		case predicates[1].Key == "status" && predicates[0].Key == "cache_fingerprint":
			statusPredicate = predicates[1]
			fingerprintPredicate = predicates[0]
		default:
			return nil, fmt.Errorf("only cache filter supported in mock library: %s", req.GetFilter())
		}

		var filtered []*apiv2.PipelineTask
		status := statusPredicate.GetIntValue()
		fingerprint := fingerprintPredicate.GetStringValue()
		for _, t := range tasks {
			if int32(t.GetState().Number()) == status && t.GetCacheFingerprint() == fingerprint {
				filtered = append(filtered, t)
			}

		}
		tasks = filtered
	}

	sort.SliceStable(tasks, func(i, j int) bool {
		return tasks[i].GetTaskId() < tasks[j].GetTaskId()
	})

	totalSize := int32(len(tasks))
	start := 0
	if req.GetPageToken() != "" {
		tokenIndex, err := strconv.Atoi(req.GetPageToken())
		if err != nil {
			return nil, fmt.Errorf("invalid page token %q: %w", req.GetPageToken(), err)
		}
		start = tokenIndex
		if start < 0 {
			start = 0
		}
		if start > len(tasks) {
			start = len(tasks)
		}
	}

	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = len(tasks) - start
	}
	end := start + pageSize
	if end > len(tasks) {
		end = len(tasks)
	}

	page := tasks[start:end]
	var hydratedTasks []*apiv2.PipelineTask
	for _, task := range page {
		hydratedTasks = append(hydratedTasks, m.hydrateTask(task))
	}

	nextPageToken := ""
	if end < len(tasks) {
		nextPageToken = strconv.Itoa(end)
	}

	return &apiv2.ListTasksResponse{
		Tasks:         hydratedTasks,
		TotalSize:     totalSize,
		NextPageToken: nextPageToken,
	}, nil
}

func (m *MockAPI) FindCachedTask(_ context.Context, req *apiv2.FindCachedTaskRequest) (*apiv2.FindCachedTaskResponse, error) {
	var matchedTask *apiv2.PipelineTask
	for _, task := range m.tasks {
		if task.GetCacheFingerprint() != req.GetCacheFingerprint() {
			continue
		}
		if task.GetState() != apiv2.PipelineTask_SUCCEEDED {
			continue
		}
		if matchedTask == nil || task.GetCreateTime().GetSeconds() > matchedTask.GetCreateTime().GetSeconds() {
			matchedTask = task
		}
	}
	if matchedTask == nil {
		return &apiv2.FindCachedTaskResponse{}, nil
	}
	return &apiv2.FindCachedTaskResponse{Task: m.hydrateTask(matchedTask)}, nil
}

func (m *MockAPI) CreateArtifact(_ context.Context, req *apiv2.CreateArtifactRequest) (*apiv2.Artifact, error) {
	artifact := req.Artifact
	if req.GetReuseIfExists() {
		for _, existing := range m.artifacts {
			if mockArtifactsEqualForReuse(artifact, existing) {
				taskName := ""
				if task, exists := m.tasks[req.TaskId]; exists && task != nil {
					taskName = task.Name
				}
				outputType := util.OutputIOTypeForIteration(req.IterationIndex)
				for _, existingLink := range m.artifactTasks {
					if existingLink.GetArtifactId() == existing.ArtifactId &&
						existingLink.GetTaskId() == req.TaskId &&
						existingLink.GetKey() == req.ProducerKey &&
						existingLink.GetType() == outputType &&
						mockIterationEqual(existingLink.GetProducer(), req.IterationIndex) {
						return existing, nil
					}
				}
				artifactTask := &apiv2.ArtifactTask{
					ArtifactId: existing.ArtifactId,
					TaskId:     req.TaskId,
					RunId:      req.RunId,
					Type:       outputType,
					Key:        req.ProducerKey,
					Producer: &apiv2.IOProducer{
						TaskName: taskName,
					},
				}
				if req.IterationIndex != nil {
					artifactTask.Producer.Iteration = req.IterationIndex
				}
				if artifactTask.Id == "" {
					id, _ := uuid.NewRandom()
					artifactTask.Id = id.String()
				}
				m.artifactTasks[artifactTask.Id] = artifactTask
				return existing, nil
			}
		}
	}

	if replayed, err := m.replayedArtifact(req); replayed != nil || err != nil {
		return replayed, err
	}
	if artifact.ArtifactId == "" {
		id, _ := uuid.NewRandom()
		artifact.ArtifactId = id.String()
	}
	m.artifacts[artifact.ArtifactId] = artifact
	m.rememberArtifactWrite(req, artifact.ArtifactId)

	taskName := ""
	if task, exists := m.tasks[req.TaskId]; exists && task != nil {
		taskName = task.Name
	}
	artifactTask := &apiv2.ArtifactTask{
		ArtifactId: artifact.ArtifactId,
		TaskId:     req.TaskId,
		RunId:      req.RunId,
		Type:       util.OutputIOTypeForIteration(req.IterationIndex),
		Key:        req.ProducerKey,
		Producer: &apiv2.IOProducer{
			TaskName: taskName,
		},
	}
	if req.IterationIndex != nil {
		artifactTask.Producer.Iteration = req.IterationIndex
	}
	if artifactTask.Id == "" {
		id, _ := uuid.NewRandom()
		artifactTask.Id = id.String()
	}
	m.artifactTasks[artifactTask.Id] = artifactTask

	return artifact, nil
}

func mockIterationEqual(producer *apiv2.IOProducer, iterationIndex *int64) bool {
	var existing *int64
	if producer != nil {
		existing = producer.Iteration
	}
	if existing == nil && iterationIndex == nil {
		return true
	}
	if existing == nil || iterationIndex == nil {
		return false
	}
	return *existing == *iterationIndex
}

func mockArtifactsEqualForReuse(left, right *apiv2.Artifact) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.GetNamespace() != right.GetNamespace() {
		return false
	}
	if left.GetType() != right.GetType() {
		return false
	}
	if left.GetUri() != right.GetUri() {
		return false
	}
	if left.GetName() != right.GetName() {
		return false
	}
	if left.GetDescription() != right.GetDescription() {
		return false
	}
	leftMetadata := left.GetMetadata()
	rightMetadata := right.GetMetadata()
	if len(leftMetadata) != len(rightMetadata) {
		return false
	}
	for key, leftValue := range leftMetadata {
		rightValue, exists := rightMetadata[key]
		if !exists || !proto.Equal(leftValue, rightValue) {
			return false
		}
	}
	return true
}

func (m *MockAPI) CreateArtifactsBulk(_ context.Context, req *apiv2.CreateArtifactsBulkRequest) (*apiv2.CreateArtifactsBulkResponse, error) {
	response := &apiv2.CreateArtifactsBulkResponse{
		Artifacts: make([]*apiv2.Artifact, 0, len(req.Artifacts)),
	}

	for _, artifactReq := range req.Artifacts {
		replayed, err := m.replayedArtifact(artifactReq)
		if err != nil {
			return nil, err
		}
		if replayed != nil {
			response.Artifacts = append(response.Artifacts, replayed)
			continue
		}
		artifact := artifactReq.Artifact
		if artifact.ArtifactId == "" {
			uuid, _ := uuid.NewRandom()
			artifact.ArtifactId = uuid.String()
		}
		m.artifacts[artifact.ArtifactId] = artifact
		m.rememberArtifactWrite(artifactReq, artifact.ArtifactId)

		taskName := ""
		if task, exists := m.tasks[artifactReq.TaskId]; exists && task != nil {
			taskName = task.Name
		}
		artifactTask := &apiv2.ArtifactTask{
			ArtifactId: artifact.ArtifactId,
			TaskId:     artifactReq.TaskId,
			RunId:      artifactReq.RunId,
			Type:       util.OutputIOTypeForIteration(artifactReq.IterationIndex),
			Key:        artifactReq.ProducerKey,
			Producer: &apiv2.IOProducer{
				TaskName: taskName,
			},
		}
		if artifactReq.IterationIndex != nil {
			artifactTask.Producer.Iteration = artifactReq.IterationIndex
		}
		if artifactTask.Id == "" {
			uuid, _ := uuid.NewRandom()
			artifactTask.Id = uuid.String()
		}
		m.artifactTasks[artifactTask.Id] = artifactTask

		response.Artifacts = append(response.Artifacts, artifact)
	}

	return response, nil
}

func (m *MockAPI) ListArtifactTasks(_ context.Context, _ *apiv2.ListArtifactTasksRequest) (*apiv2.ListArtifactTasksResponse, error) {
	var artifactTasks []*apiv2.ArtifactTask
	for _, at := range m.artifactTasks {
		artifactTasks = append(artifactTasks, at)
	}
	return &apiv2.ListArtifactTasksResponse{
		ArtifactTasks: artifactTasks,
		TotalSize:     int32(len(artifactTasks)),
	}, nil
}

func (m *MockAPI) ListArtifactsByURI(_ context.Context, uri string, namespace string) ([]*apiv2.Artifact, error) {
	var artifacts []*apiv2.Artifact
	for _, artifact := range m.artifacts {
		if artifact.GetUri() == uri && artifact.GetNamespace() == namespace {
			artifacts = append(artifacts, artifact)
		}
	}
	return artifacts, nil
}

func (m *MockAPI) CreateArtifactTask(_ context.Context, req *apiv2.CreateArtifactTaskRequest) (*apiv2.ArtifactTask, error) {
	artifactTask := req.ArtifactTask
	if artifactTask.Id == "" {
		uuid, _ := uuid.NewRandom()
		artifactTask.Id = uuid.String()
	}
	m.artifactTasks[artifactTask.Id] = artifactTask
	return artifactTask, nil
}

func (m *MockAPI) CreateArtifactTasks(_ context.Context, req *apiv2.CreateArtifactTasksBulkRequest) (*apiv2.CreateArtifactTasksBulkResponse, error) {
	var createdTasks []*apiv2.ArtifactTask
	for _, at := range req.ArtifactTasks {
		if at.Id == "" {
			uuid, _ := uuid.NewRandom()
			at.Id = uuid.String()
		}
		m.artifactTasks[at.Id] = at
		createdTasks = append(createdTasks, at)
	}
	return &apiv2.CreateArtifactTasksBulkResponse{
		ArtifactTasks: createdTasks,
	}, nil
}

func (m *MockAPI) GetPipelineVersion(_ context.Context, req *apiv2.GetPipelineVersionRequest) (*apiv2.PipelineVersion, error) {
	key := req.PipelineId + ":" + req.PipelineVersionId
	if pv, exists := m.pipelineVersions[key]; exists {
		return pv, nil
	}
	return nil, fmt.Errorf("pipeline version not found: %s", key)
}

func (m *MockAPI) FetchPipelineSpecFromRun(_ context.Context, run *apiv2.Run) (*structpb.Struct, error) {
	var pipelineSpecStruct *structpb.Struct
	switch {
	case run.GetPipelineSpec() != nil:
		pipelineSpecStruct = run.GetPipelineSpec()
	case run.GetPipelineVersionReference() != nil:
		pvr := run.GetPipelineVersionReference()
		pipeline, err := m.GetPipelineVersion(context.Background(), &apiv2.GetPipelineVersionRequest{
			PipelineId:        pvr.GetPipelineId(),
			PipelineVersionId: pvr.GetPipelineVersionId(),
		})
		if err != nil {
			return nil, err
		}
		pipelineSpecStruct = pipeline.GetPipelineSpec()
	default:
		return nil, fmt.Errorf("pipeline spec is not set")
	}
	if pipelineSpecStruct == nil {
		return nil, fmt.Errorf("pipeline spec is nil")
	}
	return pipelineSpecStruct, nil
}

// SetTask replaces a stored task for tests that simulate an out-of-band
// change, such as a retry reset. UpdateTask preserves omitted fields.
func (m *MockAPI) SetTask(task *apiv2.PipelineTask) {
	m.tasks[task.GetTaskId()] = proto.CloneOf(taskForWrite(task))
}

// AddRun adds a run to the mock for testing
func (m *MockAPI) AddRun(run *apiv2.Run) {
	if run.RunId == "" {
		uuid, _ := uuid.NewRandom()
		run.RunId = uuid.String()
	}
	m.runs[run.RunId] = run
}

// AddPipelineVersion adds a pipeline version to the mock for testing
func (m *MockAPI) AddPipelineVersion(pipelineID, versionID string, version *apiv2.PipelineVersion) {
	key := pipelineID + ":" + versionID
	m.pipelineVersions[key] = version
}

func (m *MockAPI) UpdateStatuses(ctx context.Context, run *apiv2.Run, pipelineSpec *structpb.Struct, currentTask *apiv2.PipelineTask) error {
	return updateStatuses(ctx, run, m, pipelineSpec, currentTask)
}
