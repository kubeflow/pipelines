// Copyright 2018 The Kubeflow Authors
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

package server

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	authorizationv1 "k8s.io/api/authorization/v1"
)

// Metric variables. Please prefix the metric names with run_server_.
var (
	// Used to calculate the request rate.
	createRunRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "run_server_create_requests",
		Help: "The total number of CreateRun requests",
	})

	getRunRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "run_server_get_requests",
		Help: "The total number of GetRun requests",
	})

	listRunRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "run_server_list_requests",
		Help: "The total number of ListRuns requests",
	})

	deleteRunRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "run_server_delete_requests",
		Help: "The total number of DeleteRun requests",
	})

	archiveRunRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "run_server_archive_requests",
		Help: "The total number of ArchiveRun requests",
	})

	unarchiveRunRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "run_server_unarchive_requests",
		Help: "The total number of UnarchiveRun requests",
	})

	terminateRunRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "run_server_terminate_requests",
		Help: "The total number of TerminateRun requests",
	})

	retryRunRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "run_server_retry_requests",
		Help: "The total number of RetryRun requests",
	})

	runCount = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "run_server_run_count",
		Help: "The current number of runs in Kubeflow Pipelines instance",
	})
)

const defaultListRunsFullViewMaxPageSize = 100

// A committed tick can be acknowledged without waiting indefinitely for run details.
const scheduledRunReadTimeout = 2 * time.Second

type RunServerOptions struct {
	CollectMetrics bool `json:"collect_metrics,omitempty"`
}

type BaseRunServer struct {
	resourceManager *resource.ResourceManager
	options         *RunServerOptions
}

type RunServer struct {
	*BaseRunServer
	apiv2.UnimplementedRunServiceServer
}

func NewRunServer(resourceManager *resource.ResourceManager, options *RunServerOptions) *RunServer {
	return &RunServer{
		BaseRunServer: &BaseRunServer{
			resourceManager: resourceManager,
			options:         options,
		},
	}
}

// Creates a run.
func (s *BaseRunServer) createRun(ctx context.Context, run *model.Run) (*model.Run, error) {
	// Validate user inputs
	if run.DisplayName == "" {
		return nil, util.Wrapf(util.NewInvalidInputError("The run name is empty. Please specify a valid name"), "Failed to create a run due to invalid name")
	}
	if err := s.resourceManager.PrepareRecurringRun(ctx, run); err != nil {
		return nil, util.Wrap(err, "Failed to prepare the recurring run")
	}
	// Resolving an empty experiment id creates the namespace's default
	// experiment, so authorize the requested namespace before that write.
	if common.IsMultiUserMode() && run.ExperimentId == "" {
		if err := s.canAccessRun(ctx, "", &authorizationv1.ResourceAttributes{
			Namespace: run.Namespace,
			Verb:      common.RbacResourceVerbCreate,
		}); err != nil {
			return nil, util.Wrap(err, "Failed to create a run due to authorization error. Check if you have write permission to the requested namespace or experiment")
		}
	}
	experimentID, namespace, err := s.resourceManager.GetValidExperimentNamespacePair(ctx, run.ExperimentId, run.Namespace)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to create a run due to invalid experimentID and namespace combination")
	}
	if common.IsMultiUserMode() && namespace == "" {
		return nil, util.NewInvalidInputError("A run cannot have an empty namespace in multi-user mode")
	}
	run.ExperimentId = experimentID
	run.Namespace = namespace
	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: run.Namespace,
		Verb:      common.RbacResourceVerbCreate,
	}
	if err := s.canAccessRun(ctx, "", resourceAttributes); err != nil {
		return nil, util.Wrap(err, "Failed to create a run due to authorization error. Check if you have write permission to the requested namespace or experiment")
	}
	if err := resolvePipelineNameRef(ctx, s.resourceManager, &run.PipelineSpec, run.Namespace); err != nil {
		return nil, util.Wrap(err, "Failed to create a run due to an invalid pipeline reference")
	}
	if err := validateRecurringRunNamespace(s.resourceManager, run); err != nil {
		return nil, util.Wrap(err, "Failed to create a run for the referenced recurring run")
	}
	replay, err := s.resourceManager.GetRecurringRunReplay(ctx, run)
	if err != nil {
		return nil, util.Wrap(err, "Failed to acknowledge the recurring run")
	}
	// Freeze this execution's latest version before checking grants. The
	// recurring run itself continues to follow the latest version.
	if replay == nil && common.IsMultiUserMode() && run.PipelineVersionId == "" {
		id, versionID := pipelineReferenceIDs(&run.PipelineSpec)
		if versionID != "" {
			run.PipelineVersionId = versionID
		} else if id != "" {
			version, err := s.resourceManager.GetDefaultPipelineVersion(id)
			if err != nil {
				return nil, util.Wrap(err, "Failed to resolve the referenced pipeline version")
			}
			run.PipelineVersionId = version.UUID
		}
	}
	pipelineSpec := run.PipelineSpec
	if replay != nil && pipelineSpec.PipelineId != "" {
		// Preparation restored this parent from the authorized job. A completed
		// tick needs pipeline access, but not the deleted version's source.
		pipelineSpec = model.PipelineSpec{PipelineId: pipelineSpec.PipelineId}
	}
	if err := canAccessReferencedPipeline(ctx, s.resourceManager, &pipelineSpec, run.Namespace); err != nil {
		return nil, util.Wrap(err, "Failed to create a run due to authorization error on the referenced pipeline")
	}
	if replay != nil {
		// Return this exact snapshot: state may advance during authorization,
		// so never re-enter a path that could create another execution.
		return replay, nil
	}
	return s.resourceManager.CreateRun(ctx, run)
}

