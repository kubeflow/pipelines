// Copyright 2025 The Kubeflow Authors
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

package server

import (
	"context"
	"strings"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"google.golang.org/protobuf/encoding/protojson"
	authorizationv1 "k8s.io/api/authorization/v1"
)

type ArtifactServer struct {
	*BaseRunServer
	apiv2.UnimplementedArtifactServiceServer
}

// NewArtifactServer creates a new ArtifactServer.
func NewArtifactServer(resourceManager *resource.ResourceManager) *ArtifactServer {
	return &ArtifactServer{BaseRunServer: &BaseRunServer{
		resourceManager: resourceManager, options: &RunServerOptions{},
	}}
}

// CreateArtifact creates a new artifact.
func (s *ArtifactServer) CreateArtifact(ctx context.Context, request *apiv2.CreateArtifactRequest) (*apiv2.Artifact, error) {
	err := s.validateCreateArtifactRequest(request)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create artifact due to validation error")
	}

	// Extract namespace for authorization
	namespace := s.resourceManager.ReplaceNamespace(request.GetArtifact().GetNamespace())

	// Bind TokenReview to the request run before namespace-scoped artifact auth so
	// run-scoped projected runtime tokens can create artifacts for their run.
	ctx = auth.WithRequestedRunID(ctx, request.GetRunId())

	// Check authorization - artifacts are accessible if user can access runs in the namespace
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Verb:      common.RbacResourceVerbCreate,
	}
	if err = s.canAccessArtifacts(ctx, "", resourceAttributes); err != nil {
		return nil, util.Wrap(err, "Failed to authorize the request")
	}

	task, err := s.resourceManager.GetTaskSummary(request.GetTaskId())
	if err != nil {
		return nil, util.Wrap(err, "Failed to get task")
	}
	modelArtifact, modelAT, err := s.prepareArtifact(ctx, request, task, namespace, nil)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create artifact")
	}

	if request.GetReuseIfExists() && request.GetOperationId() != "" {
		return nil, util.NewInvalidInputError(
			"reuse_if_exists cannot be combined with operation_id",
		)
	}
	if err := validateOperationID(request.GetOperationId()); err != nil {
		return nil, err
	}

	var artifact *model.Artifact
	if request.GetReuseIfExists() {
		artifact, _, err = s.resourceManager.FindOrCreateArtifactWithTask(modelArtifact, modelAT)
	} else {
		artifact, _, err = s.resourceManager.CreateArtifactWithTask(
			modelArtifact,
			modelAT,
			request.GetOperationId(),
		)
	}

	if err != nil {
		return nil, util.Wrap(err, "Failed to create artifact and artifact-task")
	}

	return toAPIArtifact(artifact)
}

