// Copyright 2021-2023 The Kubeflow Authors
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
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/resolver"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	k8score "k8s.io/api/core/v1"
	k8sres "k8s.io/apimachinery/pkg/api/resource"
)

// TaskConfig needs to stay aligned with the TaskConfig in the SDK.
type TaskConfig struct {
	Affinity       *k8score.Affinity            `json:"affinity"`
	Tolerations    []k8score.Toleration         `json:"tolerations"`
	NodeSelector   map[string]string            `json:"nodeSelector"`
	Env            []k8score.EnvVar             `json:"env"`
	Volumes        []k8score.Volume             `json:"volumes"`
	VolumeMounts   []k8score.VolumeMount        `json:"volumeMounts"`
	Resources      k8score.ResourceRequirements `json:"resources"`
	ResourceClaims []k8score.PodResourceClaim   `json:"resourceClaims"`
}

func isReservedRuntimeEnvVar(name string) bool {
	return name == component.EnvPodName || name == component.EnvPodUID || name == component.EnvNamespace
}

func validateReservedRuntimeEnvVar(name string) error {
	if isReservedRuntimeEnvVar(name) {
		return fmt.Errorf("environment variable %q is reserved for KFP runtime identity", name)
	}
	return nil
}

func stringMapToStructValues(properties map[string]string) map[string]*structpb.Value {
	if len(properties) == 0 {
		return nil
	}
	values := make(map[string]*structpb.Value, len(properties))
	for key, value := range properties {
		values[key] = structpb.NewStringValue(value)
	}
	return values
}

func structValuesToStringMap(properties map[string]*structpb.Value) map[string]string {
	if len(properties) == 0 {
		return nil
	}
	values := make(map[string]string, len(properties))
	for key, value := range properties {
		values[key] = pbValueToString(value)
	}
	return values
}

// taskInfoFromPipelineTask builds a plugins.TaskInfo carrying the canonical
// logical task identity fields already populated on taskToCreate, plus the
// driver type and the manual retry generation. It preserves the distinction
// between an absent IterationIndex (nil) and an explicit 0.
//
// driverRetryGeneration is nil at every call site on current main. The driver
// has no live generation to report until PR #14622 propagates it, and a
// constant 0 is not a safe stand-in: it is the failed attempt's own generation,
// so a manual retry would derive that attempt's nested-run identity and adopt
// its MLflow run. Handlers see nil and keep pre-existing behavior instead.
func taskInfoFromPipelineTask(task *apiV2.PipelineTask, driverType string, driverRetryGeneration *int64) *plugins.TaskInfo {
	if task == nil {
		return &plugins.TaskInfo{
			DriverType:            driverType,
			DriverRetryGeneration: driverRetryGeneration,
		}
	}
	var iterIdx *int64
	if attrs := task.GetTypeAttributes(); attrs != nil && attrs.IterationIndex != nil {
		idx := *attrs.IterationIndex
		iterIdx = &idx
	}
	return &plugins.TaskInfo{
		Name:                  task.GetName(),
		RunID:                 task.GetRunId(),
		ParentTaskID:          task.GetParentTaskId(),
		ScopePath:             task.GetScopePath(),
		TaskType:              task.GetType(),
		DriverType:            driverType,
		DriverRetryGeneration: driverRetryGeneration,
		IterationIndex:        iterIdx,
	}
}

// applyParentPluginCustomProperties propagates the parent task's plugin custom
// properties to the dispatcher so handlers can recover state (e.g. nested run IDs).
// This is a no-op when parentTask is nil or has no custom properties.
func applyParentPluginCustomProperties(dispatcher plugins.TaskPluginDispatcher, parentTask *apiV2.PipelineTask) {
	if parentTask == nil {
		return
	}
	parentProperties := parentTask.GetStatusMetadata().GetCustomProperties()
	if len(parentProperties) == 0 {
		return
	}
	dispatcher.ApplyCustomProperties(structValuesToStringMap(parentProperties))
}

type Execution struct {
	TaskID         string
	ExecutorInput  *pipelinespec.ExecutorInput
	IterationCount *int  // number of iterations, -1 means not an iterator
	Condition      *bool // true -> trigger the task, false -> not trigger the task, nil -> the task is unconditional

	// only specified when this is a Container execution
	Cached       *bool
	PodSpecPatch string
}

func (e *Execution) WillTrigger() bool {
	if e == nil || e.Condition == nil {
		return true
	}
	return *e.Condition
}

