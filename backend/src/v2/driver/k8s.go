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
	"strings"

	"github.com/google/uuid"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	securitycontext "github.com/kubeflow/pipelines/backend/src/common/security_context"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/client_manager"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/resolver"
	"github.com/kubeflow/pipelines/kubernetes_platform/go/kubernetesplatform"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	k8score "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8sres "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var accessModeMap = map[string]k8score.PersistentVolumeAccessMode{
	"ReadWriteOnce":    k8score.ReadWriteOnce,
	"ReadOnlyMany":     k8score.ReadOnlyMany,
	"ReadWriteMany":    k8score.ReadWriteMany,
	"ReadWriteOncePod": k8score.ReadWriteOncePod,
}

var dummyImages = map[string]string{
	"argostub/createpvc": "create PVC",
	"argostub/deletepvc": "delete PVC",
}

func validateResourceClaimTemplateName(templateName *string) error {
	if templateName == nil || *templateName == "" {
		return fmt.Errorf("resourceClaimTemplateName must be non-empty in resource claim")
	}
	return nil
}

// kubernetesPlatformOps() carries out the Kubernetes-specific operations, such as create PVC,
// delete PVC, etc. In these operations we skip the launcher due to there being no user container.
// It also prepublishes and publishes the execution, which are usually done in the launcher.
func kubernetesPlatformOps(ctx context.Context, clientManager client_manager.ClientManagerInterface, execution *Execution, taskToCreate *apiV2.PipelineTask, opts *common.Options, defaultInjectedInputs map[string]bool) (err error) {
	log := driverLogger(ctx)
	dispatcher := opts.PluginDispatcher
	if dispatcher == nil {
		dispatcher = plugins.NoOpDispatcher{}
	}
	applyParentPluginCustomProperties(dispatcher, opts.ParentTask)
	taskPluginInfo := &plugins.TaskInfo{Name: opts.TaskName}
	pluginStartResult, dispatchErr := dispatcher.OnTaskStart(ctx, taskPluginInfo)
	if dispatchErr != nil {
		log.Errorf("Failed to dispatch task start: %v", dispatchErr)
	} else if pluginStartResult != nil {
		statusMetadata := taskToCreate.GetStatusMetadata()
		if statusMetadata == nil {
			statusMetadata = &apiV2.PipelineTask_StatusMetadata{}
		}
		statusMetadata.CustomProperties = stringMapToStructValues(pluginStartResult.CustomProperties)
		taskToCreate.StatusMetadata = statusMetadata
	}

	var finalizedTask *apiV2.PipelineTask
	defer func() {
		state := apiV2.PipelineTask_SUCCEEDED
		if err != nil {
			state = apiV2.PipelineTask_FAILED
		} else if finalizedTask != nil && finalizedTask.GetState() == apiV2.PipelineTask_CACHED {
			state = apiV2.PipelineTask_CACHED
		}
		taskPluginInfo.UpdateTaskInfoWithMetadata(
			state,
			nil,
			parameterValuesToInterfaces(execution.ExecutorInput.GetInputs().GetParameterValues()),
		)
		if dispatchErr := dispatcher.OnTaskEnd(ctx, taskPluginInfo); dispatchErr != nil {
			log.Errorf("failed to dispatch task end: %v", dispatchErr)
		}
	}()
	switch opts.Container.Image {
	case "argostub/createpvc":
		err = createPVCTask(ctx, clientManager, execution, opts, taskToCreate, defaultInjectedInputs)
		if err != nil {
			return err
		}
		var getTaskErr error
		finalizedTask, getTaskErr = clientManager.KFPAPIClient().GetTask(ctx, &apiV2.GetTaskRequest{
			TaskId: execution.TaskID,
			RunId:  taskToCreate.GetRunId(),
		})
		if getTaskErr != nil {
			return fmt.Errorf("failed to load finalized create-PVC task: %w", getTaskErr)
		}
		if isSuccessfulTerminalTask(finalizedTask) && len(finalizedTask.GetOutputs().GetParameters()) > 0 {
			if err := component.PropagateOutputsUpDAGForTask(ctx, component.OutputPropagationOptions{
				Run:          opts.Run,
				Task:         finalizedTask,
				ParentTask:   opts.ParentTask,
				ScopePath:    opts.ScopePath,
				PipelineSpec: opts.ScopePath.GetPipelineSpecStruct(),
			}, clientManager); err != nil {
				return fmt.Errorf("failed to propagate create-PVC outputs: %w", err)
			}
		}
	case "argostub/deletepvc":
		if err = deletePVCTask(ctx, clientManager, execution, opts, taskToCreate); err != nil {
			return err
		}
	default:
		err = fmt.Errorf("unknown image name %s for Kubernetes-specific operations", opts.Container.Image)
		return err
	}
	if finalizedTask == nil && execution.TaskID != "" {
		var getTaskErr error
		finalizedTask, getTaskErr = clientManager.KFPAPIClient().GetTask(ctx, &apiV2.GetTaskRequest{
			TaskId: execution.TaskID,
			RunId:  taskToCreate.GetRunId(),
		})
		if getTaskErr != nil {
			return fmt.Errorf("failed to load finalized Kubernetes platform task: %w", getTaskErr)
		}
	}
	// Copy finalized state onto the caller's task pointer so Container's
	// deferred UpdateStatuses sees a terminal leaf (create/delete PVC paths
	// must not rebind their local taskToCreate away from this pointer).
	if finalizedTask != nil {
		overwritePipelineTask(taskToCreate, finalizedTask)
	}
	return nil
}

// GetWorkspacePVCName gets the name of the workspace PVC for a given run name. runName is the resolved Argo Workflows
// variable of {{workflow.name}}
func GetWorkspacePVCName(runName string) string {
	return fmt.Sprintf("%s-%s", runName, component.WorkspaceVolumeName)
}