// CreateArtifactsBulk creates multiple artifacts in bulk.
func (s *ArtifactServer) CreateArtifactsBulk(ctx context.Context, request *apiv2.CreateArtifactsBulkRequest) (*apiv2.CreateArtifactsBulkResponse, error) {
	if request == nil || len(request.GetArtifacts()) == 0 {
		return nil, util.NewInvalidInputError("CreateArtifactsBulkRequest must contain at least one artifact")
	}

	bulkNamespace := ""
	taskIDs := make([]string, 0, len(request.GetArtifacts()))
	for i, artifactReq := range request.GetArtifacts() {
		err := s.validateCreateArtifactRequest(artifactReq)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to create artifact %d due to validation error", i)
		}

		taskIDs = append(taskIDs, artifactReq.GetTaskId())
		namespace := s.resourceManager.ReplaceNamespace(artifactReq.GetArtifact().GetNamespace())
		if bulkNamespace == "" {
			bulkNamespace = namespace
			continue
		}
		if namespace != bulkNamespace {
			return nil, util.NewInvalidInputError(
				"CreateArtifactsBulkRequest must use a single namespace: expected %s, got %s",
				bulkNamespace,
				namespace,
			)
		}
	}

	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: bulkNamespace,
		Verb:      common.RbacResourceVerbCreate,
	}
	ctx = auth.WithRequestedRunID(ctx, singleRunIDFromCreateArtifactRequests(request.GetArtifacts()))
	if err := s.canAccessArtifacts(ctx, "", resourceAttributes); err != nil {
		return nil, util.Wrap(err, "Failed to authorize the request")
	}

	tasks, err := s.resourceManager.GetTasksByIDs(taskIDs)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get tasks")
	}
	modelArtifacts := make([]*model.Artifact, 0, len(request.GetArtifacts()))
	modelArtifactTasks := make([]*model.ArtifactTask, 0, len(request.GetArtifacts()))
	operationIDs := make([]string, 0, len(request.GetArtifacts()))
	authorizedRuns := make(map[string]bool)

	// Validate and create each artifact
	for i, artifactReq := range request.GetArtifacts() {
		if artifactReq.GetReuseIfExists() {
			return nil, util.NewInvalidInputError(
				"CreateArtifactsBulk does not support reuse_if_exists; use CreateArtifact for find-or-create",
			)
		}
		if err := validateOperationID(artifactReq.GetOperationId()); err != nil {
			return nil, util.Wrapf(err, "Invalid artifact request %d", i)
		}

		task := tasks[artifactReq.GetTaskId()]
		modelArtifact, modelAT, err := s.prepareArtifact(ctx, artifactReq, task, bulkNamespace, authorizedRuns)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to create artifact %d", i)
		}
		modelArtifacts = append(modelArtifacts, modelArtifact)
		modelArtifactTasks = append(modelArtifactTasks, modelAT)
		operationIDs = append(operationIDs, artifactReq.GetOperationId())
	}

	createdArtifacts, _, err := s.resourceManager.CreateArtifactsWithTasks(
		modelArtifacts,
		modelArtifactTasks,
		operationIDs,
	)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create artifacts and artifact-tasks")
	}

	response := &apiv2.CreateArtifactsBulkResponse{
		Artifacts: make([]*apiv2.Artifact, 0, len(createdArtifacts)),
	}
	for i, artifact := range createdArtifacts {
		apiArtifact, err := toAPIArtifact(artifact)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to convert artifact %d to API", i)
		}
		response.Artifacts = append(response.Artifacts, apiArtifact)
	}

	return response, nil
}

// The namespace is fixed for the entire request. Check each task, but only
// look up and authorize its owning run once, even for a batch of artifacts.
func (s *ArtifactServer) prepareArtifact(ctx context.Context, request *apiv2.CreateArtifactRequest, task *model.Task, namespace string, authorizedRuns map[string]bool) (*model.Artifact, *model.ArtifactTask, error) {
	if task == nil {
		return nil, nil, util.NewResourceNotFoundError("task", request.GetTaskId())
	}
	if task.RunUUID != request.GetRunId() {
		return nil, nil, util.NewInvalidInputError("Task ID does not belong to this Run ID")
	}
	if _, err := artifactTaskNamespace(task, namespace); err != nil {
		return nil, nil, err
	}
	if !authorizedRuns[task.RunUUID] {
		if err := s.authorizeArtifactRun(ctx, task.RunUUID, namespace); err != nil {
			return nil, nil, util.Wrap(err, "Failed to authorize access to the task run")
		}
		if authorizedRuns != nil {
			authorizedRuns[task.RunUUID] = true
		}
	}

	artifact, err := toModelArtifact(request.GetArtifact())
	if err != nil {
		return nil, nil, err
	}
	artifact.Namespace = namespace
	link, err := toModelArtifactTask(&apiv2.ArtifactTask{
		TaskId: task.UUID, RunId: task.RunUUID,
		Type:     util.OutputIOTypeForIteration(request.IterationIndex),
		Producer: &apiv2.IOProducer{TaskName: task.Name, Iteration: request.IterationIndex},
		Key:      request.GetProducerKey(),
	})
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to convert artifact_task")
	}
	return artifact, link, nil
}

