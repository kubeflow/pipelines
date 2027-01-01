// Package mlflow implements the MLflow v2 task plugin handler.
package mlflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/golang/glog"
	"github.com/google/uuid"
	commonplugins "github.com/kubeflow/pipelines/backend/src/common/plugins"
	commonmlflow "github.com/kubeflow/pipelines/backend/src/common/plugins/mlflow"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	corev1 "k8s.io/api/core/v1"
)

var _ plugins.TaskPluginHandler = (*MLflowHandler)(nil)

// MLflowStartResult carries handler-specific state from OnTaskStart through to
// OnTaskEnd and RetrieveUserContainerEnvVars for the MLflow plugin.
type MLflowStartResult struct {
	RunID string
}

// MLflowHandler Handler implements PluginHandler for the MLflow integration.
type MLflowHandler struct {
	runtimeCfg  *commonmlflow.MLflowRuntimeConfig
	nestedRunID string
}

// Name returns the name of the MLflowHandler plugin, which is "mlflow".
func (h *MLflowHandler) Name() string {
	return "mlflow"
}

// NewMLflowTaskHandler creates a new MLflow plugin handler with the given dependencies
// and plugin input.
func NewMLflowTaskHandler(cfg *commonmlflow.MLflowRuntimeConfig) (*MLflowHandler, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cfg is nil")
	}
	if !commonmlflow.IsSupportedAuthType(cfg.AuthType) {
		return nil, fmt.Errorf("failed to parse MLflow runtime config: unsupported auth type: %s", cfg.AuthType)
	}
	return &MLflowHandler{
		runtimeCfg: cfg,
	}, nil
}

// OnTaskStart creates a nested MLflow run for the given task.
func (h *MLflowHandler) OnTaskStart(ctx context.Context, taskInfo *plugins.TaskInfo) (plugins.TaskHandlerStartResult, error) {
	if h == nil || taskInfo == nil {
		return nil, nil
	}
	if h.runtimeCfg == nil {
		return nil, fmt.Errorf("MLflow runtime config is not set")
	}
	if h.runtimeCfg.ParentRunID == "" || h.runtimeCfg.ExperimentID == "" {
		return nil, fmt.Errorf("ParentRunID and ExperimentID are both required to create nested MLflow run")
	}

	requestCtx, err := BuildMLflowTaskRequestContext(ctx, *h.runtimeCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to build MLflow request context: %v", err)
	}
	if requestCtx == nil || requestCtx.Client == nil {
		return nil, fmt.Errorf("MLflow request context and client must be non-nil")
	}

	logicalKey, keyErr := util.TaskLogicalKey(
		taskInfo.RunID,
		taskInfo.ParentTaskID,
		taskInfo.ScopePath,
		taskInfo.Name,
		int32(taskInfo.TaskType),
		taskInfo.IterationIndex,
	)
	if keyErr != nil {
		return nil, fmt.Errorf("failed to derive task logical key: %w", keyErr)
	}

	var nestedRunID string
	if logicalKey != nil && *logicalKey != "" && taskInfo.HasDriverRetryGeneration() {
		nestedRunIdentityKey, idErr := deriveNestedRunIdentityKey(*logicalKey, *taskInfo.DriverRetryGeneration, taskInfo.DriverType)
		if idErr != nil {
			return nil, fmt.Errorf("failed to derive MLflow nested run identity key: %w", idErr)
		}
		nestedRunID, err = requestCtx.Client.CreateRunWithTaskIdentity(
			ctx,
			h.runtimeCfg.ExperimentID,
			taskInfo.Name,
			h.runtimeCfg.ParentRunID,
			nestedRunIdentityKey,
			nil,
		)
	} else {
		// No attempt identity to scope recovery to: the task has no canonical
		// logical key, or the driver cannot report a manual retry generation
		// yet (#14622). Creating one run per invocation is the pre-#16886
		// behavior, and it keeps a manual retry from adopting the failed
		// attempt's nested run. Identity recovery starts once the driver
		// reports the generation. Passing a fresh IdempotencyTagKey opts into
		// Client.CreateRun's existing same-process transient recovery.
		tags := []commonmlflow.Tag{
			{Key: commonmlflow.ParentRunTagKey, Value: h.runtimeCfg.ParentRunID},
			{Key: commonmlflow.IdempotencyTagKey, Value: uuid.NewString()},
		}
		nestedRunID, err = requestCtx.Client.CreateRun(ctx, h.runtimeCfg.ExperimentID, taskInfo.Name, tags)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create task-level MLflow run: %w", err)
	}
	if nestedRunID == "" {
		return nil, fmt.Errorf("failed to create task-level MLflow run: server returned empty run_id")
	}
	h.nestedRunID = nestedRunID
	return &MLflowStartResult{RunID: nestedRunID}, nil
}