// getPodResource will accept the new field that accepts placeholders (e.g. resourceMemoryLimit) and the old float64
// field (e.g. memoryLimit) and return the resolved value as a Quantity. If the returned Quantity is nil, it was not set
// by the user. If the new field is set, the old field is ignored.
func getPodResource(
	new string, old float64, executorInput *pipelinespec.ExecutorInput, oldFmtStr string,
) (*k8sres.Quantity, error) {
	var resolved string

	switch {
	case new != "":
		var err error

		resolved, err = resolver.ResolveParameterOrPipelineChannel(new, executorInput)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve executor input when retrieving pod resource: %w", err)
		}
	case old != 0:
		resolved = fmt.Sprintf(oldFmtStr, old)
	default:
		return nil, nil
	}

	q, err := k8sres.ParseQuantity(resolved)
	if err != nil {
		return nil, err
	}

	return &q, nil
}

// getTaskConfigOptions inspects the component's task config passthroughs and returns two maps:
// 1) fields enabled for passthrough
// 2) fields that should apply to the task pod
//
// If the component does not specify a passthrough, then all fields apply to the task pod and no fields are passthrough
// enabled.
func getTaskConfigOptions(
	componentSpec *pipelinespec.ComponentSpec,
) (map[pipelinespec.TaskConfigPassthroughType_TaskConfigPassthroughTypeEnum]bool,
	map[pipelinespec.TaskConfigPassthroughType_TaskConfigPassthroughTypeEnum]bool,
) {
	passthroughEnabled := map[pipelinespec.TaskConfigPassthroughType_TaskConfigPassthroughTypeEnum]bool{}
	// setOnTask contains all possible fields even if they are not in the passthrough list.
	setOnPod := map[pipelinespec.TaskConfigPassthroughType_TaskConfigPassthroughTypeEnum]bool{
		pipelinespec.TaskConfigPassthroughType_RESOURCES:                  true,
		pipelinespec.TaskConfigPassthroughType_ENV:                        true,
		pipelinespec.TaskConfigPassthroughType_KUBERNETES_AFFINITY:        true,
		pipelinespec.TaskConfigPassthroughType_KUBERNETES_TOLERATIONS:     true,
		pipelinespec.TaskConfigPassthroughType_KUBERNETES_NODE_SELECTOR:   true,
		pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES:         true,
		pipelinespec.TaskConfigPassthroughType_KUBERNETES_RESOURCE_CLAIMS: true,
	}

	if componentSpec == nil {
		return passthroughEnabled, setOnPod
	}

	// If the component specifies a passthrough, then we don't set fields on the pod unless apply_to_task
	// is true.
	if len(componentSpec.GetTaskConfigPassthroughs()) != 0 {
		for field := range setOnPod {
			passthroughEnabled[field] = false
		}
	}

	for _, pt := range componentSpec.GetTaskConfigPassthroughs() {
		field := pt.GetField()
		passthroughEnabled[field] = true
		setOnPod[field] = pt.GetApplyToTask()
	}

	return passthroughEnabled, setOnPod
}