// Extends the PodSpec to include Kubernetes-specific executor config.
// inputParams is a map of the input parameter name to a resolvable value.
func extendPodSpecPatch(
	ctx context.Context,
	podSpec *k8score.PodSpec,
	opts common.Options,
	inputParams []*apiV2.PipelineTask_InputOutputs_IOParameter,
	taskConfig *TaskConfig,
) error {
	log := driverLogger(ctx)
	kubernetesExecutorConfig := opts.KubernetesExecutorConfig

	setOnTaskConfig, setOnPod := getTaskConfigOptions(opts.Component)

	// Always set setOnTaskConfig to an empty map if taskConfig is nil to avoid nil pointer dereference.
	if taskConfig == nil {
		setOnTaskConfig = map[pipelinespec.TaskConfigPassthroughType_TaskConfigPassthroughTypeEnum]bool{}
	}

	// Return an error if the podSpec has no user container.
	if len(podSpec.Containers) == 0 {
		return errors.New("failed to patch the pod with kubernetes-specific config due to missing user container")
	}

	// Get volume mount information
	if kubernetesExecutorConfig.GetPvcMount() != nil {
		volumeMounts, volumes, err := makeVolumeMountPatch(opts, kubernetesExecutorConfig.GetPvcMount(), inputParams)
		if err != nil {
			return fmt.Errorf("failed to extract volume mount info: %w", err)
		}

		if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES] {
			taskConfig.VolumeMounts = append(taskConfig.VolumeMounts, volumeMounts...)
			taskConfig.Volumes = append(taskConfig.Volumes, volumes...)
		}

		if setOnPod[pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES] {
			podSpec.Volumes = append(podSpec.Volumes, volumes...)
			// We assume that the user container always gets executed first within a pod.
			podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, volumeMounts...)
		}
	}

	// Get image pull policy
	pullPolicy := kubernetesExecutorConfig.GetImagePullPolicy()
	if pullPolicy != "" {
		policies := []string{"Always", "Never", "IfNotPresent"}
		found := false
		for _, value := range policies {
			if value == pullPolicy {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unsupported value: %s. ImagePullPolicy should be one of 'Always', 'Never' or 'IfNotPresent'", pullPolicy)
		}
		// We assume that the user container always gets executed first within a pod.
		podSpec.Containers[0].ImagePullPolicy = k8score.PullPolicy(pullPolicy)
	}

	// Get node selector information
	if kubernetesExecutorConfig.GetNodeSelector() != nil {
		var nodeSelector map[string]string
		// skipNodeSelector marks when the node selector input resolved to a null optional
		// value. In that case we avoid appending an empty selector to the pod spec.
		skipNodeSelector := false
		if kubernetesExecutorConfig.GetNodeSelector().GetNodeSelectorJson() != nil {
			err := resolver.ResolveK8sJSONParameter(
				opts, kubernetesExecutorConfig.GetNodeSelector().GetNodeSelectorJson(),
				inputParams, &nodeSelector)
			if err != nil {
				if errors.Is(err, resolver.ErrResolvedParameterNull) {
					skipNodeSelector = true
				} else {
					return fmt.Errorf("failed to resolve node selector: %w", err)
				}
			}
		} else {
			nodeSelector = kubernetesExecutorConfig.GetNodeSelector().GetLabels()
		}

		if !skipNodeSelector {
			if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_KUBERNETES_NODE_SELECTOR] {
				taskConfig.NodeSelector = nodeSelector
			}

			if setOnPod[pipelinespec.TaskConfigPassthroughType_KUBERNETES_NODE_SELECTOR] {
				podSpec.NodeSelector = nodeSelector
			}
		}
	}

	if tolerations := kubernetesExecutorConfig.GetTolerations(); tolerations != nil {
		var k8sTolerations []k8score.Toleration

		log.Infof("Tolerations passed: %+v", tolerations)

		for _, toleration := range tolerations {
			if toleration != nil {
				k8sToleration := &k8score.Toleration{}
				if toleration.TolerationJson != nil {
					resolvedParam, _, err := resolver.ResolveInputParameter(opts, toleration.GetTolerationJson(), inputParams)
					if err != nil {
						if errors.Is(err, resolver.ErrResolvedParameterNull) {
							continue // Skip applying the patch for this null/optional parameter
						}
						return fmt.Errorf("failed to resolve toleration: %w", err)
					}

					// TolerationJson can be either a single toleration or list of tolerations
					// the field accepts both, and in both cases the tolerations are appended
					// to the total executor pod toleration list.
					var paramJSON []byte
					isSingleToleration := resolvedParam.GetValue().GetStructValue() != nil
					isListToleration := resolvedParam.GetValue().GetListValue() != nil
					if isSingleToleration {
						structVal := resolvedParam.GetValue().GetStructValue()
						if structVal != nil && len(structVal.Fields) > 0 {
							paramJSON, err = resolvedParam.GetValue().GetStructValue().MarshalJSON()
							if err != nil {
								return err
							}
							var singleToleration k8score.Toleration
							if err = json.Unmarshal(paramJSON, &singleToleration); err != nil {
								return fmt.Errorf("failed to marshal single toleration to json: %w", err)
							}
							k8sTolerations = append(k8sTolerations, singleToleration)
						} else {
							log.Trace("encountered empty tolerations struct, ignoring.")
						}
					} else if isListToleration {
						listVal := resolvedParam.GetValue().GetListValue()
						if listVal != nil && len(listVal.Values) > 0 {
							paramJSON, err = resolvedParam.GetValue().GetListValue().MarshalJSON()
							if err != nil {
								return err
							}
							var k8sTolerationsList []k8score.Toleration
							if err = json.Unmarshal(paramJSON, &k8sTolerationsList); err != nil {
								return fmt.Errorf("failed to marshal list toleration to json: %w", err)
							}
							k8sTolerations = append(k8sTolerations, k8sTolerationsList...)
						} else {
							log.Trace("encountered empty tolerations list, ignoring.")
						}
					} else {
						return fmt.Errorf("encountered unexpected toleration proto value, must be either struct or list type")
					}
				} else {
					k8sToleration.Key = toleration.Key
					k8sToleration.Operator = k8score.TolerationOperator(toleration.Operator)
					k8sToleration.Value = toleration.Value
					k8sToleration.Effect = k8score.TaintEffect(toleration.Effect)
					k8sToleration.TolerationSeconds = toleration.TolerationSeconds
					k8sTolerations = append(k8sTolerations, *k8sToleration)
				}

			}
		}
		if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_KUBERNETES_TOLERATIONS] {
			taskConfig.Tolerations = k8sTolerations
		}

		if setOnPod[pipelinespec.TaskConfigPassthroughType_KUBERNETES_TOLERATIONS] {
			podSpec.Tolerations = k8sTolerations
		}
	}

	// Get pod resource claims (DRA)
	if podResourceClaims := kubernetesExecutorConfig.GetPodResourceClaims(); podResourceClaims != nil {
		var k8sClaims []k8score.PodResourceClaim

		for _, claim := range podResourceClaims {
			if claim == nil {
				continue
			}
			if claim.ResourceClaimJson != nil {
				resolvedParam, _, err := resolver.ResolveInputParameter(opts, claim.GetResourceClaimJson(), inputParams)
				if err != nil {
					if errors.Is(err, resolver.ErrResolvedParameterNull) {
						continue
					}
					return fmt.Errorf("failed to resolve resource claim: %w", err)
				}

				switch {
				case resolvedParam.GetValue().GetStructValue() != nil:
					structVal := resolvedParam.GetValue().GetStructValue()
					if structVal != nil && len(structVal.Fields) > 0 {
						paramJSON, err := structVal.MarshalJSON()
						if err != nil {
							return fmt.Errorf("failed to marshal single resource claim to json: %w", err)
						}
						var resolved k8score.PodResourceClaim
						if err = json.Unmarshal(paramJSON, &resolved); err != nil {
							return fmt.Errorf("failed to unmarshal single resource claim from JSON for task %q: %w", opts.TaskName, err)
						}
						if err := validateResourceClaimTemplateName(resolved.ResourceClaimTemplateName); err != nil {
							return err
						}
						resolved.Name = *resolved.ResourceClaimTemplateName
						k8sClaims = append(k8sClaims, resolved)
					} else {
						return fmt.Errorf("resource claim JSON must be a non-empty object")
					}
				case resolvedParam.GetValue().GetListValue() != nil:
					listVal := resolvedParam.GetValue().GetListValue()
					if listVal != nil && len(listVal.Values) > 0 {
						paramJSON, err := listVal.MarshalJSON()
						if err != nil {
							return fmt.Errorf("failed to marshal list resource claims to json: %w", err)
						}
						var resolvedList []k8score.PodResourceClaim
						if err = json.Unmarshal(paramJSON, &resolvedList); err != nil {
							return fmt.Errorf("failed to unmarshal list resource claims from json: %w", err)
						}
						for i := range resolvedList {
							if err := validateResourceClaimTemplateName(resolvedList[i].ResourceClaimTemplateName); err != nil {
								return err
							}
							resolvedList[i].Name = *resolvedList[i].ResourceClaimTemplateName
						}
						k8sClaims = append(k8sClaims, resolvedList...)
					}
				default:
					return fmt.Errorf("encountered unexpected resource claim proto value, must be either struct or list type")
				}
			} else {
				templateName := claim.ResourceClaimTemplateName
				if err := validateResourceClaimTemplateName(&templateName); err != nil {
					return err
				}
				k8sClaims = append(k8sClaims, k8score.PodResourceClaim{
					Name:                      templateName,
					ResourceClaimTemplateName: &templateName,
				})
			}
		}

		seen := make(map[string]bool, len(podSpec.ResourceClaims)+len(k8sClaims))
		for _, rc := range podSpec.ResourceClaims {
			seen[rc.Name] = true
		}
		for _, rc := range k8sClaims {
			if seen[rc.Name] {
				return fmt.Errorf("duplicate resource claim name %q", rc.Name)
			}
			seen[rc.Name] = true
		}

		if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_KUBERNETES_RESOURCE_CLAIMS] {
			taskConfig.ResourceClaims = k8sClaims
		}

		if setOnPod[pipelinespec.TaskConfigPassthroughType_KUBERNETES_RESOURCE_CLAIMS] {
			podSpec.ResourceClaims = append(podSpec.ResourceClaims, k8sClaims...)
			existingContainerClaims := make(map[string]bool, len(podSpec.Containers[0].Resources.Claims))
			for _, claim := range podSpec.Containers[0].Resources.Claims {
				existingContainerClaims[claim.Name] = true
			}
			for _, rc := range k8sClaims {
				if existingContainerClaims[rc.Name] {
					continue
				}
				podSpec.Containers[0].Resources.Claims = append(
					podSpec.Containers[0].Resources.Claims,
					k8score.ResourceClaim{Name: rc.Name},
				)
				existingContainerClaims[rc.Name] = true
			}
		}
	}

	// Get secret mount information
	for _, secretAsVolume := range kubernetesExecutorConfig.GetSecretAsVolume() {
		var secretName string
		if secretAsVolume.SecretNameParameter != nil {
			resolvedSecretName, err := resolver.ResolveInputParameterStr(opts, secretAsVolume.SecretNameParameter, inputParams)
			if err != nil {
				if errors.Is(err, resolver.ErrResolvedParameterNull) {
					continue
				}
				return fmt.Errorf("failed to resolve secret name: %w", err)
			}
			secretName = resolvedSecretName.GetStringValue()
		} else if secretAsVolume.SecretName != "" {
			secretName = secretAsVolume.SecretName
		} else {
			return fmt.Errorf("missing either SecretName or SecretNameParameter for secret volume in executor config")
		}

		optional := secretAsVolume.Optional != nil && *secretAsVolume.Optional
		secretVolume := k8score.Volume{
			Name: secretName,
			VolumeSource: k8score.VolumeSource{
				Secret: &k8score.SecretVolumeSource{
					SecretName: secretName,
					Optional:   &optional,
				},
			},
		}
		secretVolumeMount := k8score.VolumeMount{
			Name:      secretName,
			MountPath: secretAsVolume.GetMountPath(),
		}

		if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES] {
			taskConfig.Volumes = append(taskConfig.Volumes, secretVolume)
			taskConfig.VolumeMounts = append(taskConfig.VolumeMounts, secretVolumeMount)
		}

		if setOnPod[pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES] {
			podSpec.Volumes = append(podSpec.Volumes, secretVolume)
			podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, secretVolumeMount)
		}
	}

	// Get secret env information
	for _, secretAsEnv := range kubernetesExecutorConfig.GetSecretAsEnv() {
		for _, keyToEnv := range secretAsEnv.GetKeyToEnv() {
			secretKeySelector := &k8score.SecretKeySelector{
				Key: keyToEnv.GetSecretKey(),
			}

			// Set Optional field when explicitly provided (true or false), leave nil when not specified
			if secretAsEnv.Optional != nil {
				secretKeySelector.Optional = secretAsEnv.Optional
			}

			secretEnvVar := k8score.EnvVar{
				Name: keyToEnv.GetEnvVar(),
				ValueFrom: &k8score.EnvVarSource{
					SecretKeyRef: secretKeySelector,
				},
			}
			if err := validateReservedRuntimeEnvVar(secretEnvVar.Name); err != nil {
				return err
			}

			var secretName string
			if secretAsEnv.SecretNameParameter != nil {
				resolvedSecretName, err := resolver.ResolveInputParameterStr(opts, secretAsEnv.SecretNameParameter, inputParams)
				if err != nil {
					if errors.Is(err, resolver.ErrResolvedParameterNull) {
						continue
					}
					return fmt.Errorf("failed to resolve secret name: %w", err)
				}
				secretName = resolvedSecretName.GetStringValue()
			} else if secretAsEnv.SecretName != "" {
				secretName = secretAsEnv.SecretName
			} else {
				return fmt.Errorf("missing either SecretName or SecretNameParameter for " +
					"secret environment variable in executor config")
			}

			secretEnvVar.ValueFrom.SecretKeyRef.Name = secretName

			if setOnPod[pipelinespec.TaskConfigPassthroughType_ENV] {
				podSpec.Containers[0].Env = append(podSpec.Containers[0].Env, secretEnvVar)
			}

			if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_ENV] {
				taskConfig.Env = append(taskConfig.Env, secretEnvVar)
			}
		}
	}

	// Get config map mount information
	for _, configMapAsVolume := range kubernetesExecutorConfig.GetConfigMapAsVolume() {
		var configMapName string
		if configMapAsVolume.ConfigMapNameParameter != nil {
			resolvedConfigMapName, err := resolver.ResolveInputParameterStr(opts,
				configMapAsVolume.ConfigMapNameParameter, inputParams)
			if err != nil {
				if errors.Is(err, resolver.ErrResolvedParameterNull) {
					continue
				}
				return fmt.Errorf("failed to resolve configmap name: %w", err)
			}
			configMapName = resolvedConfigMapName.GetStringValue()
		} else if configMapAsVolume.ConfigMapName != "" {
			configMapName = configMapAsVolume.ConfigMapName
		} else {
			return fmt.Errorf("missing either ConfigMapName or ConfigNameParameter for config volume in executor config")
		}

		optional := configMapAsVolume.Optional != nil && *configMapAsVolume.Optional
		configMapVolume := k8score.Volume{
			Name: configMapName,
			VolumeSource: k8score.VolumeSource{
				ConfigMap: &k8score.ConfigMapVolumeSource{
					LocalObjectReference: k8score.LocalObjectReference{
						Name: configMapName,
					},
					Optional: &optional,
				},
			},
		}
		configMapVolumeMount := k8score.VolumeMount{
			Name:      configMapName,
			MountPath: configMapAsVolume.GetMountPath(),
		}

		if setOnPod[pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES] {
			podSpec.Volumes = append(podSpec.Volumes, configMapVolume)
			podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, configMapVolumeMount)
		}

		if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_KUBERNETES_VOLUMES] {
			taskConfig.Volumes = append(taskConfig.Volumes, configMapVolume)
			taskConfig.VolumeMounts = append(taskConfig.VolumeMounts, configMapVolumeMount)
		}
	}

	// Get config map env information
	for _, configMapAsEnv := range kubernetesExecutorConfig.GetConfigMapAsEnv() {
		for _, keyToEnv := range configMapAsEnv.GetKeyToEnv() {
			configMapKeySelector := &k8score.ConfigMapKeySelector{
				Key: keyToEnv.GetConfigMapKey(),
			}

			// Set Optional field when explicitly provided (true or false), leave nil when not specified
			if configMapAsEnv.Optional != nil {
				configMapKeySelector.Optional = configMapAsEnv.Optional
			}

			configMapEnvVar := k8score.EnvVar{
				Name: keyToEnv.GetEnvVar(),
				ValueFrom: &k8score.EnvVarSource{
					ConfigMapKeyRef: configMapKeySelector,
				},
			}
			if err := validateReservedRuntimeEnvVar(configMapEnvVar.Name); err != nil {
				return err
			}

			var configMapName string
			if configMapAsEnv.ConfigMapNameParameter != nil {
				resolvedConfigMapName, err := resolver.ResolveInputParameterStr(opts,
					configMapAsEnv.ConfigMapNameParameter, inputParams)
				if err != nil {
					if errors.Is(err, resolver.ErrResolvedParameterNull) {
						continue
					}
					return fmt.Errorf("failed to resolve configmap name: %w", err)
				}
				configMapName = resolvedConfigMapName.GetStringValue()
			} else if configMapAsEnv.ConfigMapName != "" {
				configMapName = configMapAsEnv.ConfigMapName
			} else {
				return fmt.Errorf("missing either ConfigMapName or ConfigNameParameter for " +
					"configmap environment variable in executor config")
			}

			configMapEnvVar.ValueFrom.ConfigMapKeyRef.Name = configMapName

			if setOnPod[pipelinespec.TaskConfigPassthroughType_ENV] {
				podSpec.Containers[0].Env = append(podSpec.Containers[0].Env, configMapEnvVar)
			}

			if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_ENV] {
				taskConfig.Env = append(taskConfig.Env, configMapEnvVar)
			}
		}
	}

	// Get image pull secret information
	for _, imagePullSecret := range kubernetesExecutorConfig.GetImagePullSecret() {
		var secretName string
		if imagePullSecret.SecretNameParameter != nil {
			resolvedSecretName, err := resolver.ResolveInputParameterStr(opts,
				imagePullSecret.SecretNameParameter, inputParams)
			if err != nil {
				if errors.Is(err, resolver.ErrResolvedParameterNull) {
					continue
				}
				return fmt.Errorf("failed to resolve image pull secret name: %w", err)
			}
			secretName = resolvedSecretName.GetStringValue()
		} else if imagePullSecret.SecretName != "" {
			secretName = imagePullSecret.SecretName
		} else {
			return fmt.Errorf("missing either SecretName or SecretNameParameter " +
				"for image pull secret in executor config")
		}

		podSpec.ImagePullSecrets = append(
			podSpec.ImagePullSecrets,
			k8score.LocalObjectReference{
				Name: secretName,
			},
		)
	}

	// Get Kubernetes FieldPath Env information
	for _, fieldPathAsEnv := range kubernetesExecutorConfig.GetFieldPathAsEnv() {
		fieldPathEnvVar := k8score.EnvVar{
			Name: fieldPathAsEnv.GetName(),
			ValueFrom: &k8score.EnvVarSource{
				FieldRef: &k8score.ObjectFieldSelector{
					FieldPath: fieldPathAsEnv.GetFieldPath(),
				},
			},
		}
		if err := validateReservedRuntimeEnvVar(fieldPathEnvVar.Name); err != nil {
			return err
		}

		if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_ENV] {
			taskConfig.Env = append(taskConfig.Env, fieldPathEnvVar)
		}

		if setOnPod[pipelinespec.TaskConfigPassthroughType_ENV] {
			podSpec.Containers[0].Env = append(podSpec.Containers[0].Env, fieldPathEnvVar)
		}
	}

	// Get container timeout information
	timeout := kubernetesExecutorConfig.GetActiveDeadlineSeconds()
	if timeout > 0 {
		podSpec.ActiveDeadlineSeconds = &timeout
	}

	// Get Pod Generic Ephemeral volume information
	for _, ephemeralVolumeSpec := range kubernetesExecutorConfig.GetGenericEphemeralVolume() {
		var accessModes []k8score.PersistentVolumeAccessMode
		for _, value := range ephemeralVolumeSpec.GetAccessModes() {
			accessModes = append(accessModes, accessModeMap[value])
		}
		var storageClassName *string
		storageClassName = nil
		if !ephemeralVolumeSpec.GetDefaultStorageClass() {
			_storageClassName := ephemeralVolumeSpec.GetStorageClassName()
			storageClassName = &_storageClassName
		}
		sizeQuantity, err := k8sres.ParseQuantity(ephemeralVolumeSpec.GetSize())
		if err != nil {
			return fmt.Errorf("failed to parse generic ephemeral volume size %q for volume %q: %w", ephemeralVolumeSpec.GetSize(), ephemeralVolumeSpec.GetVolumeName(), err)
		}
		ephemeralVolume := k8score.Volume{
			Name: ephemeralVolumeSpec.GetVolumeName(),
			VolumeSource: k8score.VolumeSource{
				Ephemeral: &k8score.EphemeralVolumeSource{
					VolumeClaimTemplate: &k8score.PersistentVolumeClaimTemplate{
						ObjectMeta: metav1.ObjectMeta{
							Labels:      ephemeralVolumeSpec.GetMetadata().GetLabels(),
							Annotations: ephemeralVolumeSpec.GetMetadata().GetAnnotations(),
						},
						Spec: k8score.PersistentVolumeClaimSpec{
							AccessModes: accessModes,
							Resources: k8score.VolumeResourceRequirements{
								Requests: k8score.ResourceList{
									k8score.ResourceStorage: sizeQuantity,
								},
							},
							StorageClassName: storageClassName,
						},
					},
				},
			},
		}
		ephemeralVolumeMount := k8score.VolumeMount{
			Name:      ephemeralVolumeSpec.GetVolumeName(),
			MountPath: ephemeralVolumeSpec.GetMountPath(),
		}

		// Ephemeral volumes don't apply for passthrough.
		podSpec.Volumes = append(podSpec.Volumes, ephemeralVolume)
		podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, ephemeralVolumeMount)
	}

	// EmptyDirMounts
	for _, emptyDirVolumeSpec := range kubernetesExecutorConfig.GetEmptyDirMounts() {
		var sizeLimitResource *k8sres.Quantity
		if emptyDirVolumeSpec.GetSizeLimit() != "" {
			r, err := k8sres.ParseQuantity(emptyDirVolumeSpec.GetSizeLimit())
			if err != nil {
				return fmt.Errorf("failed to parse size limit %q for emptyDir volume %q: %w", emptyDirVolumeSpec.GetSizeLimit(), emptyDirVolumeSpec.GetVolumeName(), err)
			}
			sizeLimitResource = &r
		}

		emptyDirVolume := k8score.Volume{
			Name: emptyDirVolumeSpec.GetVolumeName(),
			VolumeSource: k8score.VolumeSource{
				EmptyDir: &k8score.EmptyDirVolumeSource{
					Medium:    k8score.StorageMedium(emptyDirVolumeSpec.GetMedium()),
					SizeLimit: sizeLimitResource,
				},
			},
		}
		emptyDirVolumeMount := k8score.VolumeMount{
			Name:      emptyDirVolumeSpec.GetVolumeName(),
			MountPath: emptyDirVolumeSpec.GetMountPath(),
		}

		// EmptyDirMounts don't apply for passthrough.
		podSpec.Volumes = append(podSpec.Volumes, emptyDirVolume)
		podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, emptyDirVolumeMount)
	}

	// Get node affinity information
	if nodeAffinityTerms := kubernetesExecutorConfig.GetNodeAffinity(); len(nodeAffinityTerms) > 0 {
		var requiredTerms []k8score.NodeSelectorTerm
		var preferredTerms []k8score.PreferredSchedulingTerm

		for i, nodeAffinityTerm := range nodeAffinityTerms {
			if nodeAffinityTerm.GetNodeAffinityJson() == nil &&
				len(nodeAffinityTerm.GetMatchExpressions()) == 0 &&
				len(nodeAffinityTerm.GetMatchFields()) == 0 {
				log.Warningf("NodeAffinityTerm %d is empty, skipping", i)
				continue
			}
			if nodeAffinityTerm.GetNodeAffinityJson() != nil {
				var k8sNodeAffinity json.RawMessage
				err := resolver.ResolveK8sJSONParameter(
					opts,
					nodeAffinityTerm.GetNodeAffinityJson(),
					inputParams,
					&k8sNodeAffinity,
				)
				if err != nil {
					if errors.Is(err, resolver.ErrResolvedParameterNull) {
						continue
					}
					return fmt.Errorf("failed to resolve node affinity json: %w", err)
				}

				var nodeAffinity k8score.NodeAffinity
				if err := json.Unmarshal(k8sNodeAffinity, &nodeAffinity); err != nil {
					return fmt.Errorf("failed to unmarshal node affinity json: %w", err)
				}

				if nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
					requiredTerms = append(requiredTerms, nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms...)
				}
				preferredTerms = append(preferredTerms, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution...)
			} else {
				nodeSelectorTerm := k8score.NodeSelectorTerm{}

				for _, expr := range nodeAffinityTerm.GetMatchExpressions() {
					nodeSelectorRequirement := k8score.NodeSelectorRequirement{
						Key:      expr.GetKey(),
						Operator: k8score.NodeSelectorOperator(expr.GetOperator()),
						Values:   expr.GetValues(),
					}
					nodeSelectorTerm.MatchExpressions = append(nodeSelectorTerm.MatchExpressions, nodeSelectorRequirement)
				}

				for _, field := range nodeAffinityTerm.GetMatchFields() {
					nodeSelectorRequirement := k8score.NodeSelectorRequirement{
						Key:      field.GetKey(),
						Operator: k8score.NodeSelectorOperator(field.GetOperator()),
						Values:   field.GetValues(),
					}
					nodeSelectorTerm.MatchFields = append(nodeSelectorTerm.MatchFields, nodeSelectorRequirement)
				}

				if nodeAffinityTerm.Weight != nil {
					preferredTerms = append(preferredTerms, k8score.PreferredSchedulingTerm{
						Weight:     *nodeAffinityTerm.Weight,
						Preference: nodeSelectorTerm,
					})
					log.Tracef("Added preferred node affinity: %+v", nodeSelectorTerm)
				} else {
					requiredTerms = append(requiredTerms, nodeSelectorTerm)
					log.Tracef("Added required node affinity: %+v", nodeSelectorTerm)
				}

			}
		}

		if len(requiredTerms) > 0 || len(preferredTerms) > 0 {
			k8sNodeAffinity := &k8score.NodeAffinity{}
			if len(requiredTerms) > 0 {
				k8sNodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &k8score.NodeSelector{
					NodeSelectorTerms: requiredTerms,
				}
			}
			if len(preferredTerms) > 0 {
				k8sNodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = preferredTerms
			}

			if setOnTaskConfig[pipelinespec.TaskConfigPassthroughType_KUBERNETES_AFFINITY] {
				if taskConfig.Affinity == nil {
					taskConfig.Affinity = &k8score.Affinity{}
				}

				taskConfig.Affinity.NodeAffinity = k8sNodeAffinity
			}

			if setOnPod[pipelinespec.TaskConfigPassthroughType_KUBERNETES_AFFINITY] {
				if podSpec.Affinity == nil {
					podSpec.Affinity = &k8score.Affinity{}
				}

				podSpec.Affinity.NodeAffinity = k8sNodeAffinity
			}
		}
	}

	// Pre-populate admin-configured defaults into the patch so they:
	// (a) survive strategic merge onto the compiled template, and
	// (b) cause the user-value checks below to see them as "already set".
	if opts.DefaultRunAsUser != nil || opts.DefaultRunAsGroup != nil || opts.DefaultRunAsNonRoot != nil {
		if podSpec.Containers[0].SecurityContext == nil {
			podSpec.Containers[0].SecurityContext = &k8score.SecurityContext{}
		}
		if opts.DefaultRunAsUser != nil {
			v := *opts.DefaultRunAsUser
			podSpec.Containers[0].SecurityContext.RunAsUser = &v
		}
		if opts.DefaultRunAsGroup != nil {
			v := *opts.DefaultRunAsGroup
			podSpec.Containers[0].SecurityContext.RunAsGroup = &v
		}
		if opts.DefaultRunAsNonRoot != nil {
			v := *opts.DefaultRunAsNonRoot
			podSpec.Containers[0].SecurityContext.RunAsNonRoot = &v
		}
	}

	// Pre-populate the administrator-configured hostUsers default at the pod level
	// only when no value is already present. Setting hostUsers to false places the
	// pod in a dedicated Linux user namespace: UID 0 inside the pod maps to an
	// unprivileged host UID, so root processes in the container are not root on
	// the host. We set only when nil so that the post-processing guard below can
	// detect and warn about user-supplied overrides.
	if opts.DefaultHostUsers != nil && podSpec.HostUsers == nil {
		v := *opts.DefaultHostUsers
		podSpec.HostUsers = &v
	}

	// Apply container security context (PSS baseline compliant).
	// User-specified identity fields (runAsUser, runAsGroup) are only applied
	// when they are not already set by the platform/admin. If the compiler or
	// an administrator has already configured these fields, the user-specified
	// values are ignored and a warning is logged.
	if userSecurityContext := kubernetesExecutorConfig.GetSecurityContext(); userSecurityContext != nil {
		if podSpec.Containers[0].SecurityContext == nil {
			podSpec.Containers[0].SecurityContext = &k8score.SecurityContext{}
		}
		existingSecurityContext := podSpec.Containers[0].SecurityContext
		runAsNonRootEnforced := securitycontext.IsRunAsNonRootEffective(existingSecurityContext.RunAsNonRoot, userSecurityContext.RunAsNonRoot)
		if userSecurityContext.RunAsUser != nil {
			if existingSecurityContext.RunAsUser != nil {
				log.Warningf("Ignoring user-specified runAsUser (%d): security context already set by admin (runAsUser=%d)",
					*userSecurityContext.RunAsUser, *existingSecurityContext.RunAsUser)
			} else {
				if *userSecurityContext.RunAsUser == 0 && runAsNonRootEnforced {
					return fmt.Errorf("runAsUser=0 (root) is not allowed: runAsNonRoot is true; use a non-root UID instead")
				}
				podSpec.Containers[0].SecurityContext.RunAsUser = userSecurityContext.RunAsUser
			}
		}
		if userSecurityContext.RunAsGroup != nil {
			if existingSecurityContext.RunAsGroup != nil {
				log.Warningf("Ignoring user-specified runAsGroup (%d): security context already set by admin (runAsGroup=%d)",
					*userSecurityContext.RunAsGroup, *existingSecurityContext.RunAsGroup)
			} else {
				podSpec.Containers[0].SecurityContext.RunAsGroup = userSecurityContext.RunAsGroup
			}
		}
		if userSecurityContext.RunAsNonRoot != nil {
			if existingSecurityContext.RunAsNonRoot != nil {
				log.Warningf("Ignoring user-specified runAsNonRoot (%v): security context already set by admin (runAsNonRoot=%v)",
					*userSecurityContext.RunAsNonRoot, *existingSecurityContext.RunAsNonRoot)
			} else {
				podSpec.Containers[0].SecurityContext.RunAsNonRoot = userSecurityContext.RunAsNonRoot
			}
		}
		// Always drop all capabilities to comply with PSS baseline.
		podSpec.Containers[0].SecurityContext.Capabilities = &k8score.Capabilities{
			Drop: []k8score.Capability{"ALL"},
		}
	}

	// Seed name set from existing containers to prevent collisions.
	initContainerNames := make(map[string]bool)
	for _, c := range podSpec.Containers {
		initContainerNames[c.Name] = true
	}
	for _, c := range podSpec.InitContainers {
		initContainerNames[c.Name] = true
	}
	for _, initContainer := range kubernetesExecutorConfig.GetInitContainers() {
		if initContainer.GetName() == "" {
			return fmt.Errorf("init container name must not be empty")
		}
		if initContainerNames[initContainer.GetName()] {
			return fmt.Errorf("init container name %q conflicts with an existing container in the pod", initContainer.GetName())
		}
		initContainerNames[initContainer.GetName()] = true
		if initContainer.GetImage() == "" {
			return fmt.Errorf("init container %q must specify an image", initContainer.GetName())
		}

		// Apply the same PSS hardening as the compiler gives user containers.
		allowPrivilegeEscalation := false
		k8sInitContainer := k8score.Container{
			Name:    initContainer.GetName(),
			Image:   initContainer.GetImage(),
			Command: initContainer.GetCommand(),
			Args:    initContainer.GetArgs(),
			SecurityContext: &k8score.SecurityContext{
				AllowPrivilegeEscalation: &allowPrivilegeEscalation,
				Capabilities: &k8score.Capabilities{
					Drop: []k8score.Capability{"ALL"},
				},
				SeccompProfile: &k8score.SeccompProfile{
					Type: k8score.SeccompProfileTypeRuntimeDefault,
				},
			},
		}
		// Apply administrator identity defaults.
		if opts.DefaultRunAsUser != nil {
			v := *opts.DefaultRunAsUser
			k8sInitContainer.SecurityContext.RunAsUser = &v
		}
		if opts.DefaultRunAsGroup != nil {
			v := *opts.DefaultRunAsGroup
			k8sInitContainer.SecurityContext.RunAsGroup = &v
		}
		if opts.DefaultRunAsNonRoot != nil {
			v := *opts.DefaultRunAsNonRoot
			k8sInitContainer.SecurityContext.RunAsNonRoot = &v
		}
		// "Always" converts to a native sidecar (the only valid value).
		if initContainer.GetRestartPolicy() != "" {
			if initContainer.GetRestartPolicy() != string(k8score.ContainerRestartPolicyAlways) {
				return fmt.Errorf("init container %q restart policy must be %q, got %q",
					initContainer.GetName(), k8score.ContainerRestartPolicyAlways, initContainer.GetRestartPolicy())
			}
			restartPolicy := k8score.ContainerRestartPolicyAlways
			k8sInitContainer.RestartPolicy = &restartPolicy
		}
		if resources := initContainer.GetResources(); resources != nil {
			parseResourceList := func(kind string, quantities map[string]string) (k8score.ResourceList, error) {
				if len(quantities) == 0 {
					return nil, nil
				}
				resourceList := k8score.ResourceList{}
				for resourceName, quantityValue := range quantities {
					quantity, err := k8sres.ParseQuantity(quantityValue)
					if err != nil {
						return nil, fmt.Errorf("init container %q has an invalid resource %s %s=%q: %w",
							initContainer.GetName(), kind, resourceName, quantityValue, err)
					}
					resourceList[k8score.ResourceName(resourceName)] = quantity
				}
				return resourceList, nil
			}
			requests, err := parseResourceList("request", resources.GetRequests())
			if err != nil {
				return err
			}
			limits, err := parseResourceList("limit", resources.GetLimits())
			if err != nil {
				return err
			}
			k8sInitContainer.Resources = k8score.ResourceRequirements{
				Requests: requests,
				Limits:   limits,
			}
		}
		for _, envVar := range initContainer.GetEnv() {
			if envVar.GetName() == "" {
				return fmt.Errorf("init container %q has an environment variable with an empty name", initContainer.GetName())
			}
			k8sInitContainer.Env = append(k8sInitContainer.Env, k8score.EnvVar{
				Name:  envVar.GetName(),
				Value: envVar.GetValue(),
			})
		}
		for _, volumeMount := range initContainer.GetVolumeMounts() {
			if volumeMount.GetVolumeName() == "" {
				return fmt.Errorf("init container %q has a volume mount with an empty volume name", initContainer.GetName())
			}
			if !strings.HasPrefix(volumeMount.GetMountPath(), "/") {
				return fmt.Errorf("init container %q volume mount %q must use an absolute mount path", initContainer.GetName(), volumeMount.GetVolumeName())
			}
			k8sInitContainer.VolumeMounts = append(k8sInitContainer.VolumeMounts, k8score.VolumeMount{
				Name:      volumeMount.GetVolumeName(),
				MountPath: volumeMount.GetMountPath(),
			})
		}
		podSpec.InitContainers = append(podSpec.InitContainers, k8sInitContainer)
	}

	// Enforce administrator hostUsers default regardless of user override.
	if opts.DefaultHostUsers != nil {
		if podSpec.HostUsers != nil && *podSpec.HostUsers != *opts.DefaultHostUsers {
			log.Warningf("Ignoring user-specified hostUsers=%t: administrator default hostUsers=%t takes precedence",
				*podSpec.HostUsers, *opts.DefaultHostUsers)
		}
		v := *opts.DefaultHostUsers
		podSpec.HostUsers = &v
	}

	return nil
}