func validateRecurringRunNamespace(resourceManager *resource.ResourceManager, run *model.Run) error {
	if !common.IsMultiUserMode() || run.RecurringRunId == "" {
		return nil
	}
	job, err := resourceManager.GetJob(run.RecurringRunId)
	if err != nil {
		return util.Wrapf(err, "Failed to retrieve recurring run %s", run.RecurringRunId)
	}
	jobNamespace := job.Namespace
	if resourceManager.IsEmptyNamespace(jobNamespace) {
		jobNamespace, err = resourceManager.GetNamespaceFromExperimentId(job.ExperimentId)
		if err != nil {
			return util.Wrapf(err, "Failed to determine the namespace of recurring run %s", run.RecurringRunId)
		}
	}
	if resourceManager.IsEmptyNamespace(jobNamespace) || jobNamespace != run.Namespace {
		if resourceManager.IsEmptyNamespace(jobNamespace) {
			return util.NewPermissionDeniedError(
				fmt.Errorf("recurring run %q has no resolvable namespace", run.RecurringRunId),
				"The recurring run has no resolvable namespace; recreate it in a namespaced experiment before triggering runs",
			)
		}
		return util.NewPermissionDeniedError(
			fmt.Errorf("recurring run namespace %q does not match destination namespace %q", jobNamespace, run.Namespace),
			"A recurring run can only create runs in its own namespace",
		)
	}
	return nil
}

// Fetches a run.
func (s *BaseRunServer) getRun(ctx context.Context, runId string) (*model.Run, error) {
	return s.getRunWithHydration(ctx, runId, false)
}

// Fetches all runs that conform to the specified filter and listing options.
func (s *BaseRunServer) listRuns(ctx context.Context, pageToken string, pageSize int, sortBy string, opts *list.Options, namespace string, experimentId string) ([]*model.Run, int, string, error) {
	return s.listRunsWithHydration(ctx, pageToken, pageSize, sortBy, opts, namespace, experimentId, true)
}

func (s *BaseRunServer) listRunsWithHydration(ctx context.Context, pageToken string, pageSize int, sortBy string, opts *list.Options, namespace string, experimentID string, hydrateTasks bool) ([]*model.Run, int, string, error) {
	namespace = s.resourceManager.ReplaceNamespace(namespace)
	if experimentID != "" {
		ns, err := s.resourceManager.GetNamespaceFromExperimentId(experimentID)
		if err != nil {
			return nil, 0, "", util.Wrapf(err, "Failed to list runs due to error fetching namespace for experiment %s. Try filtering based on namespace", experimentID)
		}
		namespace = ns
	}
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Verb:      common.RbacResourceVerbList,
	}
	err := s.canAccessRun(ctx, "", resourceAttributes)
	if err != nil {
		return nil, 0, "", util.Wrap(err, "Failed to list runs due to authorization error. Check if you have permission to access the requested namespace or experiment")
	}

	filterContext := &model.FilterContext{
		ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: namespace},
	}
	if experimentID != "" {
		if err := s.resourceManager.CheckExperimentBelongsToNamespace(experimentID, namespace); err != nil {
			return nil, 0, "", util.Wrap(err, "Failed to list runs due to namespace mismatch")
		}
		filterContext = &model.FilterContext{
			ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: experimentID},
		}
	}
	runs, totalSize, token, err := s.resourceManager.ListRunsWithHydration(filterContext, opts, hydrateTasks)
	if err != nil {
		return nil, 0, "", err
	}
	return runs, totalSize, token, nil
}

// Archives a run.
func (s *BaseRunServer) archiveRun(ctx context.Context, runId string) error {
	err := s.canAccessRun(ctx, runId, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbArchive})
	if err != nil {
		return util.Wrap(err, "Failed to authorize the request")
	}
	return s.resourceManager.ArchiveRun(runId)
}

// Un-archives a run.
func (s *BaseRunServer) unarchiveRun(ctx context.Context, runId string) error {
	err := s.canAccessRun(ctx, runId, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbUnarchive})
	if err != nil {
		return util.Wrap(err, "Failed to authorize the request")
	}
	return s.resourceManager.UnarchiveRun(runId)
}

// Deletes a run.
func (s *BaseRunServer) deleteRun(ctx context.Context, runId string) error {
	err := s.canAccessRun(ctx, runId, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbDelete})
	if err != nil {
		return util.Wrap(err, "Failed to authorize the request")
	}
	return s.resourceManager.DeleteRun(ctx, runId)
}

// Terminates a run.
func (s *BaseRunServer) terminateRun(ctx context.Context, runId string) error {
	err := s.canAccessRun(ctx, runId, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbTerminate})
	if err != nil {
		return util.Wrap(err, "Failed to authorize the request")
	}
	return s.resourceManager.TerminateRun(ctx, runId)
}

// Retries a run.
func (s *BaseRunServer) retryRun(ctx context.Context, runId string) error {
	err := s.canAccessRun(ctx, runId, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbRetry})
	if err != nil {
		return util.Wrap(err, "Failed to authorize the request")
	}
	return s.resourceManager.RetryRun(ctx, runId)
}