// A legacy task with no namespace inherits its run's namespace. The run
// itself must match the artifact namespace before the write is allowed.
func artifactTaskNamespace(task *model.Task, namespace string) (string, error) {
	if !common.IsMultiUserMode() {
		return task.Namespace, nil
	}
	if namespace == "" || task.Namespace != "" && task.Namespace != namespace {
		return "", util.NewInvalidInputError("artifact, task, and run must be in the same namespace")
	}
	return namespace, nil
}

func (s *ArtifactServer) authorizeArtifactRun(ctx context.Context, runID, namespace string) error {
	if !common.IsMultiUserMode() {
		return nil
	}
	run, err := s.resourceManager.GetRunWithoutTasks(ctx, runID)
	if err != nil {
		return util.Wrap(err, "Failed to get run for artifact-task namespace validation")
	}
	if run.Namespace != namespace {
		return util.NewInvalidInputError("artifact, task, and run must be in the same namespace")
	}
	return s.authorizeRunScope(ctx, runID, &authorizationv1.ResourceAttributes{
		Namespace: run.Namespace, Name: run.K8SName, Verb: common.RbacResourceVerbUpdate,
	})
}

// GetArtifact finds a specific artifact by ID.
func (s *ArtifactServer) GetArtifact(ctx context.Context, request *apiv2.GetArtifactRequest) (*apiv2.Artifact, error) {
	artifactID := request.GetArtifactId()
	if artifactID == "" {
		return nil, util.NewInvalidInputError("Artifact ID is required")
	}

	artifact, err := s.resourceManager.GetArtifact(artifactID)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get artifact")
	}

	// Check authorization using the artifact's namespace
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: artifact.Namespace,
		Verb:      common.RbacResourceVerbGet,
	}
	if err = s.canAccessArtifacts(ctx, artifactID, resourceAttributes); err != nil {
		return nil, util.Wrap(err, "Failed to authorize the request")
	}

	return toAPIArtifact(artifact)
}

// ListArtifacts finds all artifacts within the specified namespace.
func (s *ArtifactServer) ListArtifacts(ctx context.Context, request *apiv2.ListArtifactRequest) (*apiv2.ListArtifactResponse, error) {
	// Handle namespace and authorization
	namespace := s.resourceManager.ReplaceNamespace(request.GetNamespace())

	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Verb:      common.RbacResourceVerbList,
	}
	if err := s.canAccessArtifacts(ctx, "", resourceAttributes); err != nil {
		return nil, util.Wrap(err, "Failed to authorize the request")
	}

	// Fast path for exact URI lookups (used by importer matching): avoid the
	// paginated ListArtifacts + COUNT path for a single equality predicate.
	if uri, ok := exactURIEqualsFilter(request.GetFilter()); ok {
		artifacts, err := s.resourceManager.GetArtifactsByURI(namespace, uri)
		if err != nil {
			return nil, util.Wrap(err, "Get artifacts by URI failed")
		}
		return &apiv2.ListArtifactResponse{
			Artifacts: toAPIArtifacts(artifacts),
			TotalSize: int32(len(artifacts)),
		}, nil
	}

	opts, err := validatedListOptions(&model.Artifact{}, request.PageToken, int(request.PageSize), request.SortBy, request.Filter)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create list options")
	}

	filterContext, err := validateFilterV2Artifact(namespace)
	if err != nil {
		return nil, util.Wrap(err, "Validating filter failed")
	}

	artifacts, totalSize, nextPageToken, err := s.resourceManager.ListArtifacts([]*model.FilterContext{filterContext}, opts)
	if err != nil {
		return nil, util.Wrap(err, "List artifacts failed")
	}

	return &apiv2.ListArtifactResponse{
		Artifacts:     toAPIArtifacts(artifacts),
		TotalSize:     int32(totalSize),
		NextPageToken: nextPageToken,
	}, nil
}

