package mlflow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	commonplugins "github.com/kubeflow/pipelines/backend/src/common/plugins"
	commonmlflow "github.com/kubeflow/pipelines/backend/src/common/plugins/mlflow"
	"github.com/kubeflow/pipelines/backend/src/v2/common/plugins"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

var taskInfoStart = &plugins.TaskInfo{
	Name: "test-task",
}

var taskInfoEnd = &plugins.TaskInfo{
	Name:       "test-task",
	RunEndTime: int64(1714400000000),
	RunStatus:  apiV2.PipelineTask_SUCCEEDED,
	ScalarMetrics: map[string]float64{
		"test-metric": 0.5,
	},
	Parameters: map[string]interface{}{
		"test-param": "test-value",
	},
	Tags: map[string]string{
		"tag-key": "tag-value",
	},
}

var taskStartResult = &MLflowStartResult{
	RunID: "test-run-id",
}

var emptyTaskStartResult = &MLflowStartResult{}

// setupTestEnvWithServer sets up a test MLflow server using the given HTTP handler and configures runtime settings for testing.
func setupTestEnvWithServer(t *testing.T, httpHandler http.Handler) string {
	t.Helper()
	setupSAToken(t)
	server := httptest.NewServer(httpHandler)
	t.Cleanup(server.Close)
	//todo: can potentially remove below.
	setRuntimeCfg(commonmlflow.MLflowRuntimeConfig{
		Endpoint:     server.URL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	})
	return server.URL
}

func setupSAToken(t *testing.T) func() {
	t.Helper()
	setupFakeKubernetesConfig(t, "test-sa-token")
	return func() {} // cleanup handled by t.Cleanup in setupFakeKubernetesConfig
}

// setupFakeKubernetesConfig writes a temp kubeconfig with the given bearer token
// and sets the KUBECONFIG env var so util.GetKubernetesConfig() picks it up.
func setupFakeKubernetesConfig(t *testing.T, token string) {
	t.Helper()
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://localhost
  name: test
contexts:
- context:
    cluster: test
    user: test
  name: test
current-context: test
users:
- name: test
  user:
    token: %s
`, token)
	p := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(p, []byte(kubeconfig), 0600))
	t.Setenv("KUBECONFIG", p)
}

// defaultMLflowHandlerFunc provides a default HTTP handler for testing MLflow server interactions.
func defaultMLflowHandlerFunc(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/create":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"mlflow-run-1"}}}`))
		case "/api/2.0/mlflow/runs/update":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"mlflow-run-1"}}}`))
		case "/api/2.0/mlflow/runs/log-batch":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/api/2.0/mlflow/runs/search":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"runs":[]}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	})
}

func TestNewMLflowTaskHandler_Success(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}

	handler, err := NewMLflowTaskHandler(runtimeCfg)

	require.NoError(t, err)
	require.NotNil(t, handler)
}

func TestNewMLflowTaskHandler_EmptyRuntimeConfig_Failure(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{}

	handler, err := NewMLflowTaskHandler(runtimeCfg)

	require.Nil(t, handler)
	require.Error(t, err)
	assert.Equal(t, "failed to parse MLflow runtime config: unsupported auth type: ", err.Error())
}

func TestNewMLflowTaskHandler_NilRuntimeConfig_Failure(t *testing.T) {
	handler, err := NewMLflowTaskHandler(nil)

	require.Nil(t, handler)
	require.Error(t, err)
	assert.Equal(t, "cfg is nil", err.Error())
}

func TestOnTaskStart_MissingParentRunID_Failure(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	nestedRunID, err := handler.OnTaskStart(context.Background(), taskInfoStart)
	assert.Empty(t, nestedRunID)

	require.Error(t, err)
	assert.Equal(t, "ParentRunID and ExperimentID are both required to create nested MLflow run", err.Error())
}

func TestOnTaskStart_MissingExperimentID_Failure(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:    "http://localhost",
		ParentRunID: "test-parent-run-id",
		AuthType:    "kubernetes",
		Timeout:     "10s",
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	nestedRunID, err := handler.OnTaskStart(context.Background(), taskInfoStart)
	assert.Empty(t, nestedRunID)

	require.Error(t, err)
	assert.Equal(t, "ParentRunID and ExperimentID are both required to create nested MLflow run", err.Error())
}

func TestOnTaskStart_Success(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)

	nestedRunID, err := handler.OnTaskStart(context.Background(), taskInfoStart)
	require.NoError(t, err)
	require.NotEmpty(t, nestedRunID)

}

func TestOnTaskStart_MLflowFailure_ReturnsEmptyNestedRunID(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error_code":"INTERNAL_ERROR","message":"server down"}`))
	}))
	defer server.Close()

	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     server.URL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)

	nestedRunID, err := handler.OnTaskStart(context.Background(), taskInfoStart)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create task-level MLflow run: ")
	require.Empty(t, nestedRunID)
}