// Creates a run.
// Supports v2 behavior.
func (s *RunServer) CreateRun(ctx context.Context, request *apiv2.CreateRunRequest) (*apiv2.Run, error) {
	if s.options.CollectMetrics {
		createRunRequests.Inc()
	}

	// plugins_output is server-owned; reject requests that attempt to set it.
	if request.GetRun() != nil && request.GetRun().PluginsOutput != nil {
		return nil, util.NewBadRequestError(
			fmt.Errorf("plugins_output must not be set by the client"),
			"plugins_output is server-owned and populated exclusively via plugin lifecycle hooks",
		)
	}

	if err := s.resourceManager.IsAuthenticated(ctx); err != nil {
		return nil, util.Wrap(err, "Failed to create a run due to authentication error")
	}

	// Project only create inputs. A resubmitted run can contain large output
	// collections, including old tasks and state transitions. Never convert
	// those into new writes or modify the caller's protobuf.
	input := request.GetRun()
	modelRun, err := toModelRun(&apiv2.Run{
		DisplayName: input.GetDisplayName(), Description: input.GetDescription(),
		ExperimentId: input.GetExperimentId(), Namespace: input.GetNamespace(),
		PipelineSource: input.GetPipelineSource(), RuntimeConfig: input.GetRuntimeConfig(),
		ServiceAccount: input.GetServiceAccount(), PluginsInput: input.GetPluginsInput(),
		RecurringRunId: input.GetRecurringRunId(), ScheduledAt: input.GetScheduledAt(),
	})
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a run due to conversion error")
	}
	// run_id is output only. The API server generates run IDs, and those of
	// scheduled ticks are derived from public values, so a caller must not be
	// able to choose one.
	modelRun.UUID = ""
	// The run body wins; fall back to the request-level namespace.
	if modelRun.Namespace == "" {
		modelRun.Namespace = request.GetNamespace()
	}

	run, err := s.createRun(ctx, modelRun)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a new run")
	}

	if s.options.CollectMetrics {
		runCount.Inc()
	}
	// A recurring tick can replay an existing run or include inputs from
	// the stored schedule. Creating a run does not grant read access to it.
	if common.IsMultiUserMode() && run.RecurringRunId != "" {
		// A legacy row may lack a namespace. createRun already resolved and
		// authorized the namespace of the submitted experiment.
		namespace := run.Namespace
		if s.resourceManager.IsEmptyNamespace(namespace) && run.ExperimentId == modelRun.ExperimentId {
			namespace = modelRun.Namespace
		}
		reviewCtx, cancel := context.WithTimeout(ctx, scheduledRunReadTimeout)
		err := s.authorizeRunScope(reviewCtx, run.UUID, &authorizationv1.ResourceAttributes{
			Namespace: namespace,
			Name:      run.K8SName,
			Verb:      common.RbacResourceVerbGet,
		})
		cancel()
		if err != nil {
			if !util.IsUserErrorCodeMatch(err, codes.PermissionDenied) {
				glog.Warningf("Scheduled run acknowledged without details because the runs/get review failed (%s). Check the authorization service.", util.ToGRPCStatus(err).Code())
			}
			// Creation or replay has already succeeded. Even if the read
			// review is unavailable, acknowledge the tick without details.
			return &apiv2.Run{
				RunId: run.UUID, ExperimentId: run.ExperimentId, Namespace: namespace,
				RecurringRunId: run.RecurringRunId, DisplayName: run.DisplayName,
				CreatedAt:   timestamppb.New(time.Unix(run.CreatedAtInSec, 0)),
				ScheduledAt: timestamppb.New(time.Unix(run.ScheduledAtInSec, 0)),
			}, nil
		}
	}
	return toAPIRun(run), nil
}

// Fetches a run.
// Supports v2 behavior.
func (s *RunServer) GetRun(ctx context.Context, request *apiv2.GetRunRequest) (*apiv2.Run, error) {
	if s.options.CollectMetrics {
		getRunRequests.Inc()
	}

	// Determine if we should hydrate tasks based on view parameter
	// Default view (or unspecified) means no task hydration, only task count
	// FULL view means full task hydration
	hydrateTasks := request.View != nil && *request.View == apiv2.GetRunRequest_FULL

	run, err := s.getRunWithHydration(ctx, request.RunId, hydrateTasks)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get a run")
	}

	// FULL view is used by runtime driver/launcher pods. Prefer an embedded
	// pipeline_spec when the run stores a manifest so run-scoped tokens do not
	// need a follow-up GetPipelineVersion call.
	return toAPIRunWithPipelineSourcePreference(run, hydrateTasks), nil
}

func (s *BaseRunServer) getRunWithHydration(ctx context.Context, runID string, hydrateTasks bool) (*model.Run, error) {
	run, err := s.authorizedRun(ctx, runID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbGet})
	if err != nil {
		return nil, util.Wrap(err, "Failed to authorize the request")
	}
	if run == nil {
		return s.resourceManager.GetRunWithHydration(runID, hydrateTasks)
	}
	if err := s.resourceManager.LoadRunTasks(run, hydrateTasks); err != nil {
		return nil, err
	}
	return run, nil
}

