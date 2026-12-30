package mlflow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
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

	// Return 500 on create (transient) and 400 on search (non-retryable) so the
	// test exercises CreateRun's fail-closed error path without multi-second
	// search retry backoff.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/2.0/mlflow/runs/search" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error_code":"BAD_REQUEST","message":"search failed"}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error_code":"INTERNAL_ERROR","message":"server down"}`))
	}))
	defer server.Close()

	handler := newTestMLflowHandler(t, server.URL, "10s")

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
	rawTags, ok := createBody["tags"].([]interface{})
	require.True(t, ok, "expected tags array in create request")
	require.Len(t, rawTags, 3, "expected only parent run, idempotency, and create request tags")
	gotTags := make(map[string]string, len(rawTags))
	for _, item := range rawTags {
		entry, ok := item.(map[string]interface{})
		require.True(t, ok)
		k, _ := entry["key"].(string)
		v, _ := entry["value"].(string)
		gotTags[k] = v
	}
	assert.Equal(t, "test-parent-run-id", gotTags[commonmlflow.ParentRunTagKey])
	idempotencyUUID, err := uuid.Parse(gotTags[commonmlflow.IdempotencyTagKey])
	require.NoError(t, err, "idempotency key must be a valid UUID")
	assert.Equal(t, uuid.Version(4), idempotencyUUID.Version())
	createReqUUID, err := uuid.Parse(gotTags[commonmlflow.CreateRequestTagKey])
	require.NoError(t, err, "create request ID must be a valid UUID")
	assert.Equal(t, uuid.Version(4), createReqUUID.Version())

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

type mockMLflowRunRecord struct {
	id   string
	tags map[string]string
}

type mockMLflowSearchRequest struct {
	experimentIDs []string
	filter        string
}

var mlflowTagCondition = regexp.MustCompile("tags\\.`([^`]+)` = '([^']*)'")

func parseMLflowTagFilter(filter string) map[string]string {
	parsed := make(map[string]string)
	for _, match := range mlflowTagCondition.FindAllStringSubmatch(filter, -1) {
		parsed[match[1]] = match[2]
	}
	return parsed
}

func decodeMLflowCreateTags(r *http.Request) (map[string]string, error) {
	var body struct {
		Tags []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"tags"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, err
	}
	tags := make(map[string]string, len(body.Tags))
	for _, tag := range body.Tags {
		tags[tag.Key] = tag.Value
	}
	return tags, nil
}