// execution is passed by pointer so we can update TaskID for the defer function
func createPVCTask(
	ctx context.Context,
	clientManager client_manager.ClientManagerInterface,
	execution *Execution,
	opts *common.Options,
	taskToCreate *apiV2.PipelineTask,
	defaultInjectedInputs map[string]bool,
) (err error) {
	log := driverLogger(ctx)
	taskCreated := false

	// Ensure that we update the final task state after creation, or if we fail the procedure
	defer func() {
		if err != nil {
			taskToCreate.State = apiV2.PipelineTask_FAILED
			taskToCreate.StatusMetadata = &apiV2.PipelineTask_StatusMetadata{
				Message: err.Error(),
			}
		} else if taskToCreate.State == apiV2.PipelineTask_RUNNING {
			// K8s ops drivers do not have executors, we can mark them completed at the driver stage.
			taskToCreate.State = apiV2.PipelineTask_SUCCEEDED
		}
		if taskCreated {
			_, updateErr := clientManager.KFPAPIClient().UpdateTask(ctx, &apiV2.UpdateTaskRequest{
				TaskId: execution.TaskID,
				Task:   taskToCreate,
				RunId:  taskToCreate.GetRunId(),
			})
			if updateErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to update task: %w", updateErr))
			}
		} else {
			createdTask, createErr := clientManager.KFPAPIClient().CreateTask(ctx, &apiV2.CreateTaskRequest{
				Task:  taskToCreate,
				RunId: taskToCreate.GetRunId(),
			})
			if createErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to create task: %w", createErr))
			} else if createdTask != nil {
				// On retry, CreateTask returns the existing row unchanged: reset with no pods, or
				// left by an earlier driver pod. Establish the current driver attempt in RUNNING
				// state first before finalizing to FAILED; fencing rejects the terminal update
				// otherwise, so a registration that keeps failing is returned instead.
				attemptPods, register := driverAttemptPods(createdTask, taskToCreate.GetPods())
				if register {
					regTask, regErr := registerDriverAttempt(ctx, clientManager.KFPAPIClient(), createdTask, attemptPods)
					if regErr != nil {
						err = errors.Join(err, regErr)
						return
					}
					createdTask = regTask
				}
				taskToCreate.Pods = attemptPods
				if _, updateErr := clientManager.KFPAPIClient().UpdateTask(ctx, &apiV2.UpdateTaskRequest{
					TaskId: createdTask.GetTaskId(),
					Task:   taskToCreate,
					RunId:  taskToCreate.GetRunId(),
				}); updateErr != nil {
					err = errors.Join(err, fmt.Errorf("failed to update task: %w", updateErr))
				}
			}
		}
		// Do not need to propagate statuses, this will be handled in the defer for Container().
	}()

	inputs := execution.ExecutorInput.Inputs
	log.Infof("Input parameter values: %+v", inputs.ParameterValues)

	// Required input: access_modes
	accessModeInput, ok := inputs.ParameterValues["access_modes"]
	if !ok || accessModeInput == nil {
		err = fmt.Errorf("failed to create pvc: parameter access_modes not provided")
		return err
	}
	var accessModes []k8score.PersistentVolumeAccessMode
	for _, value := range accessModeInput.GetListValue().GetValues() {
		accessModes = append(accessModes, accessModeMap[value.GetStringValue()])
	}

	// Optional input: pvc_name and pvc_name_suffix
	// Can only provide at most one of these two parameters.
	// If neither is provided, PVC name is a randomly generated UUID.
	pvcNameSuffixInput := inputs.ParameterValues["pvc_name_suffix"]
	pvcNameInput := inputs.ParameterValues["pvc_name"]
	var pvcName string

	if pvcNameInput.GetStringValue() != "" && pvcNameSuffixInput.GetStringValue() != "" {
		err = fmt.Errorf("failed to create pvc: at most one of pvc_name and pvc_name_suffix can be non-empty")
		return err
	} else if pvcNameSuffixInput.GetStringValue() != "" {
		pvcName = uuid.NewString() + pvcNameSuffixInput.GetStringValue()
		// Add pvcName to the executor input for fingerprint generation
		execution.ExecutorInput.Inputs.ParameterValues[pvcName] = structpb.NewStringValue(pvcName)
	} else if pvcNameInput.GetStringValue() != "" {
		pvcName = pvcNameInput.GetStringValue()
	} else {
		pvcName = uuid.NewString()
		// Add pvcName to the executor input for fingerprint generation
		execution.ExecutorInput.Inputs.ParameterValues[pvcName] = structpb.NewStringValue(pvcName)
	}

	if taskToCreate.Outputs == nil {
		taskToCreate.Outputs = &apiV2.PipelineTask_InputOutputs{
			Parameters: make([]*apiV2.PipelineTask_InputOutputs_IOParameter, 0),
		}
	}
	if taskToCreate.Outputs.Parameters == nil {
		taskToCreate.Outputs.Parameters = make([]*apiV2.PipelineTask_InputOutputs_IOParameter, 0)
	}
	taskToCreate.Outputs.Parameters = append(
		taskToCreate.Outputs.Parameters,
		&apiV2.PipelineTask_InputOutputs_IOParameter{
			Value:        structpb.NewStringValue(pvcName),
			ParameterKey: "name", // create-pvc output parameter is always "name"
			Type:         apiV2.IOType_OUTPUT,
			Producer: &apiV2.IOProducer{
				// Producer TaskName must be the canonical DAG task key, not DisplayName.
				TaskName: opts.TaskName,
			},
		})

	// Size is required input.
	volumeSizeInput, ok := inputs.ParameterValues["size"]
	if !ok || volumeSizeInput == nil {
		err = fmt.Errorf("failed to create pvc: parameter volumeSize not provided")
		return err
	}

	// Optional input: storage_class_name
	// Precedence: (1) a value supplied by the pipeline, including an explicit
	// empty string, which opts out of default storage-class selection; (2) the
	// server-configured default StorageClass when the task omits the class,
	// including a component-default empty string injected by the parameter
	// resolver (pipelines compiled with an older SDK that defaulted
	// storage_class_name to ''); (3) Kubernetes defaulting, by leaving the
	// PVC's StorageClassName unset, when neither supplies a class.
	var storageClassName *string
	if storageClassNameInput, ok := inputs.ParameterValues["storage_class_name"]; ok && storageClassNameInput != nil {
		name := storageClassNameInput.GetStringValue()
		if name != "" || !defaultInjectedInputs["storage_class_name"] {
			storageClassName = &name
		}
	}
	// A non-nil storageClassName, including an explicit "", was supplied by
	// the pipeline and must not be overridden.
	if storageClassName == nil && opts.DefaultPVCStorageClass != nil && *opts.DefaultPVCStorageClass != "" {
		serverDefault := *opts.DefaultPVCStorageClass
		storageClassName = &serverDefault
	}

	// Optional input: annotations
	pvcAnnotations := make(map[string]string)
	if pvcAnnotationsInput, ok := inputs.ParameterValues["annotations"]; ok && pvcAnnotationsInput != nil {
		for key, val := range pvcAnnotationsInput.GetStructValue().GetFields() {
			pvcAnnotations[key] = val.GetStringValue()
		}
	}

	// Optional input: volume_name
	var volumeName string
	if volumeNameInput, ok := inputs.ParameterValues["volume_name"]; ok && volumeNameInput != nil {
		volumeName = volumeNameInput.GetStringValue()
	}

	// Optional input: data_source
	var dataSource *k8score.TypedLocalObjectReference
	if dataSourceInput, ok := inputs.ParameterValues["data_source"]; ok && dataSourceInput != nil {
		ds, err := buildPVCDataSource(dataSourceInput)
		if err != nil {
			return fmt.Errorf("failed to build data source: %w", err)
		}
		dataSource = ds
	}

	// Create Initial Task. We will update the status later if
	// anything fails, or the task successfully completes.
	attemptPods := taskToCreate.GetPods()
	attemptOutputs := taskToCreate.GetOutputs()
	attemptInputs := taskToCreate.GetInputs()
	attemptStatusMetadata := taskToCreate.GetStatusMetadata()
	taskToCreate.State = apiV2.PipelineTask_RUNNING
	task, err := clientManager.KFPAPIClient().CreateTask(ctx, &apiV2.CreateTaskRequest{
		Task:  taskToCreate,
		RunId: taskToCreate.GetRunId(),
	})
	if err != nil {
		err = fmt.Errorf("failed to create task: %w", err)
		return err
	}
	log.Infof("Created Task: %s", task.TaskId)
	taskCreated = true
	execution.TaskID = task.TaskId
	if isSuccessfulTerminalTask(task) {
		execution.Cached = util.BoolPointer(task.GetState() == apiV2.PipelineTask_CACHED)
		overwritePipelineTask(taskToCreate, task)
		return nil
	}
	// Keep an earlier driver pod of a retried row, so a late write from it stays an older attempt.
	attemptPods, _ = driverAttemptPods(task, attemptPods)
	updatedTask, updateErr := updateTaskAttemptLocalFieldsAfterCreate(
		ctx,
		clientManager.KFPAPIClient(),
		task,
		&apiV2.PipelineTask{
			Pods:           attemptPods,
			Outputs:        attemptOutputs,
			Inputs:         attemptInputs,
			State:          apiV2.PipelineTask_RUNNING,
			StatusMetadata: attemptStatusMetadata,
		},
	)
	if updateErr != nil {
		err = updateErr
		return err
	}
	overwritePipelineTask(taskToCreate, updatedTask)
	if persistedPVCName, ok := taskOutputParameterValue(taskToCreate, "name"); ok && persistedPVCName != pvcName {
		delete(execution.ExecutorInput.Inputs.ParameterValues, pvcName)
		pvcName = persistedPVCName
		execution.ExecutorInput.Inputs.ParameterValues[pvcName] = structpb.NewStringValue(pvcName)
	}
	if !execution.WillTrigger() {
		taskToCreate.State = apiV2.PipelineTask_SKIPPED
		log.Infof("Condition not met, skipping task %s", task.TaskId)
		return nil
	}

	// Use cache and skip pvc creation if all conditions met:
	// (1) Cache is enabled globally
	// (2) Cache is enabled for the task
	// (3) We had a cache hit for this Task
	fingerPrint, cachedTask, err := getFingerPrintsAndID(ctx, execution, clientManager.KFPAPIClient(), opts, nil)
	if err != nil {
		return err
	}
	taskToCreate.CacheFingerprint = fingerPrint
	execution.Cached = util.BoolPointer(false)
	if !opts.CacheDisabled && opts.Task.GetCachingOptions().GetEnableCache() && cachedTask != nil {
		var iterationIndex *int
		if opts.IterationIndex >= 0 {
			iterationIndex = &opts.IterationIndex
		}
		cachedOutputs, cloneErr := cloneCachedOutputsForTask(
			cachedTask.GetOutputs(),
			opts.TaskName,
			iterationIndex,
		)
		if cloneErr != nil {
			return cloneErr
		}
		taskToCreate.State = apiV2.PipelineTask_CACHED
		taskToCreate.CachedTaskId = util.StringPointer(cachedTask.GetTaskId())
		taskToCreate.Outputs = cachedOutputs
		*execution.Cached = true
		return nil
	}

	// Create a PersistentVolumeClaim object
	pvcStorageQuantity, err := k8sres.ParseQuantity(volumeSizeInput.GetStringValue())
	if err != nil {
		return fmt.Errorf("failed to parse pvc size %q: %w", volumeSizeInput.GetStringValue(), err)
	}
	pvc := &k8score.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        pvcName,
			Annotations: pvcAnnotations,
		},
		Spec: k8score.PersistentVolumeClaimSpec{
			AccessModes: accessModes,
			Resources: k8score.VolumeResourceRequirements{
				Requests: k8score.ResourceList{
					k8score.ResourceStorage: pvcStorageQuantity,
				},
			},
			StorageClassName: storageClassName,
			VolumeName:       volumeName,
			DataSource:       dataSource,
		},
	}

	// Create the PVC in the cluster
	createdPVC, err := clientManager.K8sClient().CoreV1().PersistentVolumeClaims(opts.Namespace).Create(ctx, pvc, metav1.CreateOptions{})
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			err = fmt.Errorf("failed to create pvc: %w", err)
			return err
		}
		createdPVC = pvc
	}
	log.Infof("Created PVC %s\n", createdPVC.Name)
	taskToCreate.State = apiV2.PipelineTask_SUCCEEDED
	return nil
}