// Fetches runs given query parameters.
// Supports v2 behavior.
func (s *RunServer) ListRuns(ctx context.Context, r *apiv2.ListRunsRequest) (*apiv2.ListRunsResponse, error) {
	if s.options.CollectMetrics {
		listRunRequests.Inc()
	}
	pageSize := listRunsPageSizeForView(int(r.GetPageSize()), r.View)
	opts, err := validatedListOptions(&model.Run{}, r.GetPageToken(), pageSize, r.GetSortBy(), r.GetFilter())
	if err != nil {
		return nil, util.Wrap(err, "Failed to create list options")
	}
	opts.SkipCount = r.GetSkipCount()

	// Determine if we should hydrate tasks based on view parameter
	// Default view (or unspecified) means no task hydration, only task count
	// FULL view means full task hydration
	hydrateTasks := r.View != nil && *r.View == apiv2.ListRunsRequest_FULL

	runs, runsCount, nextPageToken, err := s.listRunsWithHydration(ctx, r.GetPageToken(), pageSize, r.GetSortBy(), opts, r.GetNamespace(), r.GetExperimentId(), hydrateTasks)
	if err != nil {
		return nil, util.Wrap(err, "Failed to list runs")
	}
	return &apiv2.ListRunsResponse{Runs: toAPIRuns(runs), TotalSize: int32(runsCount), NextPageToken: nextPageToken}, nil
}

func listRunsPageSizeForView(pageSize int, view *apiv2.ListRunsRequest_ViewMode) int {
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	if pageSize < 0 {
		return pageSize
	}
	if view == nil || *view != apiv2.ListRunsRequest_FULL {
		return pageSize
	}

	fullViewMaxPageSize := common.GetIntConfigWithDefault(
		common.ListRunsFullViewMaxPageSize,
		defaultListRunsFullViewMaxPageSize,
	)
	if fullViewMaxPageSize <= 0 {
		fullViewMaxPageSize = defaultListRunsFullViewMaxPageSize
	}
	if pageSize > fullViewMaxPageSize {
		return fullViewMaxPageSize
	}
	return pageSize
}

// Archives a run.
// Supports v2 behavior.
func (s *RunServer) ArchiveRun(ctx context.Context, request *apiv2.ArchiveRunRequest) (*emptypb.Empty, error) {
	if s.options.CollectMetrics {
		archiveRunRequests.Inc()
	}
	err := s.archiveRun(ctx, request.GetRunId())
	if err != nil {
		return nil, util.Wrap(err, "Failed to archive a run")
	}
	return &emptypb.Empty{}, nil
}

// Un-archives a run.
// Supports v2 behavior.
func (s *RunServer) UnarchiveRun(ctx context.Context, request *apiv2.UnarchiveRunRequest) (*emptypb.Empty, error) {
	if s.options.CollectMetrics {
		unarchiveRunRequests.Inc()
	}
	err := s.unarchiveRun(ctx, request.GetRunId())
	if err != nil {
		return nil, util.Wrap(err, "Failed to unarchive a run")
	}
	return &emptypb.Empty{}, nil
}

// Deletes a run.
// Supports v2 behavior.
func (s *RunServer) DeleteRun(ctx context.Context, request *apiv2.DeleteRunRequest) (*emptypb.Empty, error) {
	if s.options.CollectMetrics {
		deleteRunRequests.Inc()
	}
	if err := s.deleteRun(ctx, request.GetRunId()); err != nil {
		return nil, util.Wrap(err, "Failed to delete a run")
	}
	if s.options.CollectMetrics {
		runCount.Dec()
	}
	return &emptypb.Empty{}, nil
}

// Terminates a run.
// Supports v2 behavior.
func (s *RunServer) TerminateRun(ctx context.Context, request *apiv2.TerminateRunRequest) (*emptypb.Empty, error) {
	if s.options.CollectMetrics {
		terminateRunRequests.Inc()
	}
	err := s.terminateRun(ctx, request.GetRunId())
	if err != nil {
		return nil, util.Wrap(err, "Failed to terminate a run")
	}
	return &emptypb.Empty{}, nil
}

// Retries a run.
// Supports v2 behavior.
func (s *RunServer) RetryRun(ctx context.Context, request *apiv2.RetryRunRequest) (*emptypb.Empty, error) {
	if s.options.CollectMetrics {
		retryRunRequests.Inc()
	}

	err := s.retryRun(ctx, request.GetRunId())
	if err != nil {
		return nil, util.Wrap(err, "Failed to retry a run")
	}

	return &emptypb.Empty{}, nil
}

// CreateTask Creates an API Task
func (s *RunServer) CreateTask(ctx context.Context, request *apiv2.CreateTaskRequest) (*apiv2.PipelineTask, error) {
	runID := request.GetRunId()
	if runID == "" {
		return nil, util.NewInvalidInputError("Run ID is required")
	}
	task := request.GetTask()
	if task == nil {
		return nil, util.NewInvalidInputError("Task is required")
	}
	if err := validateTaskRunIDInRequest(task.GetRunId(), runID); err != nil {
		return nil, err
	}

	// Check authorization - Tasks inherit permissions from their parent run
	err := s.canAccessRun(ctx, runID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbUpdate})
	if err != nil {
		return nil, util.Wrap(err, "Failed to authorize task creation")
	}

	modelTask, err := toModelTask(task)
	if err != nil {
		return nil, util.Wrap(err, "Failed to convert task to model")
	}
	modelTask.RunUUID = runID
	if err := s.validateParentTaskOwnership(modelTask.ParentTaskUUID, modelTask.RunUUID, nil); err != nil {
		return nil, util.Wrap(err, "Failed to validate parent task")
	}
	createdTask, err := s.resourceManager.CreateTask(modelTask)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create task")
	}

	// A newly created task has no children
	var noChildTasks []*model.Task

	return toAPITask(createdTask, noChildTasks)
}