// exactURIEqualsFilter returns the URI when filterSpec is solely an EQUALS
// predicate on the uri field; otherwise ok is false.
func exactURIEqualsFilter(filterSpec string) (string, bool) {
	if filterSpec == "" {
		return "", false
	}
	filter := &apiv2.Filter{}
	if err := protojson.Unmarshal([]byte(filterSpec), filter); err != nil {
		return "", false
	}
	if len(filter.GetPredicates()) != 1 {
		return "", false
	}
	predicate := filter.GetPredicates()[0]
	if predicate.GetKey() != "uri" || predicate.GetOperation() != apiv2.Predicate_EQUALS {
		return "", false
	}
	uri := predicate.GetStringValue()
	if uri == "" {
		return "", false
	}
	return uri, true
}

// CreateArtifactTask creates an artifact-task relationship.
func (s *ArtifactServer) CreateArtifactTask(ctx context.Context, request *apiv2.CreateArtifactTaskRequest) (*apiv2.ArtifactTask, error) {
	if request == nil || request.GetArtifactTask() == nil {
		return nil, util.NewInvalidInputError("CreateArtifactTaskRequest and artifact_task are required")
	}
	links, err := s.prepareArtifactTaskWrites(ctx, []*apiv2.ArtifactTask{request.GetArtifactTask()})
	if err != nil {
		return nil, err
	}
	created, err := s.resourceManager.CreateArtifactTask(links[0])
	if err != nil {
		return nil, util.Wrap(err, "Failed to create artifact-task")
	}
	return toAPIArtifactTask(created), nil
}

// ListArtifactTasks lists artifact-task relationships.
func (s *ArtifactServer) ListArtifactTasks(ctx context.Context, request *apiv2.ListArtifactTasksRequest) (*apiv2.ListArtifactTasksResponse, error) {
	opts, err := validatedListOptions(&model.ArtifactTask{}, request.PageToken, int(request.PageSize), request.SortBy, request.Filter)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create list options")
	}

	// Reject empty-string filter elements before auth. Empty IDs would otherwise
	// skip authorization and collapse into an unscoped store query.
	if err = validateNonEmptyIDFilters(request.TaskIds, "task_ids"); err != nil {
		return nil, err
	}
	if err = validateNonEmptyIDFilters(request.RunIds, "run_ids"); err != nil {
		return nil, err
	}
	if err = validateNonEmptyIDFilters(request.ArtifactIds, "artifact_ids"); err != nil {
		return nil, err
	}

	// Authorization check - we need to verify access to the runs/namespaces involved
	// For now, require at least one filter to determine namespace context
	if len(request.TaskIds) == 0 && len(request.RunIds) == 0 && len(request.ArtifactIds) == 0 {
		return nil, util.NewInvalidInputError("At least one filter (task_ids, run_ids, or artifact_ids) is required")
	}

	// Check authorization based on provided filters
	err = s.authorizeArtifactTaskAccess(ctx, request.TaskIds, request.RunIds, request.ArtifactIds)
	if err != nil {
		return nil, util.Wrap(err, "Failed to authorize the request")
	}

	filterContexts, err := validateFilterV2ArtifactTask(request.TaskIds, request.RunIds, request.ArtifactIds)
	if err != nil {
		return nil, util.Wrap(err, "Validating filter failed")
	}

	// Convert IOType from proto to model if provided
	var ioType *model.IOType
	if request.Type != apiv2.IOType_UNSPECIFIED {
		modelIOType := model.IOType(request.Type)
		ioType = &modelIOType
	}

	artifactTasks, totalSize, nextPageToken, err := s.resourceManager.ListArtifactTasks(filterContexts, ioType, opts)
	if err != nil {
		return nil, util.Wrap(err, "List artifact tasks failed")
	}

	return &apiv2.ListArtifactTasksResponse{
		ArtifactTasks: toAPIArtifactTasks(artifactTasks),
		TotalSize:     int32(totalSize),
		NextPageToken: nextPageToken,
	}, nil
}