func TestOnTaskEnd_NestedRunID_Success(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"

	err := handler.OnTaskEnd(context.Background(), taskInfoEnd)

	require.NoError(t, err)
}

func TestOnTaskEnd_NestedRunIDFromApplyCustomProperties_Success(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)

	err := handler.ApplyCustomProperties(map[string]string{"plugins.mlflow.run_id": "test-run-id"})
	require.NoError(t, err)

	var capturedUpdateBody map[string]interface{}
	var capturedLogBatchBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/update":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&capturedUpdateBody))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"test-run-id"}}}`))
		case "/api/2.0/mlflow/runs/log-batch":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&capturedLogBatchBody))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/api/2.0/mlflow/runs/search":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"runs":[]}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	handler.runtimeCfg.Endpoint = server.URL
	err = handler.OnTaskEnd(context.Background(), taskInfoEnd)

	require.NoError(t, err)
	assert.Equal(t, "test-run-id", capturedUpdateBody["run_id"])
	assert.Equal(t, "test-run-id", capturedLogBatchBody["run_id"])
	assert.Equal(t, testFormattedTags(), capturedLogBatchBody["tags"])
}

func TestOnTaskEnd_MissingRunID_Failure(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	err := handler.OnTaskEnd(context.Background(), taskInfoEnd)

	require.Error(t, err)
	assert.Equal(t, "runID is required to update nested MLflow run", err.Error())
}

func TestOnTaskEnd_MissingExperimentID_Failure(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:    serverURL,
		ParentRunID: "test-parent-run-id",
		AuthType:    "kubernetes",
		Timeout:     "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"

	err := handler.OnTaskEnd(context.Background(), taskInfoEnd)

	require.Error(t, err)
	assert.Equal(t, "experimentID is required to update nested MLflow run", err.Error())
}

func TestOnTaskEnd_EmptyMetrics_Success(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"

	info := &plugins.TaskInfo{
		Name:          "test-task",
		RunEndTime:    int64(1714400000000),
		RunStatus:     apiV2.PipelineTask_SUCCEEDED,
		ScalarMetrics: map[string]float64{},
		Parameters: map[string]interface{}{
			"test-param": "test-value",
		},
	}

	err := handler.OnTaskEnd(context.Background(), info)

	require.NoError(t, err)
}

func TestOnTaskEnd_NilMetrics_Success(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"

	info := &plugins.TaskInfo{
		Name:          "test-task",
		RunEndTime:    int64(1714400000000),
		RunStatus:     apiV2.PipelineTask_SUCCEEDED,
		ScalarMetrics: nil,
		Parameters: map[string]interface{}{
			"test-param": "test-value",
		},
	}
	err := handler.OnTaskEnd(context.Background(), info)

	require.NoError(t, err)
}