// UpdateTask updates an existing task with the specified task ID and details provided in the request.
// It validates input, ensures authorization, and returns the updated task details or an error if the update fails.
func (s *RunServer) UpdateTask(ctx context.Context, request *apiv2.UpdateTaskRequest) (*apiv2.PipelineTask, error) {
	runID := request.GetRunId()
	taskID := request.GetTaskId()
	task := request.GetTask()
	if runID == "" {
		return nil, util.NewInvalidInputError("Run ID is required")
	}
	if taskID == "" {
		return nil, util.NewInvalidInputError("Task ID is required")
	}
	if task == nil {
		return nil, util.NewInvalidInputError("Task is required")
	}
	// Ensure task IDs match - prefer the path parameter for authorization
	if task.GetTaskId() != "" && task.GetTaskId() != taskID {
		return nil, util.NewInvalidInputError("Task ID in path parameter does not match task ID in request body")
	}
	if err := validateTaskRunIDInRequest(task.GetRunId(), runID); err != nil {
		return nil, err
	}

	// First get the existing task to find the run UUID for authorization
	existingTask, err := s.resourceManager.GetTaskSummary(taskID)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get existing task for authorization")
	}
	if existingTask.RunUUID != runID {
		return nil, util.NewInvalidInputError("Task run_id in path parameter does not match the existing task run_id")
	}

	// Check authorization using the run UUID from the URL path
	err = s.canAccessRun(ctx, runID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbUpdate})
	if err != nil {
		return nil, util.Wrap(err, "Failed to authorize task update")
	}

	modelTask, err := toModelTask(task)
	if err != nil {
		return nil, util.Wrap(err, "Failed to convert task to model")
	}
	modelTask.UUID = taskID // Always use the path parameter task ID
	modelTask.RunUUID = runID
	if err := s.validateParentTaskOwnership(modelTask.ParentTaskUUID, modelTask.RunUUID, nil); err != nil {
		return nil, util.Wrap(err, "Failed to validate parent task")
	}
	updatedTask, err := s.resourceManager.UpdateTask(modelTask)
	if err != nil {
		return nil, util.Wrap(err, "Failed to update task")
	}

	taskChildren, err := s.resourceManager.GetTaskChildren(updatedTask.UUID)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get task children")
	}
	taskChildren = filterTaskChildrenByRun(taskChildren, updatedTask.RunUUID)
	return toAPITask(updatedTask, taskChildren)
}

// UpdateTasksBulk updates multiple tasks in bulk.
func (s *RunServer) UpdateTasksBulk(ctx context.Context, request *apiv2.UpdateTasksBulkRequest) (*apiv2.UpdateTasksBulkResponse, error) {
	if request == nil || len(request.GetTasks()) == 0 {
		return nil, util.NewInvalidInputError("UpdateTasksBulkRequest must contain at least one task")
	}
	runID := request.GetRunId()
	if runID == "" {
		return nil, util.NewInvalidInputError("Run ID is required")
	}

	taskIDs := make([]string, 0, len(request.GetTasks()))
	parentIDs := make(map[string]struct{})
	for taskID, task := range request.GetTasks() {
		if taskID == "" {
			return nil, util.NewInvalidInputError("Task ID is required")
		}
		if task == nil {
			return nil, util.NewInvalidInputError("Task is required for task ID %s", taskID)
		}
		if task.GetTaskId() != "" && task.GetTaskId() != taskID {
			return nil, util.NewInvalidInputError("Task ID in map key does not match task ID in task detail for task %s", taskID)
		}
		if err := validateTaskRunIDInRequest(task.GetRunId(), runID); err != nil {
			return nil, util.NewInvalidInputError("%s for task %s", err.Error(), taskID)
		}
		taskIDs = append(taskIDs, taskID)
		if parentID := task.GetParentTaskId(); parentID != "" {
			parentIDs[parentID] = struct{}{}
		}
	}
	sort.Strings(taskIDs)

	if err := s.canAccessRun(ctx, runID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbUpdate}); err != nil {
		return nil, util.Wrap(err, "Failed to authorize task update")
	}

	// Fetch parents in the same batch but validate them in the apply loop to
	// preserve the existing ordered partial-update and replay behavior.
	ownershipIDs := taskIDs
	for parentID := range parentIDs {
		ownershipIDs = append(ownershipIDs, parentID)
	}
	existingTasksByID, err := s.resourceManager.GetTasksByIDs(ownershipIDs)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get existing tasks for authorization")
	}

	for _, taskID := range taskIDs {
		existingTask, ok := existingTasksByID[taskID]
		if !ok {
			return nil, util.Wrapf(util.NewResourceNotFoundError("task", taskID), "Failed to get existing task %s for authorization", taskID)
		}
		if existingTask.RunUUID != runID {
			return nil, util.NewInvalidInputError("Task %s does not belong to run %s", taskID, runID)
		}
	}

	response := &apiv2.UpdateTasksBulkResponse{
		Tasks: make(map[string]*apiv2.PipelineTask),
	}

	artifactsByID := make(map[string]*apiv2.Artifact)
	for _, taskID := range taskIDs {
		task := request.GetTasks()[taskID]
		modelTask, err := toModelTask(task)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to convert task to model for task %s", taskID)
		}
		modelTask.UUID = taskID // Always use the map key task ID
		modelTask.RunUUID = runID
		if err := s.validateParentTaskOwnership(modelTask.ParentTaskUUID, modelTask.RunUUID, existingTasksByID); err != nil {
			return nil, util.Wrapf(err, "Failed to validate parent task for task %s", taskID)
		}

		updatedTask, err := s.resourceManager.UpdateTask(modelTask)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to update task %s", taskID)
		}

		taskChildren, err := s.resourceManager.GetTaskChildren(updatedTask.UUID)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to get task children for task %s", taskID)
		}
		taskChildren = filterTaskChildrenByRun(taskChildren, updatedTask.RunUUID)

		cache := newTaskArtifactCache(artifactsByID)
		apiTask, err := cache.toAPITask(updatedTask, taskChildren)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to convert task to API for task %s", taskID)
		}
		response.Tasks[taskID] = apiTask
	}

	return response, nil
}