// initPodSpecPatch generates a strategic merge patch for pod spec; it is merged
// to the container base template generated in compiler/container.go. Therefore, only
// dynamic values are patched here. The volume mounts / configmap mounts are
// defined in the compiler because they are static.
func initPodSpecPatch(
	container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec,
	componentSpec *pipelinespec.ComponentSpec,
	executorInput *pipelinespec.ExecutorInput,
	taskID string,
	parentTaskID string,
	pipelineName string,
	runID string,
	runName string,
	pipelineLogLevel string,
	publishLogs string,
	cacheDisabled string,
	taskConfig *TaskConfig,
	fingerPrint string,
	iterationIndex *int,
	taskName string,
	mlPipelineTLSEnabled bool,
	caCertPath string,
	mlPipelineServerAddress string,
	mlPipelineServerPort string,
	pluginEnvVars any,
	proxyConfig proxy.Config,
) (*k8score.PodSpec, error) {
	pluginEnvVarSlice := make([]k8score.EnvVar, 0)
	switch typedEnvVars := pluginEnvVars.(type) {
	case nil:
	case map[string]string:
		pluginEnvVarSlice = make([]k8score.EnvVar, 0, len(typedEnvVars))
		for envVar, val := range typedEnvVars {
			pluginEnvVarSlice = append(pluginEnvVarSlice, k8score.EnvVar{Name: envVar, Value: val})
		}
	case []k8score.EnvVar:
		pluginEnvVarSlice = append(pluginEnvVarSlice, typedEnvVars...)
	default:
		return nil, fmt.Errorf("unexpected plugin env var type %T", pluginEnvVars)
	}
	executorInputJSON, err := protojson.Marshal(executorInput)
	if err != nil {
		return nil, fmt.Errorf("failed to init podSpecPatch: %w", err)
	}

	// Convert environment variables
	userEnvVar := make([]k8score.EnvVar, 0)
	for _, envVar := range container.GetEnv() {
		if err := validateReservedRuntimeEnvVar(envVar.GetName()); err != nil {
			return nil, err
		}
		userEnvVar = append(userEnvVar, k8score.EnvVar{Name: envVar.GetName(), Value: envVar.GetValue()})
	}

	// Append necessary env variables for task-level plugin(s).
	userEnvVar = append(userEnvVar, pluginEnvVarSlice...)

	if proxyConfig != nil {
		userEnvVar = append(userEnvVar, proxyConfig.GetEnvVars()...)
	}

	setOnTaskConfig, setOnPod := getTaskConfigOptions(componentSpec)

	// Always set setOnTaskConfig to an empty map if taskConfig is nil to avoid nil pointer dereference.
	if taskConfig == nil {
		setOnTaskConfig = map[pipelinespec.TaskConfigPassthroughType_TaskConfigPassthroughTypeEnum]bool{}
	}

	userCmdArgs, err := resolveContainerCommandAndArgs(container, componentSpec, executorInput)
	if err != nil {
		return nil, err
	}
	launcherCmd := []string{
		component.KFPLauncherPath,
		// Pass executor_type explicitly rather than relying on the launcher's default.
		"--executor_type", "container",
		"--pipeline_name", pipelineName,
		"--run_id", runID,
		"--task_id", fmt.Sprintf("%v", taskID),
		"--parent_task_id", fmt.Sprintf("%v", parentTaskID),
		"--executor_input", string(executorInputJSON),
		"--namespace",
		fmt.Sprintf("$(%s)", component.EnvNamespace),
		"--pod_name",
		fmt.Sprintf("$(%s)", component.EnvPodName),
		"--pod_uid",
		fmt.Sprintf("$(%s)", component.EnvPodUID),
		"--ml_pipeline_server_address", mlPipelineServerAddress,
		"--ml_pipeline_server_port", mlPipelineServerPort,
		"--publish_logs", publishLogs,
		"--fingerprint", fingerPrint,
		"--task_name", taskName,
	}
	launcherCmd = append(launcherCmd,
		"--ml_pipeline_tls_enabled="+strconv.FormatBool(mlPipelineTLSEnabled),
		"--ca_cert_path", caCertPath,
		"--cache_disabled="+strconv.FormatBool(cacheDisabled == "true"),
		"--log_level", pipelineLogLevel,
	)
	if iterationIndex != nil {
		launcherCmd = append(launcherCmd, "--iteration_index", fmt.Sprintf("%v", *iterationIndex))
	}
	launcherCmd = append(launcherCmd, "--") // separater before user command and args
	res := k8score.ResourceRequirements{
		Limits:   map[k8score.ResourceName]k8sres.Quantity{},
		Requests: map[k8score.ResourceName]k8sres.Quantity{},
	}

	memoryLimit, err := getPodResource(
		container.GetResources().GetResourceMemoryLimit(),
		container.GetResources().GetMemoryLimit(),
		executorInput,
		"%vG",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to init podSpecPatch: %w", err)
	}
	if memoryLimit != nil {
		res.Limits[k8score.ResourceMemory] = *memoryLimit
	}

	memoryRequest, err := getPodResource(
		container.GetResources().GetResourceMemoryRequest(),
		container.GetResources().GetMemoryRequest(),
		executorInput,
		"%vG",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to init podSpecPatch: %w", err)
	}
	if memoryRequest != nil {
		res.Requests[k8score.ResourceMemory] = *memoryRequest
	}

	cpuLimit, err := getPodResource(
		container.GetResources().GetResourceCpuLimit(),
		container.GetResources().GetCpuLimit(),
		executorInput,
		"%v",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to init podSpecPatch: %w", err)
	}
	if cpuLimit != nil {
		res.Limits[k8score.ResourceCPU] = *cpuLimit
	}

	cpuRequest, err := getPodResource(
		container.GetResources().GetResourceCpuRequest(),
		container.GetResources().GetCpuRequest(),
		executorInput,
		"%v",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to init podSpecPatch: %w", err)
	}
	if cpuRequest != nil {
		res.Requests[k8score.ResourceCPU] = *cpuRequest
	}

	accelerator := container.GetResources().GetAccelerator()
	if accelerator != nil {
		var acceleratorType string
		if accelerator.GetResourceType() != "" {
			acceleratorType, err = resolver.ResolveParameterOrPipelineChannel(accelerator.GetResourceType(), executorInput)
			if err != nil {
				return nil, fmt.Errorf("failed to init podSpecPatch: %w", err)
			}
		} else if accelerator.GetType() != "" {
			acceleratorType = accelerator.GetType()
		}

		var acceleratorCount string

		if accelerator.GetResourceCount() != "" {
			var err error

			acceleratorCount, err = resolver.ResolveParameterOrPipelineChannel(accelerator.GetResourceCount(), executorInput)
			if err != nil {
				return nil, fmt.Errorf("failed to init podSpecPatch: %w", err)
			}
		} else if accelerator.Count > 0 {
			acceleratorCount = fmt.Sprintf("%v", accelerator.GetCount())
		}

		if acceleratorType != "" && acceleratorCount != "" {
			q, err := k8sres.ParseQuantity(acceleratorCount)
			if err != nil {
				return nil, fmt.Errorf("failed to init podSpecPatch: %w", err)
			}
			res.Limits[k8score.ResourceName(acceleratorType)] = q
		}
	}

	containerImage, err := resolver.ResolveParameterOrPipelineChannel(container.Image, executorInput)
	if err != nil {
		return nil, fmt.Errorf("failed to init podSpecPatch: %w", err)
	}

	podSpec := &k8score.PodSpec{
		Containers: []k8score.Container{{
			Name:    "main", // argo task user container is always called "main"
			Command: launcherCmd,
			Args:    userCmdArgs,
			Image:   containerImage,
		}},
	}

	// Always add KFP_POD_NAME and KFP_POD_UID environment variables using downward API
	// These are required for the launcher to function properly
	kfpEnvVars := []k8score.EnvVar{
		{
			Name: component.EnvPodName,
			ValueFrom: &k8score.EnvVarSource{
				FieldRef: &k8score.ObjectFieldSelector{
					FieldPath: "metadata.name",
				},
			},
		},
		{
			Name: component.EnvPodUID,
			ValueFrom: &k8score.EnvVarSource{
				FieldRef: &k8score.ObjectFieldSelector{
					FieldPath: "metadata.uid",
				},
			},
		},
		{
			Name: component.EnvNamespace,
			ValueFrom: &k8score.EnvVarSource{
				FieldRef: &k8score.ObjectFieldSelector{
					FieldPath: "metadata.namespace",
				},
			},
		},
	}

	if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_ENV] {
		taskConfig.Env = userEnvVar
	}

	if setOnPod[pipelinespec.TaskConfigPassthroughType_ENV] {
		podSpec.Containers[0].Env = userEnvVar
	}

	// Always append KFP environment variables to the pod spec
	podSpec.Containers[0].Env = append(podSpec.Containers[0].Env, kfpEnvVars...)

	if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_RESOURCES] {
		taskConfig.Resources = res
	}

	if setOnPod[pipelinespec.TaskConfigPassthroughType_RESOURCES] {
		podSpec.Containers[0].Resources = res
	}

	modelcarEnvVar := slices.Clone(podSpec.Containers[0].Env)
	if len(pluginEnvVarSlice) > 0 {
		pluginEnvVarNames := make(map[string]struct{}, len(pluginEnvVarSlice))
		for _, envVar := range pluginEnvVarSlice {
			pluginEnvVarNames[envVar.Name] = struct{}{}
		}
		modelcarEnvVar = slices.DeleteFunc(modelcarEnvVar, func(envVar k8score.EnvVar) bool {
			_, ok := pluginEnvVarNames[envVar.Name]
			return ok
		})
	}
	if err := addModelcarsToPodSpec(executorInput.GetInputs().GetArtifacts(), modelcarEnvVar, podSpec); err != nil {
		return nil, fmt.Errorf("failed to add modelcars to the pod spec: %w", err)
	}

	if NeedsWorkspaceMount(executorInput) {
		// Validate that no user volume mounts conflict with the workspace
		if err := validateVolumeMounts(podSpec); err != nil {
			return nil, fmt.Errorf("failed to validate volume mounts: %w", err)
		}

		if runName == "" {
			return nil, fmt.Errorf("failed to init podSpecPatch: run name is required when workspace is used")
		}

		pvcName := GetWorkspacePVCName(runName)

		workspaceVolume, workspaceVolumeMount := getWorkspaceMount(pvcName)

		if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES] {
			taskConfig.Volumes = append(taskConfig.Volumes, workspaceVolume)
			taskConfig.VolumeMounts = append(taskConfig.VolumeMounts, workspaceVolumeMount)
		}

		if setOnPod[pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES] {
			podSpec.Volumes = append(podSpec.Volumes, workspaceVolume)
			podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, workspaceVolumeMount)
		}
	}

	return podSpec, nil
}

