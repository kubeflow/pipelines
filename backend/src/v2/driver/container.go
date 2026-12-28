// Copyright 2025 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/client_manager"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	"github.com/kubeflow/pipelines/backend/src/v2/config"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/resolver"
	"github.com/kubeflow/pipelines/backend/src/v2/expression"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func Container(ctx context.Context, opts common.Options, clientManager client_manager.ClientManagerInterface) (execution *Execution, driverErr error) {
	log := driverLogger(ctx)
	defer func() {
		if driverErr != nil {
			driverErr = fmt.Errorf("driver.Container(%s) failed: %w", opts.Info(), driverErr)
		}
	}()
	b, driverErr := json.Marshal(opts)
	if driverErr != nil {
		return nil, driverErr
	}
	log.Trace("Container opts: ", string(b))

	if clientManager == nil {
		return nil, fmt.Errorf("kfpAPI client is nil")
	}
	if opts.TaskName == "" {
		return nil, fmt.Errorf("task name flag is required for Container")
	}
	if opts.ParentTask == nil {
		return nil, fmt.Errorf("parent task is required for Runtime Task")
	}

	var iterationIndex *int
	if opts.IterationIndex >= 0 {
		idx := opts.IterationIndex
		iterationIndex = &idx
	}

	expr, driverErr := expression.New()
	if driverErr != nil {
		return nil, driverErr
	}

	parentTask, driverErr := clientManager.KFPAPIClient().GetTask(ctx, &apiV2.GetTaskRequest{
		TaskId: opts.ParentTask.GetTaskId(),
		RunId:  opts.Run.GetRunId(),
	})
	if driverErr != nil {
		return nil, driverErr
	}
	opts.ParentTask = parentTask

	driverPods := []*apiV2.PipelineTask_TaskPod{
		{
			Name: opts.PodName,
			Uid:  opts.PodUID,
			Type: apiV2.PipelineTask_DRIVER,
		},
	}

	taskToCreate := &apiV2.PipelineTask{
		Name:         opts.TaskName,
		DisplayName:  opts.Task.GetTaskInfo().GetName(),
		RunId:        opts.Run.GetRunId(),
		Type:         apiV2.PipelineTask_RUNTIME,
		State:        apiV2.PipelineTask_RUNNING,
		ParentTaskId: util.StringPointer(opts.ParentTask.TaskId),
		ScopePath:    opts.ScopePath.DotNotation(),
		CreateTime:   timestamppb.Now(),
		Pods:         driverPods,
	}
	// Set iteration identity before fallible resolution so retry cleanup
	// CreateTask matches the existing logical task key.
	if iterationIndex != nil {
		taskToCreate.TypeAttributes = &apiV2.PipelineTask_TypeAttributes{
			IterationIndex: util.Int64Pointer(int64(*iterationIndex)),
		}
	}

	// Ensure we capture and propagate any errors. Successful handoff to the
	// launcher leaves the task RUNNING; parent status cannot complete yet, so
	// skip the expensive full-run refresh until a driver-terminal state.
	defer func() {
		if driverErr != nil {
			taskIDToUpdate := taskToCreate.GetTaskId()
			if taskIDToUpdate == "" && execution != nil && execution.TaskID != "" {
				taskIDToUpdate = execution.TaskID
				existingTask, getTaskErr := clientManager.KFPAPIClient().GetTask(ctx, &apiV2.GetTaskRequest{
					TaskId: taskIDToUpdate,
					RunId:  taskToCreate.GetRunId(),
				})
				if getTaskErr != nil {
					log.Warningf("Failed to reload existing task %s after driver error: %v", taskIDToUpdate, getTaskErr)
				} else {
					taskToCreate = existingTask
				}
				taskToCreate.TaskId = taskIDToUpdate
			}
			failedEndTime := timestamppb.Now()
			statusMetadata := taskToCreate.GetStatusMetadata()
			if statusMetadata == nil {
				statusMetadata = &apiV2.PipelineTask_StatusMetadata{}
			}
			statusMetadata.Message = driverErr.Error()
			if len(taskToCreate.GetPods()) == 0 {
				taskToCreate.Pods = driverPods
			}
			failedAttemptFields := &apiV2.PipelineTask{
				Pods:           driverPods,
				State:          apiV2.PipelineTask_FAILED,
				EndTime:        failedEndTime,
				StatusMetadata: statusMetadata,
			}
			taskToCreate.State = apiV2.PipelineTask_FAILED
			taskToCreate.EndTime = failedEndTime
			taskToCreate.StatusMetadata = statusMetadata
			// We encountered an error in driver before we got the chance to create the task.
			if taskIDToUpdate == "" {
				createdTask, createErr := clientManager.KFPAPIClient().CreateTask(ctx, &apiV2.CreateTaskRequest{
					Task:  taskToCreate,
					RunId: taskToCreate.GetRunId(),
				})
				if createErr != nil {
					log.Errorf("Failed to Create task %s: %v", taskToCreate.Name, createErr)
				} else {
					taskToCreate = createdTask
					taskIDToUpdate = createdTask.GetTaskId()
				}
			}
			// Always UpdateTask after CreateTask: on retry, CreateTask returns the
			// existing RUNNING row unchanged and must be finalized to FAILED.
			if taskIDToUpdate != "" {
				// Establish current driver-attempt identity before terminal callbacks:
				// If the task was reset for retry, or an earlier driver pod left it, register this
				// driver pod in RUNNING state first.
				// Decide from the stored row, which may differ from the in-memory copy.
				if stored, getErr := clientManager.KFPAPIClient().GetTask(ctx, &apiV2.GetTaskRequest{
					TaskId: taskIDToUpdate,
					RunId:  taskToCreate.GetRunId(),
				}); getErr == nil && stored != nil {
					taskToCreate.Pods = stored.GetPods()
				}
				attemptPods, register := driverAttemptPods(taskToCreate, driverPods)
				registered := true
				if register {
					if regTask, regErr := registerDriverAttempt(ctx, clientManager.KFPAPIClient(), taskToCreate, attemptPods); regErr == nil {
						taskToCreate = regTask
					} else {
						// Fencing would reject the terminal update; return the registration error with
						// the driver error instead of writing a FAILED state the store refuses.
						registered = false
						log.Errorf("Failed to establish driver attempt before failure for task %s: %v", taskToCreate.Name, regErr)
						driverErr = errors.Join(driverErr, regErr)
					}
				}
				failedAttemptFields.Pods = attemptPods
				if registered {
					updatedTask, updateErr := updateTaskAttemptLocalFieldsAfterCreate(
						ctx,
						clientManager.KFPAPIClient(),
						taskToCreate,
						failedAttemptFields,
					)
					if updateErr != nil {
						log.Errorf("Failed to update task %s: %v", taskToCreate.Name, updateErr)
					} else {
						taskToCreate = updatedTask
					}
				}
			}
		}

		driverTerminal := driverErr != nil ||
			taskToCreate.GetState() == apiV2.PipelineTask_CACHED ||
			taskToCreate.GetState() == apiV2.PipelineTask_SKIPPED ||
			taskToCreate.GetState() == apiV2.PipelineTask_FAILED ||
			taskToCreate.GetState() == apiV2.PipelineTask_SUCCEEDED
		if !driverTerminal {
			return
		}

		fullView := apiV2.GetRunRequest_FULL
		refreshedRun, getRunErr := clientManager.KFPAPIClient().GetRun(ctx, &apiV2.GetRunRequest{RunId: opts.Run.GetRunId(), View: &fullView})
		if getRunErr != nil {
			log.Errorf("failed to refresh run: %v", getRunErr)
			if driverErr == nil {
				driverErr = fmt.Errorf("failed to refresh run: %w", getRunErr)
			}
			return
		}
		opts.Run = refreshedRun
		updateStatusesErr := clientManager.KFPAPIClient().UpdateStatuses(ctx, opts.Run, opts.ScopePath.GetPipelineSpecStruct(), taskToCreate)
		if updateStatusesErr != nil {
			log.Errorf("Failed to update statuses: %v", updateStatusesErr)
			if driverErr == nil {
				driverErr = fmt.Errorf("failed to update statuses: %w", updateStatusesErr)
			}
			return
		}
	}()

	// Resolve inputs
	inputs, _, driverErr := resolver.ResolveInputs(ctx, opts)
	if driverErr != nil {
		return nil, driverErr
	}

	// Convert inputs to executor inputs.
	executorInput, driverErr := pipelineTaskInputsToExecutorInputs(inputs)
	if driverErr != nil {
		return nil, fmt.Errorf("failed to convert inputs to executor inputs: %w", driverErr)
	}

	execution = &Execution{ExecutorInput: executorInput}
	condition := opts.Task.GetTriggerPolicy().GetCondition()
	if condition != "" {
		willTrigger, err := expr.Condition(executorInput, condition)
		if err != nil {
			return execution, err
		}
		execution.Condition = &willTrigger
	}

	// When the container image is a dummy image, there is no launcher for this
	// task. This happens when this task is created to implement a
	// Kubernetes-specific configuration, i.e., there is no user container to
	// run. It creates a task in the driver and takes care of.
	// caching, which is usually done in launcher. We also skip creating the
	// podspecpatch in these cases.
	_, isKubernetesPlatformOp := dummyImages[opts.Container.Image]
	if isKubernetesPlatformOp {
		// To be consistent with other artifacts, the driver registers log
		// artifacts to KFP and the launcher publishes them to the object
		// store. This pattern does not work for kubernetesPlatformOps because
		// they have no launcher. There's no point in registering logs that
		// won't be published. Consequently, when we know we're dealing with
		// kubernetesPlatformOps, we set publishLogs to "false". We can amend
		// this when we update the driver to publish logs directly.
		opts.PublishLogs = "false"
	}

	// Handle Kubernetes-specific tasks such as pvc-creation or pvc-deletion
	if isKubernetesPlatformOp {
		return execution, kubernetesPlatformOps(ctx, clientManager, execution, taskToCreate, &opts, defaultInjectedParams(inputs))
	}

	// Determine the pipeline root and provision outputs before generating the
	// cache fingerprint so the fingerprint reflects the actual output contract.
	pipelineRoot, driverErr := config.PipelineRootForRun(
		ctx,
		opts.PipelineName,
		opts.Namespace,
		opts.Run,
		opts.LauncherConfigLoader(clientManager.K8sClient()))
	if driverErr != nil {
		return execution, fmt.Errorf("failed to get pipeline root: %w", driverErr)
	}
	outputPathPrefix := opts.OutputPathPrefix
	if outputPathPrefix == "" {
		outputPathPrefix = uuid.NewString()
	}
	if execution.WillTrigger() {
		executorInput.Outputs = provisionOutputs(
			pipelineRoot,
			opts.TaskName,
			opts.Component.GetOutputDefinitions(),
			outputPathPrefix,
			opts.PublishLogs,
		)
	}

	var inputParams []*apiV2.PipelineTask_InputOutputs_IOParameter
	if opts.KubernetesExecutorConfig != nil {
		inputParams = parentTask.GetInputs().GetParameters()
	}

	// Generate a fingerprint and check if we have a cache hit.
	var fingerPrint string
	var cachedTask *apiV2.PipelineTask
	if !opts.CacheDisabled {
		// Generate fingerprint
		// Start by getting the names of the PVCs that need to be mounted.
		var pvcNames []string
		if opts.KubernetesExecutorConfig != nil && opts.KubernetesExecutorConfig.GetPvcMount() != nil {
			volumeMounts, _, err := makeVolumeMountPatch(
				opts, opts.KubernetesExecutorConfig.GetPvcMount(),
				inputParams)
			if err != nil {
				return nil, fmt.Errorf("failed to extract volume mount info while generating fingerprint: %w", err)
			}

			for _, volumeMount := range volumeMounts {
				// A subPath selects different data on the same PVC, so it is part
				// of the cache identity. Volume names must be DNS labels, so a PVC
				// name containing "/" can never run; rejecting it keeps
				// "<name>/<subPath>" unambiguous. A mount without subPath keeps
				// its existing fingerprint.
				if strings.Contains(volumeMount.Name, "/") {
					return execution, fmt.Errorf(
						"failed to generate fingerprint: invalid PVC name %q: use a Kubernetes PVC name without \"/\"",
						volumeMount.Name)
				}
				pvcIdentity := volumeMount.Name
				if volumeMount.SubPath != "" {
					pvcIdentity += "/" + volumeMount.SubPath
				}
				pvcNames = append(pvcNames, pvcIdentity)
			}
		}

		if needsWorkspaceMount(execution.ExecutorInput) {
			if opts.RunName == "" {
				return execution, fmt.Errorf("failed to generate fingerprint: run name is required when workspace is used")
			}

			pvcNames = append(pvcNames, GetWorkspacePVCName(opts.RunName))
		}

		fingerPrint, cachedTask, driverErr = getFingerPrintsAndID(ctx, execution, clientManager.KFPAPIClient(), &opts, pvcNames)
		if driverErr != nil {
			return execution, driverErr
		}
		taskToCreate.CacheFingerprint = fingerPrint
	}

	dispatcher := opts.PluginDispatcher
	if dispatcher == nil {
		dispatcher = plugins.NoOpDispatcher{}
	}
	applyParentPluginCustomProperties(dispatcher, opts.ParentTask)
	taskPluginInfo := &plugins.TaskInfo{Name: opts.TaskName}
	pluginStarted := false
	pluginStartResult, dispatchErr := dispatcher.OnTaskStart(ctx, taskPluginInfo)
	if dispatchErr != nil {
		log.Errorf("Failed to dispatch task start: %v", dispatchErr)
	} else {
		pluginStarted = true
		if pluginStartResult != nil {
			statusMetadata := taskToCreate.GetStatusMetadata()
			if statusMetadata == nil {
				statusMetadata = &apiV2.PipelineTask_StatusMetadata{}
			}
			statusMetadata.CustomProperties = stringMapToStructValues(pluginStartResult.CustomProperties)
			taskToCreate.StatusMetadata = statusMetadata
		}
	}
	endPluginTask := func(state apiV2.PipelineTask_TaskState, metrics map[string]float64, params map[string]interface{}) {
		if !pluginStarted {
			return
		}
		pluginStarted = false
		taskPluginInfo.UpdateTaskInfoWithMetadata(state, metrics, params)
		if dispatchErr := dispatcher.OnTaskEnd(ctx, taskPluginInfo); dispatchErr != nil {
			log.Errorf("failed to dispatch task end: %v", dispatchErr)
		}
	}
	pluginInputParams := parameterValuesToInterfaces(executorInput.GetInputs().GetParameterValues())
	// Driver-terminal paths must close the plugin task. Launcher-bound paths
	// leave pluginStarted true so the launcher owns OnTaskEnd.
	defer func() {
		if driverErr != nil {
			endPluginTask(apiV2.PipelineTask_FAILED, nil, pluginInputParams)
		}
	}()
	// Use cache and skip launcher if all conditions met:
	// (1) Cache is enabled globally
	// (2) Cache is enabled for the task
	// (3) We had a cache hit for this Task
	execution.Cached = util.BoolPointer(false)
	if !opts.CacheDisabled {
		if opts.Task.GetCachingOptions().GetEnableCache() && cachedTask != nil {
			cachedOutputs, err := cloneCachedOutputsForTask(cachedTask.GetOutputs(), opts.TaskName, iterationIndex)
			if err != nil {
				return execution, err
			}
			taskToCreate, driverErr = handleInputTaskParametersCreation(inputs.Parameters, taskToCreate)
			if driverErr != nil {
				return execution, driverErr
			}
			taskToCreate.State = apiV2.PipelineTask_CACHED
			taskToCreate.CachedTaskId = util.StringPointer(cachedTask.GetTaskId())
			taskToCreate.Outputs = cachedOutputs
			taskToCreate.EndTime = timestamppb.Now()
			*execution.Cached = true
			createdTask, createErr := clientManager.KFPAPIClient().CreateTask(ctx, &apiV2.CreateTaskRequest{
				Task:  taskToCreate,
				RunId: taskToCreate.GetRunId(),
			})
			if createErr != nil {
				return execution, fmt.Errorf("failed to update task: %w", createErr)
			}
			// On retry, CreateTask returns the reset RUNNING task with empty pods, or a row an
			// earlier driver pod left. Establish the current driver-attempt identity before
			// terminal updates.
			attemptPods, register := driverAttemptPods(createdTask, driverPods)
			if register {
				regTask, regErr := registerDriverAttempt(ctx, clientManager.KFPAPIClient(), createdTask, attemptPods)
				if regErr != nil {
					return execution, fmt.Errorf("failed to register driver pod before cached completion: %w", regErr)
				}
				createdTask = regTask
			}
			taskToCreate = createdTask
			taskToCreate.Pods = attemptPods
			taskToCreate.State = apiV2.PipelineTask_CACHED
			taskToCreate.CachedTaskId = util.StringPointer(cachedTask.GetTaskId())
			taskToCreate.Outputs = cachedOutputs
			taskToCreate.EndTime = timestamppb.Now()
			if taskToCreate.StatusMetadata == nil {
				taskToCreate.StatusMetadata = &apiV2.PipelineTask_StatusMetadata{}
			}
			if _, updateErr := clientManager.KFPAPIClient().UpdateTask(ctx, &apiV2.UpdateTaskRequest{
				TaskId: taskToCreate.GetTaskId(),
				Task:   taskToCreate,
				RunId:  taskToCreate.GetRunId(),
			}); updateErr != nil {
				return execution, fmt.Errorf("failed to update cached task state: %w", updateErr)
			}
			createdTask = taskToCreate
			execution.TaskID = createdTask.TaskId

			driverErr = handleInputTaskArtifactsCreation(ctx, opts, inputs.Artifacts, createdTask, clientManager.KFPAPIClient())
			if driverErr != nil {
				return execution, driverErr
			}

			// Artifacts are not embedded in tasks like parameters, we need to create separate ArtifactTasks for each output.
			var artifactTasks []*apiV2.ArtifactTask
			for _, cachedOutput := range cachedOutputs.GetArtifacts() {
				for _, artifact := range cachedOutput.Artifacts {
					artifactTasks = append(artifactTasks, &apiV2.ArtifactTask{
						ArtifactId: artifact.GetArtifactId(),
						RunId:      createdTask.RunId,
						TaskId:     createdTask.TaskId,
						Type:       cachedOutput.GetType(),
						Producer:   cachedOutput.GetProducer(),
						Key:        cachedOutput.ArtifactKey,
					})
				}
			}
			if len(artifactTasks) > 0 {
				if err := createArtifactTasksWithRetryReconciliation(
					ctx,
					createdTask.GetRunId(),
					artifactTasks,
					clientManager.KFPAPIClient(),
				); err != nil {
					return execution, fmt.Errorf("failed to create artifact tasks: %w", err)
				}
			}
			if err := component.PropagateOutputsUpDAGForTask(ctx, component.OutputPropagationOptions{
				Run:          opts.Run,
				Task:         createdTask,
				ParentTask:   opts.ParentTask,
				ScopePath:    opts.ScopePath,
				PipelineSpec: opts.ScopePath.GetPipelineSpecStruct(),
			}, clientManager); err != nil {
				return execution, fmt.Errorf("failed to propagate cached task outputs: %w", err)
			}
			execution.TaskID = createdTask.TaskId
			endPluginTask(
				apiV2.PipelineTask_CACHED,
				scalarMetricsFromTaskOutputs(cachedOutputs),
				pluginInputParams,
			)
			log.Infof("Cache hit for task %s", opts.TaskName)
			return execution, nil
		}
	} else {
		log.Info("Cache disabled globally at the server level.")
	}

	taskToCreate, driverErr = handleInputTaskParametersCreation(inputs.Parameters, taskToCreate)
	if driverErr != nil {
		return execution, driverErr
	}

	if !execution.WillTrigger() {
		taskToCreate.State = apiV2.PipelineTask_SKIPPED
	}

	log.Infof("Creating task %s in pod %s", opts.TaskName, opts.Namespace)
	attemptLocalFields := &apiV2.PipelineTask{
		Pods:             taskToCreate.GetPods(),
		Inputs:           taskToCreate.GetInputs(),
		CacheFingerprint: taskToCreate.GetCacheFingerprint(),
		State:            taskToCreate.GetState(),
		EndTime:          taskToCreate.GetEndTime(),
		StatusMetadata:   taskToCreate.GetStatusMetadata(),
	}
	createdTask, driverErr := clientManager.KFPAPIClient().CreateTask(ctx, &apiV2.CreateTaskRequest{
		Task:  taskToCreate,
		RunId: taskToCreate.GetRunId(),
	})
	if driverErr != nil {
		return execution, driverErr
	}
	// On retry, CreateTask returns the reset RUNNING task with empty pods, or a row an earlier
	// driver pod left. Establish the current driver-attempt identity in RUNNING state first so
	// that terminal updates (e.g. SKIPPED when condition not met) are accepted by retry fencing.
	attemptPods, register := driverAttemptPods(createdTask, driverPods)
	attemptLocalFields.Pods = attemptPods
	if register {
		regTask, regErr := registerDriverAttempt(ctx, clientManager.KFPAPIClient(), createdTask, attemptPods)
		if regErr != nil {
			return execution, fmt.Errorf("failed to establish driver attempt before updating task attempt: %w", regErr)
		}
		createdTask = regTask
	}
	createdTask, driverErr = updateTaskAttemptLocalFieldsAfterCreate(ctx, clientManager.KFPAPIClient(), createdTask, attemptLocalFields)
	if driverErr != nil {
		return execution, driverErr
	}
	taskToCreate = createdTask
	execution.TaskID = createdTask.TaskId

	// Create ArtifactTasks for each Artifact Input.
	driverErr = handleInputTaskArtifactsCreation(ctx, opts, inputs.Artifacts, createdTask, clientManager.KFPAPIClient())
	if driverErr != nil {
		return execution, driverErr
	}

	// If this Task is a condition branch and the condition was not met, skip it.
	if !execution.WillTrigger() {
		endPluginTask(
			apiV2.PipelineTask_SKIPPED,
			nil,
			pluginInputParams,
		)
		return execution, nil
	}

	pluginEnvVars, err := dispatcher.RetrieveUserContainerEnvVars(taskPluginInfo)
	if err != nil {
		return execution, err
	}

	taskConfig := &TaskConfig{}
	podSpec, driverErr := initPodSpecPatch(
		opts.Container,
		opts.Component,
		executorInput,
		execution.TaskID,
		parentTask.GetTaskId(),
		opts.PipelineName,
		opts.Run.GetRunId(),
		opts.RunName,
		opts.PipelineLogLevel,
		opts.PublishLogs,
		strconv.FormatBool(opts.CacheDisabled),
		taskConfig,
		fingerPrint,
		iterationIndex,
		opts.TaskName,
		opts.MLPipelineTLSEnabled,
		opts.CaCertPath,
		opts.MLPipelineServerAddress,
		opts.MLPipelineServerPort,
		pluginEnvVars,
		opts.ProxyConfig,
	)
	if driverErr != nil {
		return execution, driverErr
	}
	if opts.KubernetesExecutorConfig != nil {
		driverErr = extendPodSpecPatch(ctx, podSpec, opts, inputParams, taskConfig)
		if driverErr != nil {
			return execution, driverErr
		}
	}

	// Handle replacing any dsl.TaskConfig inputs with the taskConfig. This is done here because taskConfig is
	// populated by initPodSpecPatch and extendPodSpecPatch.
	taskConfigInputs := map[string]bool{}
	for inputName := range opts.Component.GetInputDefinitions().GetParameters() {
		compParam := opts.Component.GetInputDefinitions().GetParameters()[inputName]
		if compParam != nil && compParam.GetParameterType() == pipelinespec.ParameterType_TASK_CONFIG {
			taskConfigInputs[inputName] = true
		}
	}

	if len(taskConfigInputs) > 0 {
		taskConfigBytes, err := json.Marshal(taskConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal Kubernetes passthrough info: %w", err)
		}

		taskConfigStruct := &structpb.Struct{}
		err = protojson.Unmarshal(taskConfigBytes, taskConfigStruct)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal Kubernetes passthrough info: %w", err)
		}

		for inputName := range taskConfigInputs {
			executorInput.Inputs.ParameterValues[inputName] = &structpb.Value{
				Kind: &structpb.Value_StructValue{StructValue: taskConfigStruct},
			}
		}

		// Overwrite the --executor_input argument in the podSpec container command with the updated executorInput
		executorInputJSON, err := protojson.Marshal(executorInput)
		if err != nil {
			return execution, fmt.Errorf("JSON marshaling executor input: %w", err)
		}
		for index, container := range podSpec.Containers {
			if container.Name == "main" {
				cmd := container.Command
				for i := 0; i < len(cmd)-1; i++ {
					if cmd[i] == "--executor_input" {
						podSpec.Containers[index].Command[i+1] = string(executorInputJSON)
						break
					}
				}
				break
			}
		}
		execution.ExecutorInput = executorInput
	}

	podSpecPatchBytes, driverErr := json.Marshal(podSpec)
	if driverErr != nil {
		return execution, fmt.Errorf("JSON marshaling pod spec patch: %w", driverErr)
	}
	execution.PodSpecPatch = string(podSpecPatchBytes)
	return execution, nil
}