// GetTask retrieves the details of a specific task based on its ID and performs authorization checks.
func (s *RunServer) GetTask(ctx context.Context, request *apiv2.GetTaskRequest) (*apiv2.PipelineTask, error) {
	runID := request.GetRunId()
	taskID := request.GetTaskId()
	if runID == "" {
		return nil, util.NewInvalidInputError("Run ID is required")
	}
	if taskID == "" {
		return nil, util.NewInvalidInputError("Task ID is required")
	}

	// Authorize the requested run before loading task payloads and artifacts.
	if err := s.canAccessRun(ctx, runID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbGet}); err != nil {
		return nil, util.Wrap(err, "Failed to authorize task access")
	}

	task, err := s.resourceManager.GetTask(taskID)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get task")
	}

	if task.RunUUID != runID {
		return nil, util.NewInvalidInputError("Task run_id in path parameter does not match the existing task run_id")
	}

	childTasks, err := s.resourceManager.GetTaskChildren(task.UUID)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get task children")
	}
	childTasks = filterTaskChildrenByRun(childTasks, task.RunUUID)
	return toAPITask(task, childTasks)
}

// ListTasks retrieves tasks for a specified run and can optionally narrow the results to a parent task.
// It validates authorization, processes pagination options, and ensures parent-scoped reads stay within the run.
func (s *RunServer) ListTasks(ctx context.Context, request *apiv2.ListTasksRequest) (*apiv2.ListTasksResponse, error) {
	runID := request.GetRunId()
	parentID := request.GetParentId()

	if runID == "" {
		if parentID != "" {
			return nil, util.NewInvalidInputError("parent_id filter requires run_id")
		}
		return nil, util.NewInvalidInputError("Run ID is required")
	}

	err := s.canAccessRun(ctx, runID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbGet})
	if err != nil {
		return nil, util.Wrap(err, "Failed to authorize task listing")
	}
	if parentID != "" {
		parentTask, err := s.resourceManager.GetTaskSummary(parentID)
		if err != nil {
			return nil, util.Wrap(err, "Failed to get parent task for authorization")
		}
		if parentTask.RunUUID != runID {
			return nil, util.NewInvalidInputError("parent_task_id must belong to the same run as run_id")
		}
	}

	opts, err := validatedListOptions(&model.Task{}, request.GetPageToken(), int(request.GetPageSize()), request.GetOrderBy(), request.GetFilter())
	if err != nil {
		return nil, util.Wrap(err, "Failed to create list options")
	}

	tasks, totalSize, nextPageToken, err := s.resourceManager.ListTasks(runID, parentID, "", opts)
	if err != nil {
		return nil, util.Wrap(err, "Failed to list tasks")
	}

	taskIDs := make([]string, 0, len(tasks))
	for _, task := range tasks {
		taskIDs = append(taskIDs, task.UUID)
	}
	childTasksByParent, err := s.resourceManager.GetTaskChildrenByParentIDs(taskIDs)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get task children")
	}

	cache := newTaskArtifactCache(nil)
	apiTasks := make([]*apiv2.PipelineTask, len(tasks))
	for i, task := range tasks {
		taskChildren := childTasksByParent[task.UUID]
		taskChildren = filterTaskChildrenByRun(taskChildren, task.RunUUID)
		apiTasks[i], err = cache.toAPITask(task, taskChildren)
		if err != nil {
			return nil, util.Wrap(err, "Failed to convert task to API")
		}
	}

	return &apiv2.ListTasksResponse{
		Tasks:         apiTasks,
		NextPageToken: nextPageToken,
		TotalSize:     int32(totalSize),
	}, nil
}