// ResolveContainer returns a copy of the container with its image, command and
// arguments resolved against the executor input: image parameters, structured
// arguments (Concat, IfPresent) and input placeholders.
//
// Output placeholders are left for the caller. Runtimes that execute the
// container themselves call this instead of building a pod.
func ResolveContainer(
	container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec,
	componentSpec *pipelinespec.ComponentSpec,
	executorInput *pipelinespec.ExecutorInput,
) (*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec, error) {
	image, err := resolver.ResolveParameterOrPipelineChannel(container.GetImage(), executorInput)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the container image: %w", err)
	}
	command, args, err := resolveCommandAndArgs(container, componentSpec, executorInput)
	if err != nil {
		return nil, err
	}
	resolved := proto.Clone(container).(*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec)
	resolved.Image, resolved.Command, resolved.Args = image, command, args
	return resolved, nil
}

func resolveContainerCommandAndArgs(
	container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec,
	componentSpec *pipelinespec.ComponentSpec,
	executorInput *pipelinespec.ExecutorInput,
) ([]string, error) {
	command, args, err := resolveCommandAndArgs(container, componentSpec, executorInput)
	if err != nil {
		return nil, err
	}
	return append(command, args...), nil
}

// resolveCommandAndArgs resolves the command and arguments, applying the
// component's parameter defaults.
func resolveCommandAndArgs(
	container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec,
	componentSpec *pipelinespec.ComponentSpec,
	executorInput *pipelinespec.ExecutorInput,
) (command, args []string, err error) {
	executorInputWithDefaults, err := component.AddDefaultParams(executorInput, componentSpec)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to apply component parameter defaults: %w", err)
	}
	command, err = resolveContainerArgs(container.GetCommand(), executorInputWithDefaults)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve container command: %w", err)
	}
	args, err = resolveContainerArgs(container.GetArgs(), executorInputWithDefaults)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve container args: %w", err)
	}
	return command, args, nil
}