func TestOnTaskEnd_EmptyParams_Success(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"

	info := &plugins.TaskInfo{
		Name:       "test-task",
		RunEndTime: int64(1714400000000),
		RunStatus:  apiV2.PipelineTask_SUCCEEDED,
		ScalarMetrics: map[string]float64{
			"test-metric": 0.5,
		},
		Parameters: map[string]interface{}{},
	}

	err := handler.OnTaskEnd(context.Background(), info)

	require.NoError(t, err)
}

func TestOnTaskEnd_NilParams_Success(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"

	info := &plugins.TaskInfo{
		Name:       "test-task",
		RunEndTime: int64(1714400000000),
		RunStatus:  apiV2.PipelineTask_SUCCEEDED,
		ScalarMetrics: map[string]float64{
			"test-metric": 0.5,
		},
		Parameters: nil,
	}

	err := handler.OnTaskEnd(context.Background(), info)

	require.NoError(t, err)
}

func TestOnTaskEnd_Success(t *testing.T) {
	serverURL := setupTestEnvWithServer(t, defaultMLflowHandlerFunc(t))
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"
	err := handler.OnTaskEnd(context.Background(), taskInfoEnd)
	require.NoError(t, err)
}

func TestOnTaskEnd_SuppressAutomaticLogging_SkipsLogBatch(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var logBatchCalled bool
	var updatedRunIDs []string
	var updatedStatuses []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/log-batch":
			logBatchCalled = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/api/2.0/mlflow/runs/update":
			var body map[string]interface{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			updatedRunIDs = append(updatedRunIDs, body["run_id"].(string))
			updatedStatuses = append(updatedStatuses, body["status"].(string))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"test-run-id"}}}`))
		case "/api/2.0/mlflow/runs/search":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"runs":[{"info":{"run_id":"child-open","status":"RUNNING"}}]}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:                 server.URL,
		ParentRunID:              "test-parent-run-id",
		ExperimentID:             "test-exp",
		AuthType:                 "kubernetes",
		Timeout:                  "10s",
		SuppressAutomaticLogging: true,
	}
	handler, err := NewMLflowTaskHandler(runtimeCfg)
	require.NoError(t, err)
	handler.nestedRunID = "test-run-id"

	err = handler.OnTaskEnd(context.Background(), taskInfoEnd)

	require.NoError(t, err)
	assert.False(t, logBatchCalled, "log-batch must not be called when suppressAutomaticLogging is true")
	assert.Equal(t, []string{"test-run-id", "child-open"}, updatedRunIDs)
	assert.Equal(t, []string{"FINISHED", "FINISHED"}, updatedStatuses)
}

func TestOnTaskStartAndRetrieveEnvVars_SuppressAutomaticLogging(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var createBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/create":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&createBody))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"nested-run-1"}}}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:                 server.URL,
		Workspace:                "test-workspace",
		WorkspacesEnabled:        true,
		ParentRunID:              "test-parent-run-id",
		ExperimentID:             "test-exp",
		AuthType:                 "kubernetes",
		Timeout:                  "10s",
		InjectUserEnvVars:        true,
		SuppressAutomaticLogging: true,
	}
	handler, err := NewMLflowTaskHandler(runtimeCfg)
	require.NoError(t, err)

	startResult, err := handler.OnTaskStart(context.Background(), taskInfoStart)
	require.NoError(t, err)
	require.Equal(t, &MLflowStartResult{RunID: "nested-run-1"}, startResult)
	assert.Equal(t, []interface{}{map[string]interface{}{"key": commonmlflow.ParentRunTagKey, "value": "test-parent-run-id"}}, createBody["tags"])

	envVars, err := handler.RetrieveUserContainerEnvVars()
	require.NoError(t, err)
	assert.Equal(t, []corev1.EnvVar{
		{Name: "MLFLOW_RUN_ID", Value: "nested-run-1"},
		{Name: "MLFLOW_TRACKING_URI", Value: server.URL},
		{Name: "MLFLOW_EXPERIMENT_ID", Value: "test-exp"},
		{Name: "MLFLOW_WORKSPACE", Value: "test-workspace"},
		{Name: "MLFLOW_TRACKING_AUTH", Value: "kubernetes-namespaced"},
	}, envVars)
}

func TestOnTaskEnd_ClosesOpenDirectChildRuns(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var updatedRunIDs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/update":
			var body map[string]interface{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			updatedRunIDs = append(updatedRunIDs, body["run_id"].(string))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"test-run-id"}}}`))
		case "/api/2.0/mlflow/runs/log-batch":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/api/2.0/mlflow/runs/search":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"runs":[
				{"info":{"run_id":"child-open","status":"RUNNING"}},
				{"info":{"run_id":"child-finished","status":"FINISHED"}}
			]}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     server.URL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"

	err := handler.OnTaskEnd(context.Background(), taskInfoEnd)

	require.NoError(t, err)
	// Own run closes first, then the still-open direct child; the
	// already-finished child is left untouched.
	assert.Equal(t, []string{"test-run-id", "child-open"}, updatedRunIDs)
}