func (s *RunServer) FindCachedTask(ctx context.Context, request *apiv2.FindCachedTaskRequest) (*apiv2.FindCachedTaskResponse, error) {
	if request == nil {
		return nil, util.NewInvalidInputError("FindCachedTaskRequest is required")
	}
	if request.GetCacheFingerprint() == "" {
		return nil, util.NewInvalidInputError("cache_fingerprint is required")
	}

	namespace := s.resourceManager.ReplaceNamespace(request.GetNamespace())
	if common.IsMultiUserMode() && namespace == "" {
		return nil, util.NewInvalidInputError("namespace is required in multi-user mode")
	}

	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Verb:      common.RbacResourceVerbList,
	}
	// Runtime clients bind cache lookup auth to the in-flight run via metadata so
	// run-scoped projected tokens authorize this namespace-scoped RPC without
	// granting cross-run API access. Non-runtime callers still use namespace RBAC.
	boundRunID := auth.BoundRunIDFromIncomingContext(ctx)
	if err := s.canAccessRun(ctx, boundRunID, resourceAttributes); err != nil {
		return nil, util.Wrap(err, "Failed to authorize cached task lookup")
	}
	// canAccessRun resolves the bound run's effective namespace, including
	// legacy experiment ownership. Compare that same authorized snapshot.
	if boundRunID != "" && namespace != "" && resourceAttributes.Namespace != namespace {
		return nil, util.NewPermissionDeniedError(
			fmt.Errorf("bound run namespace does not match requested namespace"),
			"bound run %s is not in namespace %s",
			boundRunID,
			namespace,
		)
	}

	task, err := s.resourceManager.FindLatestCachedTask(namespace, request.GetCacheFingerprint())
	if err != nil {
		return nil, util.Wrap(err, "Failed to find cached task")
	}
	if task == nil {
		return &apiv2.FindCachedTaskResponse{}, nil
	}

	apiTask, err := toAPITask(task, nil)
	if err != nil {
		return nil, util.Wrap(err, "Failed to convert cached task to API")
	}
	return &apiv2.FindCachedTaskResponse{Task: apiTask}, nil
}

func (s *RunServer) validateParentTaskOwnership(parentTaskID *string, runID string, summaries map[string]*model.Task) error {
	if parentTaskID == nil || *parentTaskID == "" {
		return nil
	}

	if summaries == nil {
		var err error
		summaries, err = s.resourceManager.GetTasksByIDs([]string{*parentTaskID})
		if err != nil {
			return util.Wrap(err, "Failed to get parent task")
		}
	}
	parentTask := summaries[*parentTaskID]
	if parentTask == nil {
		return util.Wrap(util.NewResourceNotFoundError("task", *parentTaskID), "Failed to get parent task")
	}
	if parentTask.RunUUID != runID {
		return util.NewInvalidInputError("parent_task_id must belong to the same run as the task")
	}
	return nil
}

func validateTaskRunIDInRequest(taskRunID string, requestRunID string) error {
	if taskRunID != "" && taskRunID != requestRunID {
		return util.NewInvalidInputError("Task run_id in request body does not match run_id in path parameter")
	}
	return nil
}

func filterTaskChildrenByRun(childTasks []*model.Task, runID string) []*model.Task {
	if len(childTasks) == 0 {
		return childTasks
	}

	filtered := make([]*model.Task, 0, len(childTasks))
	for _, childTask := range childTasks {
		if childTask != nil && childTask.RunUUID == runID {
			filtered = append(filtered, childTask)
		}
	}
	return filtered
}

// canAccessRun verifies if the current user has access to a specified run utilizing the provided resource attributes.
func (s *BaseRunServer) canAccessRun(ctx context.Context, runId string, resourceAttributes *authorizationv1.ResourceAttributes) error {
	_, err := s.authorizedRun(ctx, runId, resourceAttributes)
	return err
}

// authorizedRun reuses the run loaded for authorization without reading its tasks.
func (s *BaseRunServer) authorizedRun(ctx context.Context, runID string, resourceAttributes *authorizationv1.ResourceAttributes) (*model.Run, error) {
	if !common.IsMultiUserMode() {
		// Skip authz if not multi-user mode.
		return nil, nil
	}
	var run *model.Run
	if runID != "" {
		var err error
		run, err = s.resourceManager.GetRunWithoutTasks(ctx, runID)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to authorize with the run ID %v", runID)
		}
		if s.resourceManager.IsEmptyNamespace(run.Namespace) {
			experiment, err := s.resourceManager.GetExperiment(run.ExperimentId)
			if err != nil {
				if util.IsUserErrorCodeMatch(err, codes.NotFound) || util.IsUserErrorCodeMatch(err, codes.InvalidArgument) {
					glog.Warningf("Cannot resolve parent experiment %q for run %q: %v", run.ExperimentId, runID, err)
					return nil, util.NewPublicStatusError(codes.InvalidArgument, "Cannot find the parent experiment for this run. Check the run ID")
				}
				return nil, parentLookupError("experiment", err)
			}
			resourceAttributes.Namespace = experiment.Namespace
		} else {
			resourceAttributes.Namespace = run.Namespace
		}
		if resourceAttributes.Name == "" {
			resourceAttributes.Name = run.K8SName
		}
	}
	if err := s.authorizeRunScope(ctx, runID, resourceAttributes); err != nil {
		return nil, err
	}
	return run, nil
}