// NeedsWorkspaceMount checks if the component's input parameters or artifacts
// need the workspace mounted.
func NeedsWorkspaceMount(executorInput *pipelinespec.ExecutorInput) bool {
	// Check if any input parameter, or element of a list parameter, refers to the workspace
	for _, param := range executorInput.GetInputs().GetParameterValues() {
		if strings.Contains(param.GetStringValue(), component.WorkspacePathPlaceholder) || refersToWorkspace(param) {
			return true
		}
	}

	// Check if any input artifact, including any member of a list, has workspace metadata
	for _, artifactList := range executorInput.GetInputs().GetArtifacts() {
		for _, artifact := range artifactList.GetArtifacts() {
			if workspaceVal, ok := artifact.GetMetadata().GetFields()[common.WorkspaceMetadataField]; ok {
				if boolVal, ok := workspaceVal.GetKind().(*structpb.Value_BoolValue); ok && boolVal.BoolValue {
					return true
				}
			}
		}
	}

	return false
}

// refersToWorkspace reports whether a string value, or a string in a list or
// struct value at any depth, contains a path under the workspace mount path
// (see mentionsWorkspacePath). The resolver has already replaced the workspace
// path placeholder in constants and component defaults. A placeholder left in a
// list or struct, such as one from a pipeline input, is passed on as plain text,
// so it needs no mount, and the run may have no workspace.
func refersToWorkspace(value *structpb.Value) bool {
	switch kind := value.GetKind().(type) {
	case *structpb.Value_StringValue:
		return mentionsWorkspacePath(kind.StringValue)
	case *structpb.Value_ListValue:
		for _, element := range kind.ListValue.GetValues() {
			if refersToWorkspace(element) {
				return true
			}
		}
	case *structpb.Value_StructValue:
		for _, field := range kind.StructValue.GetFields() {
			if refersToWorkspace(field) {
				return true
			}
		}
	}
	return false
}

// mentionsWorkspacePath reports whether text holds the workspace mount path as
// a path of its own, such as /kfp-workspace/data or --out=/kfp-workspace/data:
// at the start of text or after a character that cannot be part of a path, and
// followed by "/", the end of text or another character that cannot be part of
// a path, such as a closing quote. A URI or a longer name that only contains
// it, such as s3://bucket/kfp-workspace-backup/x, does not count, since
// mounting the workspace for it fails when the run has no workspace.
func mentionsWorkspacePath(text string) bool {
	for offset := 0; offset < len(text); {
		found := strings.Index(text[offset:], component.WorkspaceMountPath)
		if found < 0 {
			return false
		}
		start := offset + found
		end := start + len(component.WorkspaceMountPath)
		if (start == 0 || !isPathCharacter(text[start-1])) && (end == len(text) || text[end] == '/' || !isPathCharacter(text[end])) {
			return true
		}
		offset = start + 1
	}
	return false
}

// isPathCharacter reports whether c can be part of a path. A colon is not, since
// it separates the paths of a search path such as /kfp-workspace:/opt/lib.
func isPathCharacter(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("/._-~", c) >= 0
}

// getWorkspaceMount gets the workspace volume and volume mount.
func getWorkspaceMount(pvcName string) (k8score.Volume, k8score.VolumeMount) {
	workspaceVolume := k8score.Volume{
		Name: component.WorkspaceVolumeName,
		VolumeSource: k8score.VolumeSource{
			PersistentVolumeClaim: &k8score.PersistentVolumeClaimVolumeSource{
				ClaimName: pvcName,
			},
		},
	}

	workspaceVolumeMount := k8score.VolumeMount{
		Name:      component.WorkspaceVolumeName,
		MountPath: component.WorkspaceMountPath,
	}

	return workspaceVolume, workspaceVolumeMount
}