func TestOnTaskEnd_ChildCloseFailure_DoesNotFailOwnUpdate(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/update":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"test-run-id"}}}`))
		case "/api/2.0/mlflow/runs/log-batch":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/api/2.0/mlflow/runs/search":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error_code":"INTERNAL_ERROR","message":"boom"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     server.URL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"

	// The task's own status update succeeds; the child-closing safety net
	// failing must not surface as an OnTaskEnd error (best-effort).
	err := handler.OnTaskEnd(context.Background(), taskInfoEnd)
	require.NoError(t, err)
}

func TestOnTaskEnd_MLflowFailure_ReturnsError(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error_code":"INTERNAL_ERROR","message":"server down"}`))
	}))
	defer server.Close()

	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     server.URL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"
	err := handler.OnTaskEnd(context.Background(), taskInfoEnd)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to update MLflow run")
}

func TestRetrieveUserContainerEnvVars_WorkspacesEnabled_InjectVars_Success(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:          "http://localhost",
		Workspace:         "test-workspace",
		WorkspacesEnabled: true,
		ParentRunID:       "test-parent-run-id",
		ExperimentID:      "test-exp",
		AuthType:          "kubernetes",
		Timeout:           "10s",
		InjectUserEnvVars: true,
	}

	expectedEnvVars := []corev1.EnvVar{
		{Name: "MLFLOW_RUN_ID", Value: "test-run-id"},
		{Name: "MLFLOW_TRACKING_URI", Value: "http://localhost"},
		{Name: "MLFLOW_EXPERIMENT_ID", Value: "test-exp"},
		{Name: "MLFLOW_WORKSPACE", Value: "test-workspace"},
		{Name: "MLFLOW_TRACKING_AUTH", Value: "kubernetes-namespaced"},
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"
	envVars, err := handler.RetrieveUserContainerEnvVars()

	require.NoError(t, err)
	assert.Equal(t, expectedEnvVars, envVars)
}

func TestRetrieveUserContainerEnvVars_WorkspacesDisabled_InjectVars_Success(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:           "http://localhost",
		WorkspacesEnabled:  false,
		ParentRunID:        "test-parent-run-id",
		ExperimentID:       "test-exp",
		AuthType:           "kubernetes",
		Timeout:            "10s",
		InsecureSkipVerify: true,
		InjectUserEnvVars:  true,
	}

	expectedEnvVars := []corev1.EnvVar{
		{Name: "MLFLOW_RUN_ID", Value: "test-run-id"},
		{Name: "MLFLOW_TRACKING_URI", Value: "http://localhost"},
		{Name: "MLFLOW_EXPERIMENT_ID", Value: "test-exp"},
		{Name: "MLFLOW_TRACKING_AUTH", Value: "kubernetes"},
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"
	envVars, err := handler.RetrieveUserContainerEnvVars()

	require.NoError(t, err)
	assert.Equal(t, expectedEnvVars, envVars)
}