// CreateArtifactTasksBulk creates multiple artifact-task relationships in bulk.
func (s *ArtifactServer) CreateArtifactTasksBulk(ctx context.Context, request *apiv2.CreateArtifactTasksBulkRequest) (*apiv2.CreateArtifactTasksBulkResponse, error) {
	if request == nil || len(request.GetArtifactTasks()) == 0 {
		return nil, util.NewInvalidInputError("CreateArtifactTasksBulkRequest must contain at least one artifact task")
	}

	modelArtifactTasks, err := s.prepareArtifactTaskWrites(ctx, request.GetArtifactTasks())
	if err != nil {
		return nil, err
	}
	// Create all artifact tasks in bulk
	createdArtifactTasks, err := s.resourceManager.CreateArtifactTasks(modelArtifactTasks)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create artifact-tasks in bulk")
	}

	return &apiv2.CreateArtifactTasksBulkResponse{
		ArtifactTasks: toAPIArtifactTasks(createdArtifactTasks),
	}, nil
}

// prepareArtifactTaskWrites uses ownership summaries to authorize a single
// run without fetching artifact payloads, even for a one-link request.
func (s *ArtifactServer) prepareArtifactTaskWrites(ctx context.Context, links []*apiv2.ArtifactTask) ([]*model.ArtifactTask, error) {
	taskIDs := make([]string, 0, len(links))
	artifactIDs := make([]string, 0, len(links))
	bulkRunID := links[0].GetRunId()
	for _, apiAT := range links {
		if apiAT.GetArtifactId() == "" {
			return nil, util.NewInvalidInputError("artifact_task.artifact_id is required")
		}
		if apiAT.GetTaskId() == "" {
			return nil, util.NewInvalidInputError("artifact_task.task_id is required")
		}
		if apiAT.GetRunId() == "" {
			return nil, util.NewInvalidInputError("artifact_task.run_id is required")
		}
		if apiAT.GetType() == apiv2.IOType_UNSPECIFIED {
			return nil, util.NewInvalidInputError("artifact_task.type is required")
		}
		if apiAT.GetProducer() == nil {
			return nil, util.NewInvalidInputError("artifact_task.producer is required")
		}
		if apiAT.GetKey() == "" {
			return nil, util.NewInvalidInputError("artifact_task.key is required")
		}

		if apiAT.GetRunId() != bulkRunID {
			return nil, util.NewInvalidInputError("CreateArtifactTasksBulkRequest must use a single run_id")
		}
		taskIDs = append(taskIDs, apiAT.GetTaskId())
		artifactIDs = append(artifactIDs, apiAT.GetArtifactId())
	}

	tasks, err := s.resourceManager.GetTasksByIDs(taskIDs)
	if err != nil {
		return nil, err
	}
	artifacts, err := s.resourceManager.GetArtifactsByIDs(artifactIDs)
	if err != nil {
		return nil, err
	}

	var bulkNamespace string
	modelArtifactTasks := make([]*model.ArtifactTask, 0, len(links))
	for _, apiAT := range links {
		task := tasks[apiAT.GetTaskId()]
		if task == nil {
			return nil, util.NewResourceNotFoundError("task", apiAT.GetTaskId())
		}
		if task.RunUUID != bulkRunID {
			return nil, util.NewInvalidInputError("artifact_task.run_id must match the task's run_id")
		}
		artifact := artifacts[apiAT.GetArtifactId()]
		if artifact == nil {
			return nil, util.NewResourceNotFoundError("artifact", apiAT.GetArtifactId())
		}
		taskNamespace, err := artifactTaskNamespace(task, artifact.Namespace)
		if err != nil {
			return nil, err
		}
		if bulkNamespace == "" {
			bulkNamespace = taskNamespace
		} else if taskNamespace != bulkNamespace {
			return nil, util.NewInvalidInputError("CreateArtifactTasksBulkRequest must use a single namespace")
		}
		modelAT, err := toModelArtifactTask(apiAT)
		if err != nil {
			return nil, util.Wrap(err, "Failed to convert artifact_task")
		}
		modelAT.RunUUID = task.RunUUID
		modelArtifactTasks = append(modelArtifactTasks, modelAT)
	}

	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: bulkNamespace,
		Verb:      common.RbacResourceVerbCreate,
	}
	ctx = auth.WithRequestedRunID(ctx, bulkRunID)
	if err := s.canAccessArtifacts(ctx, "", resourceAttributes); err != nil {
		return nil, util.Wrap(err, "Failed to authorize the request")
	}
	if err := s.authorizeArtifactRun(ctx, bulkRunID, bulkNamespace); err != nil {
		return nil, util.Wrap(err, "Failed to authorize the request")
	}

	return modelArtifactTasks, nil
}