// addModelcarsToPodSpec will patch the pod spec if there are any input artifacts in the Modelcar format.
// Much of this logic is based on KServe:
// https://github.com/kserve/kserve/blob/v0.14.1/pkg/webhook/admission/pod/storage_initializer_injector.go#L131
func addModelcarsToPodSpec(
	artifacts map[string]*pipelinespec.ArtifactList,
	userEnvVar []k8score.EnvVar,
	podSpec *k8score.PodSpec,
) error {
	// We need to add Modelcar containers and volumes in a deterministic order so that we can have stable naming of
	// containers and volumes. The approach taken is sorting by input artifact name and then leveraging the index
	// as a suffix to Modelcar containers and volumes added to the pod spec. The artifact name cannot be directly used
	// as it may not be a compatible Kubernetes object name.
	modelcarArtifacts := map[string]*pipelinespec.RuntimeArtifact{}
	modelcarArtifactNames := []string{}

	for name, artifactList := range artifacts {
		if len(artifactList.Artifacts) == 0 {
			continue
		}
		// Following the convention of downloadArtifacts in the launcher to look at the entire list.
		for index, artifact := range artifactList.Artifacts {
			inputArtifact := artifact

			// This should ideally verify that this is also a model input artifact, but this metadata doesn't seem to
			// be set on inputArtifact.
			if !strings.HasPrefix(inputArtifact.Uri, "oci://") {
				continue
			}

			artifactName := fmt.Sprintf("%s-%d", name, index)
			modelcarArtifacts[artifactName] = inputArtifact
			modelcarArtifactNames = append(modelcarArtifactNames, artifactName)
		}
	}

	slices.Sort(modelcarArtifactNames)

	// A repeated URI maps to the same mount path, which Kubernetes requires to be
	// unique, so one modelcar serves every input that references it.
	seenURIs := map[string]bool{}
	uniqueNames := modelcarArtifactNames[:0]
	modelcarURIs := []string{}
	for _, name := range modelcarArtifactNames {
		uri := modelcarArtifacts[name].GetUri()
		if !seenURIs[uri] {
			seenURIs[uri] = true
			uniqueNames = append(uniqueNames, name)
			modelcarURIs = append(modelcarURIs, uri)
		}
	}
	modelcarArtifactNames = uniqueNames

	mounts, err := planModelcarMounts(modelcarURIs)
	if err != nil {
		return err
	}
	// Each legacy directory shared by several images gets one writable
	// directory, mounted in the main container and in those images' sidecars.
	sharedLegacyVolumes := map[string]string{}
	sharedLegacyPaths := []string{}
	for _, uri := range modelcarURIs {
		shared := mounts[uri].sharedLegacyPath
		if shared != "" && sharedLegacyVolumes[shared] == "" {
			sharedLegacyVolumes[shared] = fmt.Sprintf("oci-legacy-%d", len(sharedLegacyPaths))
			sharedLegacyPaths = append(sharedLegacyPaths, shared)
		}
	}

	for i, name := range modelcarArtifactNames {
		inputArtifact := modelcarArtifacts[name]
		mount := mounts[inputArtifact.GetUri()]
		localPath := mount.path + "/models"

		// If there is at least one Modelcar image, then shareProcessNamespace must be enabled.
		trueVal := true
		podSpec.ShareProcessNamespace = &trueVal

		image := strings.TrimPrefix(inputArtifact.Uri, "oci://")

		// Match the main container hardening so /proc/<pid>/root access works under shareProcessNamespace.
		allowPrivilegeEscalation := false
		modelcarSecurityContext := &k8score.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivilegeEscalation,
			Capabilities: &k8score.Capabilities{
				Drop: []k8score.Capability{"ALL"},
			},
			SeccompProfile: &k8score.SeccompProfile{
				Type: k8score.SeccompProfileTypeRuntimeDefault,
			},
		}

		podSpec.InitContainers = append(
			podSpec.InitContainers,
			k8score.Container{
				Name:  fmt.Sprintf("oci-prepull-%d", i),
				Image: image,
				Command: []string{
					"sh",
					"-c",
					// Check that the expected models directory exists
					// Taken from KServe:
					// https://github.com/kserve/kserve/blob/v0.14.1/pkg/webhook/admission/pod/storage_initializer_injector.go#L732
					"echo 'Pre-fetching modelcar " + image + ": ' && [ -d /models ] && " +
						"[ \"$$(ls -A /models)\" ] && echo 'OK ... Prefetched and valid (/models exists)' || " +
						"(echo 'NOK ... Prefetched but modelcar is invalid (/models does not exist or is empty)' && " +
						" exit 1)",
				},
				Env:                      userEnvVar,
				SecurityContext:          modelcarSecurityContext,
				TerminationMessagePolicy: k8score.TerminationMessageFallbackToLogsOnError,
			},
		)

		volumeName := fmt.Sprintf("oci-%d", i)

		podSpec.Volumes = append(
			podSpec.Volumes,
			k8score.Volume{
				Name: volumeName,
				VolumeSource: k8score.VolumeSource{
					EmptyDir: &k8score.EmptyDirVolumeSource{},
				},
			},
		)

		mountPath := mount.path

		emptyDirVolumeMount := k8score.VolumeMount{
			Name:      volumeName,
			MountPath: mountPath,
		}

		podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, emptyDirVolumeMount)
		if mount.legacyPath != "" {
			legacyVolumeMount := emptyDirVolumeMount
			legacyVolumeMount.MountPath = mount.legacyPath
			podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, legacyVolumeMount)
		}
		sidecarVolumeMounts := []k8score.VolumeMount{emptyDirVolumeMount}
		if mount.sharedLegacyPath != "" {
			sidecarVolumeMounts = append(sidecarVolumeMounts, k8score.VolumeMount{
				Name:      sharedLegacyVolumes[mount.sharedLegacyPath],
				MountPath: mount.sharedLegacyPath,
			})
		}

		podSpec.Containers = append(
			podSpec.Containers,
			k8score.Container{
				Name:                     fmt.Sprintf("oci-%d", i),
				Image:                    image,
				ImagePullPolicy:          "IfNotPresent",
				Env:                      userEnvVar,
				VolumeMounts:             sidecarVolumeMounts,
				SecurityContext:          modelcarSecurityContext,
				Command:                  []string{"sh", "-c", modelcarSidecarScript(localPath, mountPath, mount.sharedLegacyPath)},
				TerminationMessagePolicy: k8score.TerminationMessageFallbackToLogsOnError,
			},
		)
	}

	for _, shared := range sharedLegacyPaths {
		volumeName := sharedLegacyVolumes[shared]
		podSpec.Volumes = append(podSpec.Volumes, k8score.Volume{
			Name:         volumeName,
			VolumeSource: k8score.VolumeSource{EmptyDir: &k8score.EmptyDirVolumeSource{}},
		})
		podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, k8score.VolumeMount{
			Name:      volumeName,
			MountPath: shared,
		})
	}
	return nil
}