func TestRetrieveUserContainerEnvVars_BasicAuth_InjectsCredentialSecretRefs(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:          "http://localhost",
		Workspace:         "test-workspace",
		WorkspacesEnabled: true,
		ParentRunID:       "test-parent-run-id",
		ExperimentID:      "test-exp",
		AuthType:          commonmlflow.AuthTypeBasicAuth,
		CredentialSecretRef: &commonplugins.CredentialSecretRef{
			UsernameKey: "username",
			PasswordKey: "password",
		},
		Timeout:           "10s",
		InjectUserEnvVars: true,
	}

	expectedEnvVars := []corev1.EnvVar{
		{Name: "MLFLOW_RUN_ID", Value: "test-run-id"},
		{Name: "MLFLOW_TRACKING_URI", Value: "http://localhost"},
		{Name: "MLFLOW_EXPERIMENT_ID", Value: "test-exp"},
		{Name: "MLFLOW_WORKSPACE", Value: "test-workspace"},
		{
			Name: commonmlflow.EnvMLflowTrackingUsername,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: commonmlflow.CredentialSecretName},
					Key:                  "username",
				},
			},
		},
		{
			Name: commonmlflow.EnvMLflowTrackingPassword,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: commonmlflow.CredentialSecretName},
					Key:                  "password",
				},
			},
		},
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"
	envVars, err := handler.RetrieveUserContainerEnvVars()

	require.NoError(t, err)
	assert.Equal(t, expectedEnvVars, envVars)
	for _, envVar := range envVars {
		assert.NotEqual(t, commonmlflow.EnvMLflowTrackingAuth, envVar.Name)
	}
}

func TestRetrieveUserContainerEnvVars_BearerAuth_InjectsCredentialSecretRef(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     commonmlflow.AuthTypeBearer,
		CredentialSecretRef: &commonplugins.CredentialSecretRef{
			TokenKey: "token",
		},
		Timeout:           "10s",
		InjectUserEnvVars: true,
	}

	expectedEnvVars := []corev1.EnvVar{
		{Name: "MLFLOW_RUN_ID", Value: "test-run-id"},
		{Name: "MLFLOW_TRACKING_URI", Value: "http://localhost"},
		{Name: "MLFLOW_EXPERIMENT_ID", Value: "test-exp"},
		{
			Name: commonmlflow.EnvMLflowTrackingToken,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: commonmlflow.CredentialSecretName},
					Key:                  "token",
				},
			},
		},
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"
	envVars, err := handler.RetrieveUserContainerEnvVars()

	require.NoError(t, err)
	assert.Equal(t, expectedEnvVars, envVars)
}

func TestRetrieveUserContainerEnvVars_EmptyRunID_Failure(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:           "http://localhost",
		Workspace:          "test-workspace",
		WorkspacesEnabled:  true,
		ParentRunID:        "test-parent-run-id",
		ExperimentID:       "test-exp",
		AuthType:           "kubernetes",
		Timeout:            "10s",
		InsecureSkipVerify: true,
		InjectUserEnvVars:  true,
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	_, err := handler.RetrieveUserContainerEnvVars()

	require.Error(t, err)
	assert.Equal(t, "MLflow run ID is empty. Cannot inject MLFLOW_RUN_ID env var", err.Error())
}

func TestRetrieveUserContainerEnvVars_InjectVarsDisabled_Success(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:           "http://localhost",
		Workspace:          "test-workspace",
		WorkspacesEnabled:  true,
		ParentRunID:        "test-parent-run-id",
		ExperimentID:       "test-exp",
		AuthType:           "kubernetes",
		Timeout:            "10s",
		InsecureSkipVerify: true,
		InjectUserEnvVars:  false,
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	handler.nestedRunID = "test-run-id"
	envVars, err := handler.RetrieveUserContainerEnvVars()

	require.NoError(t, err)
	assert.Empty(t, envVars)
}