// buildPVCDataSource converts a protobuf Value representing a PVC data source
// into a Kubernetes TypedLocalObjectReference. If the input is nil or if JSON
// marshaling/unmarshaling fails, it returns an error. Field validation is
// deferred to the Kubernetes API during PVC creation.
func buildPVCDataSource(pvcDataSourceInput *structpb.Value) (*k8score.TypedLocalObjectReference, error) {
	if pvcDataSourceInput == nil {
		return nil, fmt.Errorf("data_source is nil")
	}

	var dataSource k8score.TypedLocalObjectReference
	dataSourceBytes, err := pvcDataSourceInput.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("failed to marshal data_source %v: %w", pvcDataSourceInput.String(), err)
	}

	if err := json.Unmarshal(dataSourceBytes, &dataSource); err != nil {
		return nil, fmt.Errorf("failed to unmarshal data_source: %v. %w", string(dataSourceBytes), err)
	}

	return &dataSource, nil
}

func deletePVCTask(
	ctx context.Context,
	clientManager client_manager.ClientManagerInterface,
	execution *Execution,
	opts *common.Options,
	taskToCreate *apiV2.PipelineTask,
) (err error) {
	log := driverLogger(ctx)
	taskCreated := false

	// Ensure that we update the final task state after creation, or if we fail the procedure
	defer func() {
		if err != nil {
			taskToCreate.State = apiV2.PipelineTask_FAILED
			taskToCreate.StatusMetadata = &apiV2.PipelineTask_StatusMetadata{
				Message: err.Error(),
			}
		} else if taskToCreate.State == apiV2.PipelineTask_RUNNING {
			// K8s ops drivers do not have executors, we can mark them completed at the driver stage.
			taskToCreate.State = apiV2.PipelineTask_SUCCEEDED
		}
		if taskCreated {
			_, updateErr := clientManager.KFPAPIClient().UpdateTask(ctx, &apiV2.UpdateTaskRequest{
				TaskId: execution.TaskID,
				Task:   taskToCreate,
				RunId:  taskToCreate.GetRunId(),
			})
			if updateErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to update task: %w", updateErr))
			}
		} else {
			createdTask, createErr := clientManager.KFPAPIClient().CreateTask(ctx, &apiV2.CreateTaskRequest{
				Task:  taskToCreate,
				RunId: taskToCreate.GetRunId(),
			})
			if createErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to create task: %w", createErr))
			} else if createdTask != nil {
				// On retry, CreateTask returns the existing row unchanged: reset with no pods, or
				// left by an earlier driver pod. Establish the current driver attempt in RUNNING
				// state first before finalizing to FAILED; fencing rejects the terminal update
				// otherwise, so a registration that keeps failing is returned instead.
				attemptPods, register := driverAttemptPods(createdTask, taskToCreate.GetPods())
				if register {
					regTask, regErr := registerDriverAttempt(ctx, clientManager.KFPAPIClient(), createdTask, attemptPods)
					if regErr != nil {
						err = errors.Join(err, regErr)
						return
					}
					createdTask = regTask
				}
				taskToCreate.Pods = attemptPods
				if _, updateErr := clientManager.KFPAPIClient().UpdateTask(ctx, &apiV2.UpdateTaskRequest{
					TaskId: createdTask.GetTaskId(),
					Task:   taskToCreate,
					RunId:  taskToCreate.GetRunId(),
				}); updateErr != nil {
					err = errors.Join(err, fmt.Errorf("failed to update task: %w", updateErr))
				}
			}
		}
		// Do not need to propagate statuses, this will be handled in the defer for Container().
	}()

	inputs := execution.ExecutorInput.Inputs
	log.Infof("Input parameter values: %+v", inputs.ParameterValues)

	// Required input: pvc_name
	pvcNameInput, ok := inputs.ParameterValues["pvc_name"]
	if !ok || pvcNameInput == nil {
		err = fmt.Errorf("failed to delete pvc: required parameter pvc_name not provided")
		return err
	}
	pvcName := pvcNameInput.GetStringValue()

	// Create Initial Task. We will update the status later if
	// anything fails, or the task successfully completes.
	attemptPods := taskToCreate.GetPods()
	attemptInputs := taskToCreate.GetInputs()
	attemptStatusMetadata := taskToCreate.GetStatusMetadata()
	taskToCreate.State = apiV2.PipelineTask_RUNNING
	task, err := clientManager.KFPAPIClient().CreateTask(ctx, &apiV2.CreateTaskRequest{
		Task:  taskToCreate,
		RunId: taskToCreate.GetRunId(),
	})
	if err != nil {
		err = fmt.Errorf("failed to create task: %w", err)
		return err
	}
	log.Infof("Created Task: %s", task.TaskId)
	taskCreated = true
	execution.TaskID = task.TaskId
	if isSuccessfulTerminalTask(task) {
		execution.Cached = util.BoolPointer(task.GetState() == apiV2.PipelineTask_CACHED)
		overwritePipelineTask(taskToCreate, task)
		return nil
	}
	// Keep an earlier driver pod of a retried row, so a late write from it stays an older attempt.
	attemptPods, _ = driverAttemptPods(task, attemptPods)
	updatedTask, updateErr := updateTaskAttemptLocalFieldsAfterCreate(
		ctx,
		clientManager.KFPAPIClient(),
		task,
		&apiV2.PipelineTask{
			Pods:           attemptPods,
			Inputs:         attemptInputs,
			State:          apiV2.PipelineTask_RUNNING,
			StatusMetadata: attemptStatusMetadata,
		},
	)
	if updateErr != nil {
		err = updateErr
		return err
	}
	overwritePipelineTask(taskToCreate, updatedTask)
	if !execution.WillTrigger() {
		taskToCreate.State = apiV2.PipelineTask_SKIPPED
		log.Infof("Condition not met, skipping task %s", task.TaskId)
		return nil
	}

	// Use cache and skip pvc creation if all conditions met:
	// (1) Cache is enabled globally
	// (2) Cache is enabled for the task
	// (3) We had a cache hit for this Task
	fingerPrint, cachedTask, err := getFingerPrintsAndID(ctx, execution, clientManager.KFPAPIClient(), opts, nil)
	if err != nil {
		return err
	}
	taskToCreate.CacheFingerprint = fingerPrint
	execution.Cached = util.BoolPointer(false)
	if !opts.CacheDisabled && opts.Task.GetCachingOptions().GetEnableCache() && cachedTask != nil {
		taskToCreate.State = apiV2.PipelineTask_CACHED
		taskToCreate.CachedTaskId = util.StringPointer(cachedTask.GetTaskId())
		taskToCreate.Outputs = cachedTask.Outputs
		*execution.Cached = true
		return nil
	}

	// Get the PVC you want to delete, verify that it exists.
	_, err = clientManager.K8sClient().CoreV1().PersistentVolumeClaims(opts.Namespace).Get(ctx, pvcName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		err = fmt.Errorf("failed to delete pvc %s: cannot find pvc: %v", pvcName, err)
		return err
	}

	// Delete the PVC.
	err = clientManager.K8sClient().CoreV1().PersistentVolumeClaims(opts.Namespace).Delete(ctx, pvcName, metav1.DeleteOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		err = fmt.Errorf("failed to delete pvc %s: %v", pvcName, err)
		return err
	}

	return nil
}