func decodeMLflowSearchRequest(r *http.Request) (mockMLflowSearchRequest, error) {
	var body struct {
		ExperimentIDs []string `json:"experiment_ids"`
		Filter        string   `json:"filter"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return mockMLflowSearchRequest{}, err
	}
	return mockMLflowSearchRequest{
		experimentIDs: body.ExperimentIDs,
		filter:        body.Filter,
	}, nil
}

func filterMatchesRun(filter string, tags map[string]string) bool {
	parsed := parseMLflowTagFilter(filter)
	idem := parsed[commonmlflow.IdempotencyTagKey]
	reqID := parsed[commonmlflow.CreateRequestTagKey]
	return idem != "" && reqID != "" &&
		tags[commonmlflow.IdempotencyTagKey] == idem &&
		tags[commonmlflow.CreateRequestTagKey] == reqID
}

func retryGeneration(value int64) *int64 {
	return &value
}

func newTestMLflowHandler(t *testing.T, serverURL, timeout string) *MLflowHandler {
	t.Helper()
	handler, err := NewMLflowTaskHandler(&commonmlflow.MLflowRuntimeConfig{
		Endpoint:     serverURL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      timeout,
	})
	require.NoError(t, err)
	return handler
}

func hijackClose(w http.ResponseWriter) error {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return fmt.Errorf("test server does not support hijacking")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return err
	}
	return conn.Close()
}

func TestOnTaskStart_TransientCreateFailure_RecoversCommittedRun(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var mu sync.Mutex
	var committed []mockMLflowRunRecord
	var searches []mockMLflowSearchRequest
	var handlerErrs []error
	recordErr := func(err error) {
		mu.Lock()
		handlerErrs = append(handlerErrs, err)
		mu.Unlock()
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/create":
			tags, err := decodeMLflowCreateTags(r)
			if err != nil {
				recordErr(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			id := fmt.Sprintf("nested-run-%d", len(committed)+1)
			committed = append(committed, mockMLflowRunRecord{id: id, tags: tags})
			firstAttempt := len(committed) == 1
			mu.Unlock()

			if firstAttempt {
				// Simulate a lost response after the server commits the run.
				if err := hijackClose(w); err != nil {
					recordErr(err)
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"run":{"info":{"run_id":%q}}}`, id)
		case "/api/2.0/mlflow/runs/search":
			req, err := decodeMLflowSearchRequest(r)
			if err != nil {
				recordErr(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			searches = append(searches, req)
			var matches []map[string]interface{}
			for _, run := range committed {
				if filterMatchesRun(req.filter, run.tags) {
					matches = append(matches, map[string]interface{}{
						"info": map[string]interface{}{"run_id": run.id},
					})
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{"runs": matches}); err != nil {
				recordErr(err)
			}
		default:
			recordErr(fmt.Errorf("unexpected request path: %s", r.URL.Path))
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	handler := newTestMLflowHandler(t, server.URL, "5s")

	res, err := handler.OnTaskStart(context.Background(), taskInfoStart)
	require.NoError(t, err)
	require.Equal(t, &MLflowStartResult{RunID: "nested-run-1"}, res)

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, handlerErrs)
	require.Len(t, committed, 1, "expected exactly one committed run after recovery")
	assert.Equal(t, "test-parent-run-id", committed[0].tags[commonmlflow.ParentRunTagKey])
	idem := committed[0].tags[commonmlflow.IdempotencyTagKey]
	reqID := committed[0].tags[commonmlflow.CreateRequestTagKey]
	assert.NotEmpty(t, idem)
	assert.NotEmpty(t, reqID)
	assert.NotContains(t, committed[0].tags, commonmlflow.TaskLogicalKeyTagKey, "legacy identity fallback must not attach TaskLogicalKeyTagKey")
	require.NotEmpty(t, searches, "expected recovery search after transient create failure")
	for _, s := range searches {
		assert.Equal(t, []string{"test-exp"}, s.experimentIDs)
		assert.Equal(t, map[string]string{
			commonmlflow.IdempotencyTagKey:   idem,
			commonmlflow.CreateRequestTagKey: reqID,
		}, parseMLflowTagFilter(s.filter))
	}
}

func TestOnTaskStart_SeparateInvocations_UseDistinctIdempotencyKeys(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var mu sync.Mutex
	var committed []mockMLflowRunRecord
	var searches []mockMLflowSearchRequest
	var handlerErrs []error
	recordErr := func(err error) {
		mu.Lock()
		handlerErrs = append(handlerErrs, err)
		mu.Unlock()
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/create":
			tags, err := decodeMLflowCreateTags(r)
			if err != nil {
				recordErr(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			id := fmt.Sprintf("nested-run-%d", len(committed)+1)
			committed = append(committed, mockMLflowRunRecord{id: id, tags: tags})
			// Drop the second invocation's first create response to force its
			// recovery search while the first invocation's run is committed.
			dropSecond := len(committed) == 2
			mu.Unlock()
			if dropSecond {
				if err := hijackClose(w); err != nil {
					recordErr(err)
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"run":{"info":{"run_id":%q}}}`, id)
		case "/api/2.0/mlflow/runs/search":
			req, err := decodeMLflowSearchRequest(r)
			if err != nil {
				recordErr(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			searches = append(searches, req)
			var matches []map[string]interface{}
			for _, run := range committed {
				if filterMatchesRun(req.filter, run.tags) {
					matches = append(matches, map[string]interface{}{
						"info": map[string]interface{}{"run_id": run.id},
					})
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{"runs": matches}); err != nil {
				recordErr(err)
			}
		default:
			recordErr(fmt.Errorf("unexpected request path: %s", r.URL.Path))
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	handler1 := newTestMLflowHandler(t, server.URL, "5s")
	handler2 := newTestMLflowHandler(t, server.URL, "5s")

	res1, err := handler1.OnTaskStart(context.Background(), taskInfoStart)
	require.NoError(t, err)
	res2, err := handler2.OnTaskStart(context.Background(), taskInfoStart)
	require.NoError(t, err)

	require.Equal(t, &MLflowStartResult{RunID: "nested-run-1"}, res1)
	require.Equal(t, &MLflowStartResult{RunID: "nested-run-2"}, res2)

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, handlerErrs)
	require.Len(t, committed, 2)
	idem1 := committed[0].tags[commonmlflow.IdempotencyTagKey]
	req1 := committed[0].tags[commonmlflow.CreateRequestTagKey]
	idem2 := committed[1].tags[commonmlflow.IdempotencyTagKey]
	req2 := committed[1].tags[commonmlflow.CreateRequestTagKey]
	assert.NotEqual(t, idem1, idem2)
	assert.NotEqual(t, req1, req2)
	require.NotEmpty(t, searches, "expected recovery search for second invocation")
	for _, s := range searches {
		assert.Equal(t, []string{"test-exp"}, s.experimentIDs)
		assert.Equal(t, map[string]string{
			commonmlflow.IdempotencyTagKey:   idem2,
			commonmlflow.CreateRequestTagKey: req2,
		}, parseMLflowTagFilter(s.filter))
	}
}

func TestOnTaskStart_RecoverySearchFailure_FailsClosed(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var mu sync.Mutex
	createCalls := 0
	searchCalls := 0
	var handlerErrs []error
	recordErr := func(err error) {
		mu.Lock()
		handlerErrs = append(handlerErrs, err)
		mu.Unlock()
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/create":
			mu.Lock()
			createCalls++
			mu.Unlock()
			if err := hijackClose(w); err != nil {
				recordErr(err)
			}
		case "/api/2.0/mlflow/runs/search":
			mu.Lock()
			searchCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			recordErr(fmt.Errorf("unexpected request path: %s", r.URL.Path))
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	handler := newTestMLflowHandler(t, server.URL, "1s")

	res, err := handler.OnTaskStart(context.Background(), taskInfoStart)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "idempotency search could not confirm the run's state")
	assert.Contains(t, err.Error(), "503")
	assert.Nil(t, res)

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, handlerErrs)
	assert.Equal(t, 1, createCalls, "must fail closed and not issue another create when search cannot confirm state")
	assert.GreaterOrEqual(t, searchCalls, 1)
}

func TestOnTaskStart_ContextDeadlineStopsRetry(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	unblockSearch := make(chan struct{})
	searchStarted := make(chan struct{})
	var searchStartedOnce sync.Once
	var mu sync.Mutex
	createCalls := 0
	searchCalls := 0
	var handlerErrs []error
	recordErr := func(err error) {
		mu.Lock()
		handlerErrs = append(handlerErrs, err)
		mu.Unlock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/create":
			mu.Lock()
			createCalls++
			mu.Unlock()
			if err := hijackClose(w); err != nil {
				recordErr(err)
			}
		case "/api/2.0/mlflow/runs/search":
			mu.Lock()
			searchCalls++
			mu.Unlock()
			searchStartedOnce.Do(func() {
				close(searchStarted)
				cancel()
			})
			select {
			case <-unblockSearch:
			case <-r.Context().Done():
			}
		default:
			recordErr(fmt.Errorf("unexpected request path: %s", r.URL.Path))
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()
	// Close after registering server.Close so LIFO defer unblocks active
	// search handlers before httptest.Server waits for them to finish.
	defer close(unblockSearch)

	handler := newTestMLflowHandler(t, server.URL, "5s")

	res, err := handler.OnTaskStart(ctx, taskInfoStart)

	select {
	case <-searchStarted:
	default:
		t.Fatal("expected recovery search to start before context cancellation")
	}
	require.Error(t, err)
	// client.go:371 formats searchErr with %v rather than %w, so errors.Is
	// does not match context.Canceled when canceled during the recovery search.
	assert.Contains(t, err.Error(), context.Canceled.Error())
	assert.Nil(t, res)

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, handlerErrs)
	assert.Equal(t, 1, createCalls, "must not issue an additional create after context deadline")
	assert.GreaterOrEqual(t, searchCalls, 1)
}

func TestOnTaskStart_SequentialReplay_RecoversExistingRun(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var mu sync.Mutex
	var committed []mockMLflowRunRecord
	var searches []mockMLflowSearchRequest
	var handlerErrs []error
	recordErr := func(err error) {
		mu.Lock()
		handlerErrs = append(handlerErrs, err)
		mu.Unlock()
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/create":
			tags, err := decodeMLflowCreateTags(r)
			if err != nil {
				recordErr(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			id := fmt.Sprintf("nested-run-%d", len(committed)+1)
			committed = append(committed, mockMLflowRunRecord{id: id, tags: tags})
			mu.Unlock()
			// Simulate process death after MLflow commits R1.
			if err := hijackClose(w); err != nil {
				recordErr(err)
			}
		case "/api/2.0/mlflow/runs/search":
			req, err := decodeMLflowSearchRequest(r)
			if err != nil {
				recordErr(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			searches = append(searches, req)
			searchNum := len(searches)
			// Fail the first handler's post-create recovery search (non-retryable
			// 400) so it exits without learning R1, forcing a fresh handler replay.
			failPostCreate := searchNum == 2
			parsed := parseMLflowTagFilter(req.filter)
			var matches []map[string]interface{}
			for _, run := range committed {
				if run.tags[commonmlflow.ParentRunTagKey] == parsed[commonmlflow.ParentRunTagKey] &&
					run.tags[commonmlflow.TaskLogicalKeyTagKey] == parsed[commonmlflow.TaskLogicalKeyTagKey] {
					matches = append(matches, map[string]interface{}{
						"info": map[string]interface{}{"run_id": run.id, "status": "RUNNING"},
					})
				}
			}
			mu.Unlock()
			if failPostCreate {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{"runs": matches}); err != nil {
				recordErr(err)
			}
		default:
			recordErr(fmt.Errorf("unexpected request path: %s", r.URL.Path))
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	iter0 := int64(0)
	taskInfo := &plugins.TaskInfo{
		Name:                  "train",
		RunID:                 "kfp-run-1",
		ParentTaskID:          "parent-task-1",
		ScopePath:             "root.train",
		TaskType:              apiV2.PipelineTask_RUNTIME,
		DriverType:            "CONTAINER",
		DriverRetryGeneration: retryGeneration(0),
		IterationIndex:        &iter0,
	}

	// First driver process fails after MLflow commits nested-run-1.
	handler1 := newTestMLflowHandler(t, server.URL, "5s")
	res1, err := handler1.OnTaskStart(context.Background(), taskInfo)
	require.Error(t, err)
	assert.Nil(t, res1)

	// Fresh driver process replays the exact same logical task identity.
	handler2 := newTestMLflowHandler(t, server.URL, "5s")
	res2, err := handler2.OnTaskStart(context.Background(), taskInfo)
	require.NoError(t, err)
	require.Equal(t, &MLflowStartResult{RunID: "nested-run-1"}, res2)

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, handlerErrs)
	require.Len(t, committed, 1, "fresh handler replay must recover nested-run-1 instead of creating a duplicate")
	assert.NotEmpty(t, committed[0].tags[commonmlflow.TaskLogicalKeyTagKey])
	assert.NotEmpty(t, committed[0].tags[commonmlflow.CreateRequestTagKey])
	require.Len(t, searches, 3)
	for _, s := range searches {
		assert.Equal(t, []string{"test-exp"}, s.experimentIDs)
	}
}

func TestOnTaskStart_SequentialReplay_IsolatesParallelForAndNestedOuter(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var mu sync.Mutex
	type storedRun struct {
		experimentID string
		record       mockMLflowRunRecord
	}
	var committed []storedRun
	var handlerErrs []error
	recordErr := func(err error) {
		mu.Lock()
		handlerErrs = append(handlerErrs, err)
		mu.Unlock()
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/create":
			var body struct {
				ExperimentID string `json:"experiment_id"`
				Tags         []struct {
					Key   string `json:"key"`
					Value string `json:"value"`
				} `json:"tags"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				recordErr(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			tags := make(map[string]string, len(body.Tags))
			for _, tag := range body.Tags {
				tags[tag.Key] = tag.Value
			}
			mu.Lock()
			id := fmt.Sprintf("nested-run-%d", len(committed)+1)
			committed = append(committed, storedRun{experimentID: body.ExperimentID, record: mockMLflowRunRecord{id: id, tags: tags}})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"run":{"info":{"run_id":%q}}}`, id)
		case "/api/2.0/mlflow/runs/search":
			req, err := decodeMLflowSearchRequest(r)
			if err != nil {
				recordErr(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			parsed := parseMLflowTagFilter(req.filter)
			mu.Lock()
			var matches []map[string]interface{}
			for _, run := range committed {
				if len(req.experimentIDs) == 1 && run.experimentID == req.experimentIDs[0] &&
					run.record.tags[commonmlflow.ParentRunTagKey] == parsed[commonmlflow.ParentRunTagKey] &&
					run.record.tags[commonmlflow.TaskLogicalKeyTagKey] == parsed[commonmlflow.TaskLogicalKeyTagKey] {
					matches = append(matches, map[string]interface{}{
						"info": map[string]interface{}{"run_id": run.record.id, "status": "RUNNING"},
					})
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{"runs": matches}); err != nil {
				recordErr(err)
			}
		default:
			recordErr(fmt.Errorf("unexpected request path: %s", r.URL.Path))
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	iter0 := int64(0)
	iter1 := int64(1)
	gen0 := retryGeneration(0)
	cases := []struct {
		name         string
		parentRunID  string
		experimentID string
		taskInfo     *plugins.TaskInfo
	}{
		{
			name: "no iteration", parentRunID: "p1", experimentID: "exp-1",
			taskInfo: &plugins.TaskInfo{Name: "train", RunID: "r1", ParentTaskID: "outer-0", ScopePath: "root.loop.train", TaskType: apiV2.PipelineTask_RUNTIME, DriverType: "CONTAINER", DriverRetryGeneration: gen0, IterationIndex: nil},
		},
		{
			name: "explicit zero iteration", parentRunID: "p1", experimentID: "exp-1",
			taskInfo: &plugins.TaskInfo{Name: "train", RunID: "r1", ParentTaskID: "outer-0", ScopePath: "root.loop.train", TaskType: apiV2.PipelineTask_RUNTIME, DriverType: "CONTAINER", DriverRetryGeneration: gen0, IterationIndex: &iter0},
		},
		{
			name: "iteration one", parentRunID: "p1", experimentID: "exp-1",
			taskInfo: &plugins.TaskInfo{Name: "train", RunID: "r1", ParentTaskID: "outer-0", ScopePath: "root.loop.train", TaskType: apiV2.PipelineTask_RUNTIME, DriverType: "CONTAINER", DriverRetryGeneration: gen0, IterationIndex: &iter1},
		},
		{
			name: "different nested outer parent task", parentRunID: "p1", experimentID: "exp-1",
			taskInfo: &plugins.TaskInfo{Name: "train", RunID: "r1", ParentTaskID: "outer-1", ScopePath: "root.loop.train", TaskType: apiV2.PipelineTask_RUNTIME, DriverType: "CONTAINER", DriverRetryGeneration: gen0, IterationIndex: &iter0},
		},
		{
			name: "different parent MLflow run", parentRunID: "p2", experimentID: "exp-1",
			taskInfo: &plugins.TaskInfo{Name: "train", RunID: "r1", ParentTaskID: "outer-0", ScopePath: "root.loop.train", TaskType: apiV2.PipelineTask_RUNTIME, DriverType: "CONTAINER", DriverRetryGeneration: gen0, IterationIndex: &iter0},
		},
		{
			name: "different experiment", parentRunID: "p1", experimentID: "exp-2",
			taskInfo: &plugins.TaskInfo{Name: "train", RunID: "r1", ParentTaskID: "outer-0", ScopePath: "root.loop.train", TaskType: apiV2.PipelineTask_RUNTIME, DriverType: "CONTAINER", DriverRetryGeneration: gen0, IterationIndex: &iter0},
		},
	}

	seenIDs := make(map[string]string, len(cases))
	for _, tc := range cases {
		h, err := NewMLflowTaskHandler(&commonmlflow.MLflowRuntimeConfig{
			Endpoint:     server.URL,
			ParentRunID:  tc.parentRunID,
			ExperimentID: tc.experimentID,
			AuthType:     "kubernetes",
			Timeout:      "5s",
		})
		require.NoError(t, err)
		res, err := h.OnTaskStart(context.Background(), tc.taskInfo)
		require.NoError(t, err, tc.name)
		id := res.(*MLflowStartResult).RunID
		if prev, exists := seenIDs[id]; exists {
			t.Fatalf("%s unexpectedly reused run %s from %s", tc.name, id, prev)
		}
		seenIDs[id] = tc.name
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, handlerErrs)
	assert.Len(t, committed, len(cases))
}

func TestOnTaskStart_SequentialReplay_MultipleMatchesFailsClosed(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var mu sync.Mutex
	createCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/search":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"runs":[{"info":{"run_id":"r1","status":"RUNNING"}},{"info":{"run_id":"r2","status":"RUNNING"}}]}`))
		case "/api/2.0/mlflow/runs/create":
			mu.Lock()
			createCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	handler := newTestMLflowHandler(t, server.URL, "5s")
	res, err := handler.OnTaskStart(context.Background(), &plugins.TaskInfo{
		Name:                  "train",
		RunID:                 "kfp-run-1",
		ParentTaskID:          "parent-task-1",
		ScopePath:             "root.train",
		TaskType:              apiV2.PipelineTask_RUNTIME,
		DriverType:            "CONTAINER",
		DriverRetryGeneration: retryGeneration(0),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "matched 2 runs")
	assert.Nil(t, res)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 0, createCalls)
}

func TestOnTaskStart_SequentialReplay_PreCreateSearchFailureFailsClosed(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var mu sync.Mutex
	createCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/search":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error_code":"BAD_REQUEST","message":"search failed"}`))
		case "/api/2.0/mlflow/runs/create":
			mu.Lock()
			createCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	handler := newTestMLflowHandler(t, server.URL, "5s")
	res, err := handler.OnTaskStart(context.Background(), &plugins.TaskInfo{
		Name:                  "train",
		RunID:                 "kfp-run-1",
		ParentTaskID:          "parent-task-1",
		ScopePath:             "root.train",
		TaskType:              apiV2.PipelineTask_RUNTIME,
		DriverType:            "CONTAINER",
		DriverRetryGeneration: retryGeneration(0),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "task identity search failed")
	assert.Nil(t, res)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 0, createCalls)
}

func TestDeriveNestedRunIdentityKey(t *testing.T) {
	baseKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	k1, err := deriveNestedRunIdentityKey(baseKey, 0, "CONTAINER")
	require.NoError(t, err)
	k2, err := deriveNestedRunIdentityKey(baseKey, 0, "CONTAINER")
	require.NoError(t, err)
	assert.Equal(t, k1, k2, "identical inputs must produce deterministic identity")

	kGen1, err := deriveNestedRunIdentityKey(baseKey, 1, "CONTAINER")
	require.NoError(t, err)
	assert.NotEqual(t, k1, kGen1, "different manual-retry generations must produce distinct identities")

	kDag, err := deriveNestedRunIdentityKey(baseKey, 0, "DAG")
	require.NoError(t, err)
	assert.NotEqual(t, k1, kDag, "different driver types must produce distinct identities")
}

func TestOnTaskStart_ManualRetryAndDriverType_CreateDistinctNestedRuns(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	type storedRun struct {
		runID  string
		status string
		tags   map[string]string
	}
	var (
		mu     sync.Mutex
		runs   []storedRun
		nextID int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/search":
			var req struct {
				Filter string `json:"filter"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			var matched []map[string]interface{}
			for _, run := range runs {
				tagVal := run.tags[commonmlflow.TaskLogicalKeyTagKey]
				if tagVal != "" && strings.Contains(req.Filter, tagVal) {
					matched = append(matched, map[string]interface{}{
						"info": map[string]interface{}{"run_id": run.runID, "status": run.status},
					})
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"runs": matched})
		case "/api/2.0/mlflow/runs/create":
			var req struct {
				Tags []struct {
					Key   string `json:"key"`
					Value string `json:"value"`
				} `json:"tags"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			tags := make(map[string]string, len(req.Tags))
			for _, tg := range req.Tags {
				tags[tg.Key] = tg.Value
			}
			mu.Lock()
			nextID++
			id := fmt.Sprintf("nested-%d", nextID)
			runs = append(runs, storedRun{runID: id, status: "RUNNING", tags: tags})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"run": map[string]interface{}{"info": map[string]interface{}{"run_id": id, "status": "RUNNING"}},
			})
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	iter := int64(0)
	base := plugins.TaskInfo{
		Name:                  "train",
		RunID:                 "kfp-run-1",
		ParentTaskID:          "outer-0",
		ScopePath:             "root.outer.inner",
		TaskType:              apiV2.PipelineTask_RUNTIME,
		DriverType:            "CONTAINER",
		DriverRetryGeneration: retryGeneration(0),
		IterationIndex:        &iter,
	}

	h1 := newTestMLflowHandler(t, server.URL, "5s")
	res1, err := h1.OnTaskStart(context.Background(), &base)
	require.NoError(t, err)
	assert.Equal(t, "nested-1", res1.(*MLflowStartResult).RunID)

	// Automatic retry / sequential replay with same generation and driver type reuses nested-1.
	hReplay := newTestMLflowHandler(t, server.URL, "5s")
	resReplay, err := hReplay.OnTaskStart(context.Background(), &base)
	require.NoError(t, err)
	assert.Equal(t, "nested-1", resReplay.(*MLflowStartResult).RunID)

	// Manual retry (generation incremented) creates a new nested run.
	manualRetry := base
	manualRetry.DriverRetryGeneration = retryGeneration(1)
	hManual := newTestMLflowHandler(t, server.URL, "5s")
	resManual, err := hManual.OnTaskStart(context.Background(), &manualRetry)
	require.NoError(t, err)
	assert.Equal(t, "nested-2", resManual.(*MLflowStartResult).RunID)

	// Different driver type creates a distinct nested run.
	otherDriver := base
	otherDriver.DriverType = "DAG"
	hDriver := newTestMLflowHandler(t, server.URL, "5s")
	resDriver, err := hDriver.OnTaskStart(context.Background(), &otherDriver)
	require.NoError(t, err)
	assert.Equal(t, "nested-3", resDriver.(*MLflowStartResult).RunID)

	// Same inner iteration index under different outer parent task ID creates a distinct nested run.
	otherOuter := base
	otherOuter.ParentTaskID = "outer-1"
	hOuter := newTestMLflowHandler(t, server.URL, "5s")
	resOuter, err := hOuter.OnTaskStart(context.Background(), &otherOuter)
	require.NoError(t, err)
	assert.Equal(t, "nested-4", resOuter.(*MLflowStartResult).RunID)
}

// A manual retry runs the same logical task with a fresh driver process, so on
// current main it looks exactly like a replay of the failed attempt. Until the
// driver reports a manual retry generation (#14622), the handler must not adopt
// a run by task identity: the retried attempt has to get its own nested run.
func TestOnTaskStart_UnknownRetryGeneration_DoesNotAdoptExistingRun(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	var mu sync.Mutex
	createCalls, searchCalls := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/runs/search":
			mu.Lock()
			searchCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			// The failed attempt's nested run is visible and matches the identity
			// the retried attempt would derive.
			_, _ = w.Write([]byte(`{"runs":[{"info":{"run_id":"nested-from-failed-attempt","status":"RUNNING"}}]}`))
		case "/api/2.0/mlflow/runs/create":
			mu.Lock()
			createCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"nested-new-attempt"}}}`))
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	iter := int64(0)
	handler := newTestMLflowHandler(t, server.URL, "5s")
	res, err := handler.OnTaskStart(context.Background(), &plugins.TaskInfo{
		Name:                  "train",
		RunID:                 "kfp-run-1",
		ParentTaskID:          "parent-task-1",
		ScopePath:             "root.train",
		TaskType:              apiV2.PipelineTask_RUNTIME,
		DriverType:            "CONTAINER",
		DriverRetryGeneration: nil,
		IterationIndex:        &iter,
	})
	require.NoError(t, err)
	require.Equal(t, &MLflowStartResult{RunID: "nested-new-attempt"}, res)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 0, searchCalls, "without a retry generation there is no attempt identity to search for")
	assert.Equal(t, 1, createCalls)
}

func TestOnTaskStart_UnknownRetryGeneration_EmptyRunIDReturnsError(t *testing.T) {
	cleanup := setupSAToken(t)
	defer cleanup()

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "empty JSON object", body: `{}`},
		{name: "JSON null", body: `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			createCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/2.0/mlflow/runs/create":
					mu.Lock()
					createCalls++
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.body))
				default:
					http.Error(w, "unexpected path", http.StatusNotFound)
				}
			}))
			defer server.Close()

			iter := int64(0)
			handler := newTestMLflowHandler(t, server.URL, "5s")
			res, err := handler.OnTaskStart(context.Background(), &plugins.TaskInfo{
				Name:                  "train",
				RunID:                 "kfp-run-1",
				ParentTaskID:          "parent-task-1",
				ScopePath:             "root.train",
				TaskType:              apiV2.PipelineTask_RUNTIME,
				DriverType:            "CONTAINER",
				DriverRetryGeneration: nil,
				IterationIndex:        &iter,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "empty run_id")
			assert.Nil(t, res)
			assert.Empty(t, handler.nestedRunID)

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, 1, createCalls)
		})
	}
}