func TestRetrieveCustomProperties_WithRunID(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	props := handler.GenerateCustomProperties(taskStartResult)

	assert.Equal(t, map[string]string{"plugins.mlflow.run_id": "test-run-id"}, props)
}

func TestRetrieveCustomProperties_EmptyRunID(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	props := handler.GenerateCustomProperties(emptyTaskStartResult)

	assert.Nil(t, props)
}

func TestRetrieveCustomProperties_NilResult(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)
	props := handler.GenerateCustomProperties(nil)

	assert.Nil(t, props)
}

func TestMapToParams_MapValue(t *testing.T) {
	params := map[string]interface{}{
		"nested_map": map[string]interface{}{
			"key1": "value1",
			"key2": 42,
		},
	}

	result := mapToParams(params)

	require.Len(t, result, 1)
	assert.Equal(t, "nested_map", result[0].Key)

	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(result[0].Value), &parsed))
	assert.Equal(t, "value1", parsed["key1"])
	assert.Equal(t, float64(42), parsed["key2"])
}

func TestMapToParams_ListValue(t *testing.T) {
	params := map[string]interface{}{
		"tags": []interface{}{"tag1", "tag2", "tag3"},
	}

	result := mapToParams(params)

	require.Len(t, result, 1)
	assert.Equal(t, "tags", result[0].Key)

	var parsed []interface{}
	require.NoError(t, json.Unmarshal([]byte(result[0].Value), &parsed))
	assert.Equal(t, []interface{}{"tag1", "tag2", "tag3"}, parsed)
}

func TestMapToParams_MixedValues(t *testing.T) {
	params := map[string]interface{}{
		"string_param": "hello",
		"int_param":    42,
		"float_param":  3.14,
		"bool_param":   true,
		"list_param":   []interface{}{1, "two", 3.0},
		"map_param":    map[string]interface{}{"nested": true},
	}

	result := mapToParams(params)
	require.Len(t, result, len(params))

	resultMap := make(map[string]string)
	for _, p := range result {
		resultMap[p.Key] = p.Value
	}

	assert.Equal(t, `"hello"`, resultMap["string_param"])
	assert.Equal(t, "42", resultMap["int_param"])
	assert.Equal(t, "3.14", resultMap["float_param"])
	assert.Equal(t, "true", resultMap["bool_param"])

	var listParsed []interface{}
	require.NoError(t, json.Unmarshal([]byte(resultMap["list_param"]), &listParsed))
	assert.Len(t, listParsed, 3)

	var mapParsed map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(resultMap["map_param"]), &mapParsed))
	assert.Equal(t, true, mapParsed["nested"])
}

func TestMapToParams_NestedMapWithList(t *testing.T) {
	params := map[string]interface{}{
		"config": map[string]interface{}{
			"layers":        []interface{}{64, 128, 256},
			"learning_rate": 0.001,
			"optimizer":     "adam",
		},
	}

	result := mapToParams(params)

	require.Len(t, result, 1)
	assert.Equal(t, "config", result[0].Key)

	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(result[0].Value), &parsed))
	assert.Equal(t, "adam", parsed["optimizer"])
	assert.Equal(t, 0.001, parsed["learning_rate"])
	assert.Equal(t, []interface{}{float64(64), float64(128), float64(256)}, parsed["layers"])
}

func TestApplyCustomProperties_Success(t *testing.T) {
	runtimeCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}

	handler, _ := NewMLflowTaskHandler(runtimeCfg)

	testProps := map[string]string{
		"plugins.mlflow.run_id": "custom-prop-run-id",
	}
	err := handler.ApplyCustomProperties(testProps)
	assert.NoError(t, err)
	assert.Equal(t, "custom-prop-run-id", handler.runtimeCfg.ParentRunID)
	assert.Equal(t, "custom-prop-run-id", handler.nestedRunID)
}

func testFormattedTags() []interface{} {
	return []interface{}{
		map[string]interface{}{
			"key":   "tag-key",
			"value": "tag-value",
		},
	}
}