func cloneCachedOutputsForTask(
	outputs *apiV2.PipelineTask_InputOutputs,
	taskName string,
	iterationIndex *int,
) (*apiV2.PipelineTask_InputOutputs, error) {
	if outputs == nil {
		return nil, nil
	}
	clonedOutputs, ok := proto.Clone(outputs).(*apiV2.PipelineTask_InputOutputs)
	if !ok {
		return nil, fmt.Errorf("failed to clone cached task outputs")
	}
	for _, parameterOutput := range clonedOutputs.GetParameters() {
		parameterOutput.Producer = &apiV2.IOProducer{TaskName: taskName}
		if iterationIndex != nil {
			parameterOutput.Type = apiV2.IOType_ITERATOR_OUTPUT
			parameterOutput.Producer.Iteration = util.Int64Pointer(int64(*iterationIndex))
		} else {
			parameterOutput.Type = apiV2.IOType_OUTPUT
		}
	}
	for _, artifactOutput := range clonedOutputs.GetArtifacts() {
		artifactOutput.Producer = &apiV2.IOProducer{TaskName: taskName}
		if iterationIndex != nil {
			artifactOutput.Type = apiV2.IOType_ITERATOR_OUTPUT
			artifactOutput.Producer.Iteration = util.Int64Pointer(int64(*iterationIndex))
		} else {
			artifactOutput.Type = apiV2.IOType_OUTPUT
		}
	}
	return clonedOutputs, nil
}