// OnTaskEnd updates the nested MLflow run for the given task, along with its corresponding metrics and parameters.
// The run ID is resolved from h.nestedRunID, which is set either by OnTaskStart
// (driver path) or by ApplyCustomProperties (launcher path, recovered from MLMD).
func (h *MLflowHandler) OnTaskEnd(ctx context.Context, info *plugins.TaskInfo) error {
	if info == nil {
		return fmt.Errorf("taskInfo is nil")
	}
	if h.runtimeCfg.ExperimentID == "" {
		return fmt.Errorf("experimentID is required to update nested MLflow run")
	}
	if h.nestedRunID == "" {
		return fmt.Errorf("runID is required to update nested MLflow run")
	}
	resolvedRunID := h.nestedRunID

	requestCtx, err := BuildMLflowTaskRequestContext(ctx, *h.runtimeCfg)
	if err != nil {
		return fmt.Errorf("failed to build MLflow request context: %v", err)
	}
	if requestCtx == nil || requestCtx.Client == nil {
		return fmt.Errorf("MLflow request context and client must be non-nil")
	}

	// Record run data, if applicable, before updating MLflow run status.
	// When SuppressAutomaticLogging is enabled, KFP still manages run
	// lifecycle and env injection while letting component code own logging.
	if !h.runtimeCfg.SuppressAutomaticLogging {
		hasMetrics := len(info.ScalarMetrics) > 0
		hasParams := len(info.Parameters) > 0
		hasTags := len(info.Tags) > 0

		if hasMetrics || hasParams || hasTags {
			req := commonmlflow.LogBatchRequest{
				RunID:   resolvedRunID,
				Metrics: mapToMetrics(info.ScalarMetrics),
				Params:  mapToParams(info.Parameters),
				Tags:    mapToTags(info.Tags),
			}
			err = requestCtx.Client.LogBatch(ctx, req)
			if err != nil {
				glog.Errorf("failed to log metrics and params to MLflow: %v", err)
			}
		}
	}

	resolvedStatus, statusErr := TaskStateToMLflowTerminalStatus(info.RunStatus)
	if statusErr != nil {
		return fmt.Errorf("failed to resolve MLflow terminal status: %w", statusErr)
	}
	runEndTime := info.RunEndTime
	err = requestCtx.Client.UpdateRun(ctx, resolvedRunID, resolvedStatus, &runEndTime)
	if err != nil {
		return fmt.Errorf("failed to update MLflow run: %v", err)
	}

	// close still-open direct child runs whose own OnTaskEnd
	// didn't get to run (e.g. a crashed pod).
	if childCloseErrs := commonmlflow.CloseOpenChildRuns(ctx, requestCtx.Client, h.runtimeCfg.ExperimentID, resolvedRunID, resolvedStatus, &runEndTime, nil); len(childCloseErrs) > 0 {
		glog.Warningf("failed to close some MLflow child runs of %s: %s", resolvedRunID, strings.Join(childCloseErrs, "; "))
	}

	return nil
}

// RetrieveUserContainerEnvVars retrieves environment variables to inject into user containers based on the MLflow runtime config.
// The run ID is resolved from h.nestedRunID, set during OnTaskStart.
func (h *MLflowHandler) RetrieveUserContainerEnvVars() (injectVars []corev1.EnvVar, err error) {
	if h == nil || h.runtimeCfg == nil {
		return nil, fmt.Errorf("MLflow plugin handler and runtime config must be non-nil")
	}
	if !h.runtimeCfg.InjectUserEnvVars {
		return nil, nil
	}
	if h.nestedRunID == "" {
		return nil, fmt.Errorf("MLflow run ID is empty. Cannot inject MLFLOW_RUN_ID env var")
	}

	injectVars = []corev1.EnvVar{
		{Name: "MLFLOW_RUN_ID", Value: h.nestedRunID},
		{Name: "MLFLOW_TRACKING_URI", Value: h.runtimeCfg.Endpoint},
		{Name: "MLFLOW_EXPERIMENT_ID", Value: h.runtimeCfg.ExperimentID},
	}
	if h.runtimeCfg.WorkspacesEnabled {
		injectVars = append(injectVars, corev1.EnvVar{Name: "MLFLOW_WORKSPACE", Value: h.runtimeCfg.Workspace})
	}
	switch h.runtimeCfg.AuthType {
	case commonplugins.AuthTypeKubernetes:
		auth := "kubernetes"
		if h.runtimeCfg.WorkspacesEnabled {
			auth = "kubernetes-namespaced"
		}
		injectVars = append(injectVars, corev1.EnvVar{Name: commonmlflow.EnvMLflowTrackingAuth, Value: auth})
	case commonplugins.AuthTypeBearer:
		credentialEnvVars, err := commonmlflow.BuildCredentialEnvVars(h.runtimeCfg.CredentialSecretRef, commonplugins.AuthTypeBearer)
		if err != nil {
			return nil, fmt.Errorf("failed to build MLflow credential env vars: %v", err)
		}
		injectVars = append(injectVars, credentialEnvVars...)
	case commonplugins.AuthTypeBasicAuth:
		credentialEnvVars, err := commonmlflow.BuildCredentialEnvVars(h.runtimeCfg.CredentialSecretRef, commonplugins.AuthTypeBasicAuth)
		if err != nil {
			return nil, fmt.Errorf("failed to build MLflow credential env vars: %v", err)
		}
		injectVars = append(injectVars, credentialEnvVars...)
	}
	return injectVars, nil
}