// Authorization helper functions

func singleRunIDFromCreateArtifactRequests(requests []*apiv2.CreateArtifactRequest) string {
	if len(requests) == 0 {
		return ""
	}
	runID := requests[0].GetRunId()
	for _, request := range requests[1:] {
		if request.GetRunId() != runID {
			return ""
		}
	}
	return runID
}

func (s *ArtifactServer) canAccessArtifacts(ctx context.Context, artifactID string, resourceAttributes *authorizationv1.ResourceAttributes) error {
	if !common.IsMultiUserMode() {
		// Skip authz if not multi-user mode.
		return nil
	}

	if artifactID != "" {
		artifact, err := s.resourceManager.GetArtifact(artifactID)
		if err != nil {
			return util.Wrapf(err, "Failed to authorize with the artifact ID %v", artifactID)
		}
		if s.resourceManager.IsEmptyNamespace(artifact.Namespace) {
			return util.NewInvalidInputError("artifact %v has an empty namespace", artifactID)
		}
		resourceAttributes.Namespace = artifact.Namespace
	}

	if s.resourceManager.IsEmptyNamespace(resourceAttributes.Namespace) {
		return util.NewInvalidInputError("A resource cannot have an empty namespace in multi-user mode")
	}

	resourceAttributes.Group = common.RbacPipelinesGroup
	resourceAttributes.Version = common.RbacPipelinesVersion
	resourceAttributes.Resource = common.RbacResourceTypeArtifacts
	err := s.resourceManager.IsAuthorized(ctx, resourceAttributes)
	if err != nil {
		return util.Wrapf(err, "Failed to access resource. Check if you have access to namespace %s", resourceAttributes.Namespace)
	}
	if runID, ok := auth.RequestedRunIDFromContext(ctx); ok {
		if err := auth.EnforceAuthenticatedRunScope(ctx, runID); err != nil {
			return util.Wrapf(err, "Failed to access artifacts for run %s", runID)
		}
	}
	return nil
}