// modelcarSidecarScript links the model into the modelcar mount and then waits
// until the launcher creates launcher-complete there.
//
// $$$$ gets escaped by YAML to $$, which is the current PID. Waiting for a file
// avoids having the main container signal the sleep process, which would need
// the SYS_PTRACE capability that security context restrictions may remove.
// This approach is inspired by KServe:
// https://github.com/kserve/kserve/blob/v0.14.1/pkg/webhook/admission/pod/storage_initializer_injector.go#L732
//
// When other images share this image's legacy /oci directory, the script also
// makes models in that directory a symlink to itself. A launcher that only
// knows /oci paths then fails to stat the model instead of waiting for it
// forever, and the completion file it writes there also ends the wait.
func modelcarSidecarScript(localPath, mountPath, sharedLegacyPath string) string {
	if sharedLegacyPath == "" {
		return fmt.Sprintf(
			"ln -s /proc/$$$$/root/models \"%s\" && "+
				"echo \"Running Modelcar container...\" && "+
				"until [ -f \"%s/launcher-complete\" ]; do sleep 1; done",
			localPath, mountPath,
		)
	}
	return fmt.Sprintf(
		"ln -s /proc/$$$$/root/models \"%s\" && "+
			"{ ln -s models \"%s/models\" 2>/dev/null || true; } && "+
			"echo \"Running Modelcar container. Other images share %s, so launchers and SDKs that only use /oci paths cannot load this model.\" && "+
			"until [ -f \"%s/launcher-complete\" ] || [ -f \"%s/launcher-complete\" ]; do sleep 1; done",
		localPath, sharedLegacyPath, sharedLegacyPath, mountPath, sharedLegacyPath,
	)
}

// modelcarMount is where a modelcar volume is mounted in the main container.
type modelcarMount struct {
	// path is the directory that the launcher and current SDKs use.
	path string
	// legacyPath is the /oci directory that older SDKs use. It is empty when
	// another image in the pod maps to the same directory.
	legacyPath string
	// sharedLegacyPath is the /oci directory that older SDKs use when other
	// images in the pod map to it too. No model is mounted there.
	sharedLegacyPath string
}