// defaultInjectedParams returns the keys of parameters that the parameter
// resolver filled from a component's input default rather than a task input.
func defaultInjectedParams(inputs *resolver.InputMetadata) map[string]bool {
	keys := make(map[string]bool)
	if inputs == nil {
		return keys
	}
	for _, p := range inputs.Parameters {
		if p.ParameterIO.GetType() == apiV2.IOType_COMPONENT_DEFAULT_INPUT {
			keys[p.Key] = true
		}
	}
	return keys
}

func pipelineTaskInputsToExecutorInputs(inputMetadata *resolver.InputMetadata) (*pipelinespec.ExecutorInput, error) {
	parameters := make(map[string]*structpb.Value)
	artifacts := make(map[string]*pipelinespec.ArtifactList)

	for _, p := range inputMetadata.Parameters {
		if p.ParameterIO.GetValue() == nil {
			return nil, fmt.Errorf("parameter %s has no value", p.Key)
		}
		if p.ParameterIO.GetType() == apiV2.IOType_ITERATOR_INPUT {
			// first check if p.Key is already present in parameters
			if _, ok := parameters[p.Key]; ok {
				// if present, then append to the existing value
				err := addValueToStructPBList(parameters[p.Key], p.ParameterIO.GetValue())
				if err != nil {
					return nil, fmt.Errorf("failed to append value to existing parameter %s: %w", p.Key, err)
				}
			} else {
				parameters[p.Key] = resolver.ToListValue([]*structpb.Value{
					p.ParameterIO.GetValue(),
				})
			}
		} else {
			parameters[p.Key] = p.ParameterIO.GetValue()
		}
	}

	for _, a := range inputMetadata.Artifacts {
		artifactsList, err := convertArtifactMetadataToArtifactList(a)
		if err != nil {
			return nil, err
		}
		artifacts[a.Key] = artifactsList
	}

	executorInput := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			ParameterValues: parameters,
			Artifacts:       artifacts,
		},
	}
	return executorInput, nil
}