// authorizeArtifactTaskAccess authorizes access to artifact-task relationships
// by performing bulk database lookups for tasks and artifacts and aggregating
// checks across unique runs and namespaces.
func (s *ArtifactServer) authorizeArtifactTaskAccess(ctx context.Context, taskIDs, runIDs, artifactIDs []string) error {
	authorizedRunIDs := make(map[string]struct{})
	authorizedNamespaces := make(map[string]struct{})

	authorizeRunID := func(taskID, runID string) error {
		if !common.IsMultiUserMode() {
			return nil
		}
		if runID == "" {
			if taskID != "" {
				return util.NewInvalidInputError("task %v has an empty run ID in multi-user mode", taskID)
			}
			return util.NewInvalidInputError("a task cannot have an empty run ID in multi-user mode")
		}
		if _, ok := authorizedRunIDs[runID]; ok {
			return nil
		}
		resourceAttributes := &authorizationv1.ResourceAttributes{
			Verb: common.RbacResourceVerbGet,
		}
		if err := s.canAccessRun(ctx, runID, resourceAttributes); err != nil {
			return err
		}
		authorizedRunIDs[runID] = struct{}{}
		return nil
	}

	authorizeNamespace := func(artifactID, namespace string) error {
		if !common.IsMultiUserMode() {
			return nil
		}
		if s.resourceManager.IsEmptyNamespace(namespace) {
			return util.NewInvalidInputError("artifact %v has an empty namespace", artifactID)
		}
		if _, ok := authorizedNamespaces[namespace]; ok {
			return nil
		}
		resourceAttributes := &authorizationv1.ResourceAttributes{
			Namespace: namespace,
			Verb:      common.RbacResourceVerbGet,
		}
		if err := s.canAccessRun(ctx, "", resourceAttributes); err != nil {
			return err
		}
		authorizedNamespaces[namespace] = struct{}{}
		return nil
	}

	// Check authorization for run IDs (direct access)
	for _, runID := range runIDs {
		if err := authorizeRunID("", runID); err != nil {
			return err
		}
	}

	// Check authorization for task IDs in bulk (get namespace from task)
	if len(taskIDs) > 0 {
		tasksByID, err := s.resourceManager.GetTasksByIDs(taskIDs)
		if err != nil {
			return util.Wrap(err, "Failed to get task for authorization")
		}
		for _, taskID := range taskIDs {
			if taskID == "" {
				continue
			}
			task, ok := tasksByID[taskID]
			if !ok {
				return util.Wrap(util.NewResourceNotFoundError("task", taskID), "Failed to get task for authorization")
			}
			if err := authorizeRunID(taskID, task.RunUUID); err != nil {
				return err
			}
		}
	}

	// Check authorization for artifact IDs in bulk (get namespace from artifact)
	if len(artifactIDs) > 0 {
		artifactsByID, err := s.resourceManager.GetArtifactsByIDs(artifactIDs)
		if err != nil {
			return util.Wrap(err, "Failed to get artifact for authorization")
		}
		for _, artifactID := range artifactIDs {
			if artifactID == "" {
				continue
			}
			artifact, ok := artifactsByID[artifactID]
			if !ok {
				return util.Wrap(util.NewResourceNotFoundError("artifact", artifactID), "Failed to get artifact for authorization")
			}
			if err := authorizeNamespace(artifactID, artifact.Namespace); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *ArtifactServer) validateCreateArtifactRequest(request *apiv2.CreateArtifactRequest) error {
	if request == nil {
		return util.NewInvalidInputError("CreateArtifactRequest is nil")
	}
	artifact := request.GetArtifact()
	if artifact == nil {
		return util.NewInvalidInputError("Artifact is required")
	}
	if artifact.GetArtifactId() != "" {
		return util.NewInvalidInputError("Artifact ID should not be set on create")
	}
	if artifact.GetNamespace() == "" {
		return util.NewInvalidInputError("Artifact namespace is required")
	}
	if request.GetArtifact().GetType() == apiv2.Artifact_TYPE_UNSPECIFIED {
		return util.NewInvalidInputError("Artifact type is required")
	}
	if request.GetArtifact().GetName() == "" {
		return util.NewInvalidInputError("Artifact name is required")
	}
	if request.GetRunId() == "" {
		return util.NewInvalidInputError("Run ID is required")
	}
	if request.GetTaskId() == "" {
		return util.NewInvalidInputError("Task ID is required")
	}
	if request.GetProducerKey() == "" {
		return util.NewInvalidInputError("Producer key is required")
	}
	// Metrics validation
	if request.GetArtifact().GetType() == apiv2.Artifact_Metric &&
		request.GetArtifact().NumberValue == nil {
		return util.NewInvalidInputError("number_value is required for a Metric artifact")
	}
	if (request.GetArtifact().GetType() == apiv2.Artifact_ClassificationMetric ||
		request.GetArtifact().GetType() == apiv2.Artifact_SlicedClassificationMetric) &&
		request.GetArtifact().GetMetadata() == nil {
		return util.NewInvalidInputError("No metric or metadata was found for %s artifact", request.GetArtifact().GetType())
	}
	return nil
}

// maxOperationIDLength matches the OperationID column of artifact_write_identities.
const maxOperationIDLength = 191

func validateOperationID(operationID string) error {
	if len(operationID) > maxOperationIDLength {
		return util.NewInvalidInputError(
			"operation_id must be at most %d bytes, got %d",
			maxOperationIDLength,
			len(operationID),
		)
	}
	if strings.ContainsRune(operationID, 0) {
		return util.NewInvalidInputError("operation_id must not contain NUL characters")
	}
	return nil
}