func isSuccessfulTerminalTask(task *apiV2.PipelineTask) bool {
	switch task.GetState() {
	case apiV2.PipelineTask_SUCCEEDED,
		apiV2.PipelineTask_CACHED,
		apiV2.PipelineTask_SKIPPED:
		return true
	default:
		return false
	}
}

// overwritePipelineTask replaces dst with src without copying protobuf internal
// locks (govet copylocks).
func overwritePipelineTask(dst, src *apiV2.PipelineTask) {
	if dst == nil || src == nil {
		return
	}
	proto.Reset(dst)
	proto.Merge(dst, src)
}

func taskOutputParameterValue(task *apiV2.PipelineTask, key string) (string, bool) {
	for _, parameter := range task.GetOutputs().GetParameters() {
		if parameter.GetParameterKey() == key {
			return parameter.GetValue().GetStringValue(), true
		}
	}
	return "", false
}

func makeVolumeMountPatch(
	opts common.Options,
	pvcMounts []*kubernetesplatform.PvcMount,
	inputParams []*apiV2.PipelineTask_InputOutputs_IOParameter,
) ([]k8score.VolumeMount, []k8score.Volume, error) {
	if pvcMounts == nil {
		return nil, nil, nil
	}
	var volumeMounts []k8score.VolumeMount
	var volumes []k8score.Volume
	for _, pvcMount := range pvcMounts {
		var pvcNameParameter *pipelinespec.TaskInputsSpec_InputParameterSpec
		if pvcMount.PvcNameParameter != nil {
			pvcNameParameter = pvcMount.PvcNameParameter
		} else { // Support deprecated fields
			switch {
			case pvcMount.GetConstant() != "": //nolint:staticcheck // SA1019: still support deprecated pvc name fields
				pvcNameParameter = common.InputParamConstant(pvcMount.GetConstant()) //nolint:staticcheck // SA1019
			case pvcMount.GetTaskOutputParameter() != nil: //nolint:staticcheck // SA1019: still support deprecated pvc name fields
				pvcNameParameter = common.InputParamTaskOutput(
					pvcMount.GetTaskOutputParameter().GetProducerTask(),       //nolint:staticcheck // SA1019
					pvcMount.GetTaskOutputParameter().GetOutputParameterKey(), //nolint:staticcheck // SA1019
				)
			case pvcMount.GetComponentInputParameter() != "": //nolint:staticcheck // SA1019: still support deprecated pvc name fields
				pvcNameParameter = common.InputParamComponent(pvcMount.GetComponentInputParameter()) //nolint:staticcheck // SA1019
			default:
				return nil, nil, fmt.Errorf("failed to make podSpecPatch: volume mount: volume name not provided")
			}
		}

		resolvedPvcName, err := resolver.ResolveInputParameterStr(opts, pvcNameParameter, inputParams)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to resolve pvc name: %w", err)
		}
		pvcName := resolvedPvcName.GetStringValue()

		pvcMountPath := pvcMount.GetMountPath()
		if pvcName == "" || pvcMountPath == "" {
			return nil, nil, fmt.Errorf("failed to mount volume, missing mountpath or pvc name")
		}
		volumeMount := k8score.VolumeMount{
			Name:      pvcName,
			MountPath: pvcMountPath,
			SubPath:   pvcMount.GetSubPath(),
		}
		volume := k8score.Volume{
			Name: pvcName,
			VolumeSource: k8score.VolumeSource{
				PersistentVolumeClaim: &k8score.PersistentVolumeClaimVolumeSource{ClaimName: pvcName},
			},
		}
		volumeMounts = append(volumeMounts, volumeMount)
		volumes = append(volumes, volume)
	}
	return volumeMounts, volumes, nil
}