// planModelcarMounts returns the mount directories for each distinct oci:// URI.
// Older SDKs replace every "/" in the image reference with "_", so the driver
// also mounts that directory whenever exactly one image in the pod maps to it.
// Otherwise no model is mounted there, so an older SDK or launcher fails
// instead of reading another image's model.
func planModelcarMounts(uris []string) (map[string]modelcarMount, error) {
	mounts := make(map[string]modelcarMount, len(uris))
	legacyOwners := map[string]int{}
	for _, uri := range uris {
		localPath, err := component.LocalPathForURI(uri)
		if err != nil {
			return nil, err
		}
		legacyLocalPath, err := component.LegacyOCILocalPath(uri)
		if err != nil {
			return nil, err
		}
		mount := modelcarMount{
			path:       strings.TrimSuffix(localPath, "/models"),
			legacyPath: strings.TrimSuffix(legacyLocalPath, "/models"),
		}
		mounts[uri] = mount
		legacyOwners[mount.legacyPath]++
	}
	for uri, mount := range mounts {
		if legacyOwners[mount.legacyPath] > 1 {
			mount.sharedLegacyPath = mount.legacyPath
			mount.legacyPath = ""
			mounts[uri] = mount
		}
	}
	return mounts, nil
}

// provisionOutputs prepares the executorInputs.Outputs field for the executor.
// This is done by computing the executor output file path and setting the
// executorInputs.Outputs fields to point to it.
//
// The executor output file is a JSON file that contains the executor output
// parameters and artifacts.
//
// The executor output file is written to the executor output directory, which
// is a directory under the task root. The executor output directory is
// determined by the executor output file path.
func provisionOutputs(
	pipelineRoot,
	taskName string,
	outputsSpec *pipelinespec.ComponentOutputsSpec,
	prefix string,
	publishOutput string,
) *pipelinespec.ExecutorInput_Outputs {
	outputs := &pipelinespec.ExecutorInput_Outputs{
		Artifacts:  make(map[string]*pipelinespec.ArtifactList),
		Parameters: make(map[string]*pipelinespec.ExecutorInput_OutputParameter),
	}
	artifacts := outputsSpec.GetArtifacts()

	// TODO: Check if there's a more idiomatic way to handle this.
	if publishOutput == "true" {
		// Add a placeholder for a log artifact that will be written to by the
		// subsequent executor.
		if artifacts == nil {
			artifacts = make(map[string]*pipelinespec.ComponentOutputsSpec_ArtifactSpec)
		}
		artifacts["executor-logs"] = &pipelinespec.ComponentOutputsSpec_ArtifactSpec{
			ArtifactType: &pipelinespec.ArtifactTypeSchema{
				Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
					SchemaTitle: "system.Artifact",
				},
			},
		}
	}

	// Compute a task-root remote URI that will serve as the base for all
	// output artifacts and the executor output file. This enables Pythonic
	// artifacts (dsl.get_uri) by allowing the SDK to infer the task root from
	// the executor output file's directory (set below) and convert it back to
	// a remote URI at runtime.
	taskRootRemote := util.GenerateOutputURI(pipelineRoot, []string{taskName, prefix}, false)

	// Set per-artifact output URIs under the task root.
	for name, artifact := range artifacts {
		outputs.Artifacts[name] = &pipelinespec.ArtifactList{
			Artifacts: []*pipelinespec.RuntimeArtifact{
				{
					// Required by Pythonic artifacts to avoid a key error in the SDK.
					Name: name,
					// Do not preserve the query string for output artifacts, as otherwise
					// they'd appear in file and artifact names.
					Uri:      util.GenerateOutputURI(taskRootRemote, []string{name}, false),
					Type:     artifact.GetArtifactType(),
					Metadata: artifact.GetMetadata(),
				},
			},
		}
	}

	for name := range outputsSpec.GetParameters() {
		outputs.Parameters[name] = &pipelinespec.ExecutorInput_OutputParameter{
			OutputFile: fmt.Sprintf("/tmp/kfp/outputs/%s", name),
		}
	}

	// Place the executor output file under localTaskRoot to enable Pythonic artifacts. The SDK's pythonic artifact
	// runtime derives CONTAINER_TASK_ROOT from the directory of OutputFile to use it in dsl.get_uri.
	if localTaskRoot, err := component.LocalPathForURI(taskRootRemote); err == nil {
		outputs.OutputFile = path.Join(localTaskRoot, "output_metadata.json")
	} else {
		// Fallback to legacy path if the pipeline root scheme is not recognized.
		outputs.OutputFile = component.OutputMetadataFilepath
	}
	return outputs
}

func validateVolumeMounts(podSpec *k8score.PodSpec) error {
	// Validate that no user volume mounts conflict with the workspace mount path or volume name
	for _, container := range podSpec.Containers {
		for _, mount := range container.VolumeMounts {
			if strings.HasPrefix(mount.MountPath, component.WorkspaceMountPath) {
				return fmt.Errorf("user volume mount at %s conflicts with workspace mount at %s", mount.MountPath, component.WorkspaceMountPath)
			}

			if mount.Name == component.WorkspaceVolumeName {
				return fmt.Errorf("user volume mount name %s conflicts with workspace volume name %s", mount.Name, component.WorkspaceVolumeName)
			}
		}
	}

	return nil
}