func (s *BaseRunServer) authorizeRunScope(ctx context.Context, runID string, resourceAttributes *authorizationv1.ResourceAttributes) error {
	if runID != "" {
		// Bind TokenReview to this run so a projected runtime token for another
		// run cannot authorize mutations here. Header-authenticated users are
		// unaffected; base-audience SA tokens still authenticate as broad via
		// a single multi-audience TokenReview.
		ctx = auth.WithRequestedRunID(ctx, runID)
	}
	if s.resourceManager.IsEmptyNamespace(resourceAttributes.Namespace) {
		return util.NewInvalidInputError("A run cannot have an empty namespace in multi-user mode")
	}

	resourceAttributes.Group = common.RbacPipelinesGroup
	resourceAttributes.Version = common.RbacPipelinesVersion
	resourceAttributes.Resource = common.RbacResourceTypeRuns
	err := s.resourceManager.IsAuthorized(ctx, resourceAttributes)
	if err != nil {
		return util.Wrap(err, "Failed to access run. Check if you have access to the run's namespace")
	}
	if err := auth.EnforceAuthenticatedRunScope(ctx, runID); err != nil {
		return util.Wrapf(err, "Failed to access run %s", runID)
	}
	return nil
}

func pipelineReferenceIDs(pipelineSpec *model.PipelineSpec) (string, string) {
	pipelineVersionID := pipelineSpec.PipelineVersionId
	pipelineID := pipelineSpec.PipelineId
	hasExplicitPipelineVersionID := pipelineVersionID != ""
	// The pipeline/version may instead be encoded in the full pipeline name.
	// Parse it even when one explicit field is present so mixed reference forms
	// cannot hide a version from authorization.
	if pipelineSpec.PipelineName != "" {
		resourceNames := common.ParseResourceIdsFromFullName(pipelineSpec.PipelineName)
		if pipelineVersionID == "" {
			pipelineVersionID = resourceNames[common.PipelineVersionIDResourceNameKey]
		}
		// V1 conversion historically synthesizes PipelineName as
		// "pipelines/<version-id>" for a version-only reference. Do not treat
		// that compatibility name as an independent pipeline ID when the real
		// version ID is already explicit.
		if pipelineID == "" && !hasExplicitPipelineVersionID {
			pipelineID = resourceNames[common.PipelineIDResourceNameKey]
		}
	}
	return pipelineID, pipelineVersionID
}

func canAccessReferencedPipeline(ctx context.Context, resourceManager *resource.ResourceManager, pipelineSpec *model.PipelineSpec, destinationNamespace string) error {
	if !common.IsMultiUserMode() {
		// Skip authz if not multi-user mode.
		return nil
	}
	pipelineID, pipelineVersionID := pipelineReferenceIDs(pipelineSpec)
	resourceAttributes := &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbGet}
	// Run creation resolves a version before a pipeline ID, so authorization must
	// follow the same order when both are supplied.
	if pipelineVersionID != "" {
		pipelineVersion, err := resourceManager.GetPipelineVersion(pipelineVersionID)
		if err != nil {
			return util.Wrapf(err, "Failed to authorize access to the referenced pipeline version %s", pipelineVersionID)
		}
		// Fail closed if the version has no owning pipeline: authorizing an empty
		// pipeline ID would leave the namespace empty and be treated as a shared,
		// world-readable pipeline, skipping the SubjectAccessReview entirely.
		if pipelineVersion.PipelineId == "" {
			return util.NewInternalServerError(
				fmt.Errorf("pipeline version %s resolves to an empty pipeline id", pipelineVersionID),
				"Failed to authorize access to the referenced pipeline")
		}
		if err := authorizeReferencedPipelineAccess(ctx, resourceManager, pipelineVersion.PipelineId, destinationNamespace, resourceAttributes); err != nil {
			return err
		}
		if pipelineID != "" && pipelineVersion.PipelineId != "" && pipelineID != pipelineVersion.PipelineId {
			return util.NewInvalidInputError("Pipeline version %s does not belong to pipeline %s", pipelineVersionID, pipelineID)
		}
		return nil
	}
	if pipelineID == "" {
		// Inline manifests do not reference a stored pipeline.
		return nil
	}
	return authorizeReferencedPipelineAccess(ctx, resourceManager, pipelineID, destinationNamespace, resourceAttributes)
}

// authorizeReferencedPipelineAccess checks only the destination grant for each execution.
// Without the destination guard, a namespaced custom resource could use a controller
// with cluster-wide read access as a confused deputy for another tenant's pipeline.
// MULTIUSER_SHARED_READ permits cross-namespace references because it makes
// private pipeline reads globally available.
func authorizeReferencedPipelineAccess(ctx context.Context, resourceManager *resource.ResourceManager, pipelineID string, destinationNamespace string, resourceAttributes *authorizationv1.ResourceAttributes) error {
	pipeline, err := resourceManager.GetPipeline(pipelineID)
	if err != nil {
		return util.Wrapf(err, "Failed to access pipeline %s. Check if it exists and have a namespace assigned", pipelineID)
	}
	granted := slices.Contains(pipeline.SharedNamespaces, destinationNamespace)
	resourceAttributes.Name = pipeline.Name
	resourceAttributes.Namespace = pipeline.Namespace
	if granted {
		resourceAttributes.Namespace = destinationNamespace
	}
	if err := authorizePipelineAccess(ctx, resourceManager, "", resourceAttributes); err != nil {
		return err
	}
	if !common.IsMultiUserSharedReadMode() && !resourceManager.IsEmptyNamespace(pipeline.Namespace) && pipeline.Namespace != destinationNamespace && !granted {
		return util.NewPermissionDeniedError(
			fmt.Errorf("pipeline namespace %q does not match destination namespace %q and the pipeline is not shared with it", pipeline.Namespace, destinationNamespace),
			"A private pipeline can only be referenced by runs in its own namespace or in a namespace it is shared with",
		)
	}
	return nil
}