// convertArtifactMetadataToArtifactList converts an artifact input one list
// member at a time, so each Metrics member becomes its own runtime artifact
// and workspace residency applies only to the artifacts in the workspace.
func convertArtifactMetadataToArtifactList(metadata resolver.ArtifactMetadata) (*pipelinespec.ArtifactList, error) {
	artifacts := metadata.ArtifactIO.GetArtifacts()
	inWorkspace := metadata.ArtifactDownloadedToWorkSpace
	if len(inWorkspace) != 0 && len(inWorkspace) != len(artifacts) {
		return nil, fmt.Errorf("artifact input %q has %d workspace flags for %d artifacts", metadata.Key, len(inWorkspace), len(artifacts))
	}
	members, err := metadata.Members()
	if err != nil {
		return nil, err
	}
	if members == nil {
		all := make([]int, len(artifacts))
		for i := range all {
			all[i] = i
		}
		members = [][]int{all}
	}

	artifactList := &pipelinespec.ArtifactList{}
	for _, member := range members {
		memberArtifacts := make([]*apiV2.Artifact, 0, len(member))
		for _, position := range member {
			memberArtifacts = append(memberArtifacts, artifacts[position])
		}
		if len(memberArtifacts) > 1 && allMetricArtifacts(memberArtifacts) {
			merged, err := convertArtifactsToArtifactList(memberArtifacts, false)
			if err != nil {
				return nil, err
			}
			artifactList.Artifacts = append(artifactList.Artifacts, merged.GetArtifacts()...)
			continue
		}
		for _, position := range member {
			converted, err := convertArtifactsToArtifactList(artifacts[position:position+1], len(inWorkspace) != 0 && inWorkspace[position])
			if err != nil {
				return nil, err
			}
			artifactList.Artifacts = append(artifactList.Artifacts, converted.GetArtifacts()...)
		}
	}
	return artifactList, nil
}