// GenerateCustomProperties returns MLMD execution custom properties for the
// MLflow plugin. The key matches the MLMD custom property key used by the
// metadata client.
func (h *MLflowHandler) GenerateCustomProperties(result plugins.TaskHandlerStartResult) map[string]string {
	if result == nil {
		return nil
	}
	mlflowResult, ok := result.(*MLflowStartResult)
	if !ok || mlflowResult.RunID == "" {
		return nil
	}
	return map[string]string{
		"plugins.mlflow.run_id": mlflowResult.RunID,
	}
}

// ApplyCustomProperties updates the MLflow handler runtime configuration with custom property values.
func (h *MLflowHandler) ApplyCustomProperties(props map[string]string) error {
	if h == nil || h.runtimeCfg == nil {
		return fmt.Errorf("MLflow plugin handler and runtime config must be non-nil")
	}
	if props == nil {
		return nil
	}
	runID, ok := props["plugins.mlflow.run_id"]
	if ok {
		h.runtimeCfg.ParentRunID = runID
		h.nestedRunID = runID
	}
	return nil
}

// nestedRunIdentityVersion versions the MLflow nested-run identity digest
// encoding independently of TaskStore's TaskLogicalKey (idx_tasks_logical_key).
const nestedRunIdentityVersion = "v1"

// deriveNestedRunIdentityKey computes a deterministic, versioned SHA-256 hex
// digest for MLflow nested-run recovery from:
//   - version prefix ("v1")
//   - canonical util.TaskLogicalKey (runID, parentTaskID, scopePath, name, taskType, iterationIndex)
//   - DriverRetryGeneration (int64, advances on manual retry, constant on automatic retry/replay)
//   - DriverType (string, e.g. "ROOT_DAG", "DAG", "CONTAINER")
//
// DriverRetryAttempt is intentionally excluded so automatic retries within the
// same manual-retry generation reuse the same nested MLflow run.
func deriveNestedRunIdentityKey(taskLogicalKey string, driverRetryGeneration int64, driverType string) (string, error) {
	var buf bytes.Buffer
	for _, s := range []string{nestedRunIdentityVersion, taskLogicalKey, driverType} {
		if err := binary.Write(&buf, binary.BigEndian, uint32(len(s))); err != nil {
			return "", err
		}
		if _, err := buf.WriteString(s); err != nil {
			return "", err
		}
	}
	if err := binary.Write(&buf, binary.BigEndian, driverRetryGeneration); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

// mapToMetrics converts a map of string to float64 into a slice of MLflow Metric structs.
func mapToMetrics(metrics map[string]float64) []commonmlflow.Metric {
	metricsFmt := make([]commonmlflow.Metric, 0, len(metrics))
	for key, value := range metrics {
		metricsFmt = append(metricsFmt, commonmlflow.Metric{Key: key, Value: value})
	}
	return metricsFmt
}

// mapToTags converts a map of string key-value pairs into a slice of MLflow Tag structs.
func mapToTags(tags map[string]string) []commonmlflow.Tag {
	tagsFmt := make([]commonmlflow.Tag, 0, len(tags))
	for key, value := range tags {
		tagsFmt = append(tagsFmt, commonmlflow.Tag{Key: key, Value: value})
	}
	return tagsFmt
}

// mapToParams converts a map of parameters into a slice of MLflow Param structs,
// serializing values as JSON for the MLflow API.
func mapToParams(params map[string]interface{}) []commonmlflow.Param {
	paramsFmt := make([]commonmlflow.Param, 0, len(params))
	for key, value := range params {
		serialized, err := json.Marshal(value)
		if err != nil {
			glog.Warningf("Failed to serialize param %q: %v", key, err)
			continue
		}
		paramsFmt = append(paramsFmt, commonmlflow.Param{Key: key, Value: string(serialized)})
	}
	return paramsFmt
}