// allMetricArtifacts reports whether every artifact is a logged metric.
func allMetricArtifacts(artifacts []*apiV2.Artifact) bool {
	for _, artifact := range artifacts {
		if artifact.GetType() != apiV2.Artifact_Metric {
			return false
		}
	}
	return true
}

func convertArtifactsToArtifactList(artifacts []*apiV2.Artifact, downloadedToWorkspace bool) (*pipelinespec.ArtifactList, error) {
	if len(artifacts) == 0 {
		return &pipelinespec.ArtifactList{}, nil
	}

	// If all are metrics and there is multiple, merge into ONE RuntimeArtifact.
	// This is because the KFP sdk expects a single RuntimeArtifact for metrics.
	// for a given key, and it expects the key/value data to be present in the
	// metadata.
	if allMetricArtifacts(artifacts) && len(artifacts) > 1 {
		// Merge all metric artifacts into one RuntimeArtifact with combined metadata
		mergedMetadata := make(map[string]*structpb.Value)
		var firstName string
		var firstURI string
		var firstArtifactID string

		for i, artifact := range artifacts {
			// Use first artifact's common fields
			if i == 0 {
				firstName = artifact.GetName()
				firstURI = artifact.GetUri()
				firstArtifactID = artifact.GetArtifactId()
			}

			// Merge metadata fields: each artifact's metadata contains the metric key/value
			if artifact.GetMetadata() != nil {
				_, metadata := component.RuntimeArtifactSchemaAndMetadata(artifact.GetType(), artifact.GetMetadata())
				for key, value := range metadata {
					mergedMetadata[key] = value
				}
			}

			// Also include the NumberValue in metadata if present
			if artifact.NumberValue != nil {
				// The artifact Name is the metric key (e.g., "accuracy", "precision")
				metricKey := artifact.GetName()
				if metricKey != "" {
					mergedMetadata[metricKey] = structpb.NewNumberValue(*artifact.NumberValue)
				}
			}
		}

		// Create single RuntimeArtifact with merged metadata
		schema, _ := component.RuntimeArtifactSchemaAndMetadata(artifacts[0].GetType(), artifacts[0].GetMetadata())
		mergedRuntimeArtifact := &pipelinespec.RuntimeArtifact{
			Name:       firstName,
			ArtifactId: firstArtifactID,
			Type:       schema,
			Metadata: &structpb.Struct{
				Fields: mergedMetadata,
			},
		}
		if firstURI != "" {
			mergedRuntimeArtifact.Uri = firstURI
		}

		return &pipelinespec.ArtifactList{
			Artifacts: []*pipelinespec.RuntimeArtifact{mergedRuntimeArtifact},
		}, nil
	}

	// Non-metrics or single artifact: convert each artifact to RuntimeArtifact (existing behavior)
	var runtimeArtifacts []*pipelinespec.RuntimeArtifact
	for _, artifact := range artifacts {
		runtimeArtifact, err := convertArtifactToRuntimeArtifact(artifact)
		if err != nil {
			return nil, err
		}
		if downloadedToWorkspace {
			if runtimeArtifact.Metadata == nil {
				runtimeArtifact.Metadata = &structpb.Struct{
					Fields: make(map[string]*structpb.Value),
				}
			}

			runtimeArtifact.Metadata.Fields[common.WorkspaceMetadataField] = structpb.NewBoolValue(true)
		}
		runtimeArtifacts = append(runtimeArtifacts, runtimeArtifact)
	}
	return &pipelinespec.ArtifactList{
		Artifacts: runtimeArtifacts,
	}, nil
}

func convertArtifactToRuntimeArtifact(
	artifact *apiV2.Artifact,
) (*pipelinespec.RuntimeArtifact, error) {
	if artifact.GetName() == "" && artifact.GetUri() == "" {
		return nil, fmt.Errorf("artifact name or uri cannot be empty")
	}
	schema, metadata := component.RuntimeArtifactSchemaAndMetadata(artifact.GetType(), artifact.GetMetadata())
	runtimeArtifact := &pipelinespec.RuntimeArtifact{
		Name:       artifact.GetName(),
		ArtifactId: artifact.GetArtifactId(),
		Type:       schema,
	}
	if artifact.GetUri() != "" {
		runtimeArtifact.Uri = artifact.GetUri()
	}
	if metadata != nil {
		runtimeArtifact.Metadata = &structpb.Struct{
			Fields: metadata,
		}
	}
	return runtimeArtifact, nil
}

func addValueToStructPBList(list *structpb.Value, value *structpb.Value) error {
	switch v := list.GetKind().(type) {
	case *structpb.Value_ListValue:
		v.ListValue.Values = append(v.ListValue.Values, value)
		return nil
	default:
		return fmt.Errorf("value of type %T cannot be appended to", v)
	}
}

// driverAttemptPods returns the pods this driver attempt carries, and whether the attempt still
// has to be registered. A reset retry row has no pods. A row an earlier driver pod left keeps that
// pod, so a late write from it is still recognized as an older attempt.
func driverAttemptPods(task *apiV2.PipelineTask, driverPods []*apiV2.PipelineTask_TaskPod) ([]*apiV2.PipelineTask_TaskPod, bool) {
	existing := task.GetPods()
	if len(existing) == 0 {
		return driverPods, true
	}
	for _, current := range driverPods {
		for _, pod := range existing {
			if sameTaskPod(pod, current) {
				return existing, false
			}
		}
	}
	pods := append(append([]*apiV2.PipelineTask_TaskPod{}, existing...), driverPods...)
	return pods, true
}

func sameTaskPod(a, b *apiV2.PipelineTask_TaskPod) bool {
	if a.GetUid() != "" && b.GetUid() != "" {
		return a.GetUid() == b.GetUid()
	}
	return a.GetName() != "" && a.GetName() == b.GetName()
}
