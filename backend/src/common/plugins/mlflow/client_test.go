// Copyright 2026 The Kubeflow Authors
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

package mlflow

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	commonplugins "github.com/kubeflow/pipelines/backend/src/common/plugins"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestNewClient_EmptyEndpoint_ReturnsError(t *testing.T) {
	_, err := NewClient(Config{Endpoint: ""})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "endpoint is required")
}

func TestNewClient_InvalidEndpoint_ReturnsError(t *testing.T) {
	_, err := NewClient(Config{Endpoint: "://bad"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid MLflow endpoint")
}

func TestNewClient_ValidEndpoint_Success(t *testing.T) {
	c, err := NewClient(Config{Endpoint: "http://mlflow.example.com"})
	require.NoError(t, err)
	require.NotNil(t, c)
	assert.Equal(t, "http", c.endpoint.Scheme)
	assert.Equal(t, "mlflow.example.com", c.endpoint.Host)
}

func TestNewClient_TrailingSlashTrimmed(t *testing.T) {
	c, err := NewClient(Config{Endpoint: "http://mlflow.example.com/"})
	require.NoError(t, err)
	assert.Equal(t, "", c.endpoint.Path)
}

func TestNewClient_DefaultHTTPClient(t *testing.T) {
	c, err := NewClient(Config{Endpoint: "http://mlflow.example.com"})
	require.NoError(t, err)
	require.NotNil(t, c.httpClient)
}

func TestNewClient_CustomHTTPClient(t *testing.T) {
	custom := &http.Client{Timeout: 99 * time.Second}
	c, err := NewClient(Config{Endpoint: "http://mlflow.example.com", HTTPClient: custom})
	require.NoError(t, err)
	assert.Equal(t, custom, c.httpClient)
}

func TestApplyHeaders_BearerToken(t *testing.T) {
	c, _ := NewClient(Config{
		Endpoint:    "http://mlflow.example.com",
		BearerToken: "sa-token",
	})
	req, _ := http.NewRequest("GET", "http://mlflow.example.com", nil)
	c.applyHeaders(req)
	assert.Equal(t, "Bearer sa-token", req.Header.Get("Authorization"))
	assert.Equal(t, "application/json", req.Header.Get("Content-Type"))
}

func TestApplyHeaders_NoBearerToken(t *testing.T) {
	c, _ := NewClient(Config{
		Endpoint: "http://mlflow.example.com",
	})
	req, _ := http.NewRequest("GET", "http://mlflow.example.com", nil)
	c.applyHeaders(req)
	assert.Empty(t, req.Header.Get("Authorization"))
}

func TestApplyHeaders_BasicAuth(t *testing.T) {
	c, _ := NewClient(Config{
		Endpoint: "http://mlflow.example.com",
		Username: "mlflow-user",
		Password: "mlflow-pass",
	})
	req, _ := http.NewRequest("GET", "http://mlflow.example.com", nil)
	c.applyHeaders(req)

	username, password, ok := req.BasicAuth()
	require.True(t, ok)
	assert.Equal(t, "mlflow-user", username)
	assert.Equal(t, "mlflow-pass", password)
}

func TestApplyHeaders_BasicAuthTakesPrecedenceOverBearer(t *testing.T) {
	c, _ := NewClient(Config{
		Endpoint:    "http://mlflow.example.com",
		BearerToken: "sa-token",
		Username:    "mlflow-user",
		Password:    "mlflow-pass",
	})
	req, _ := http.NewRequest("GET", "http://mlflow.example.com", nil)
	c.applyHeaders(req)

	username, password, ok := req.BasicAuth()
	require.True(t, ok)
	assert.Equal(t, "mlflow-user", username)
	assert.Equal(t, "mlflow-pass", password)
	assert.NotEqual(t, "Bearer sa-token", req.Header.Get("Authorization"))
}

func TestApplyHeaders_WorkspaceHeader(t *testing.T) {
	c, _ := NewClient(Config{
		Endpoint:          "http://mlflow.example.com",
		WorkspacesEnabled: true,
		Workspace:         "my-ns",
	})
	req, _ := http.NewRequest("GET", "http://mlflow.example.com", nil)
	c.applyHeaders(req)
	assert.Equal(t, "my-ns", req.Header.Get(workspaceHeader))
}

func TestApplyHeaders_WorkspaceHeader_DisabledWhenFalse(t *testing.T) {
	c, _ := NewClient(Config{
		Endpoint:          "http://mlflow.example.com",
		WorkspacesEnabled: false,
		Workspace:         "my-ns",
	})
	req, _ := http.NewRequest("GET", "http://mlflow.example.com", nil)
	c.applyHeaders(req)
	assert.Empty(t, req.Header.Get(workspaceHeader))
}

func TestResolveRuntimeMLflowCredentials_Bearer(t *testing.T) {
	t.Setenv(EnvMLflowTrackingToken, "custom-token")
	credentials, err := ResolveRuntimeMLflowCredentials(AuthTypeBearer)
	require.NoError(t, err)
	assert.Equal(t, AuthTypeBearer, credentials.AuthType)
	assert.Equal(t, "custom-token", credentials.BearerToken)
}

func TestResolveRuntimeMLflowCredentials_BasicAuth(t *testing.T) {
	t.Setenv(EnvMLflowTrackingUsername, "mlflow-user")
	t.Setenv(EnvMLflowTrackingPassword, "mlflow-pass")
	credentials, err := ResolveRuntimeMLflowCredentials(AuthTypeBasicAuth)
	require.NoError(t, err)
	assert.Equal(t, AuthTypeBasicAuth, credentials.AuthType)
	assert.Equal(t, "mlflow-user", credentials.Username)
	assert.Equal(t, "mlflow-pass", credentials.Password)
}

func TestResolveRuntimeMLflowCredentials_None(t *testing.T) {
	credentials, err := ResolveRuntimeMLflowCredentials(AuthTypeNone)
	require.NoError(t, err)
	assert.Equal(t, AuthTypeNone, credentials.AuthType)
	assert.Empty(t, credentials.BearerToken)
	assert.Empty(t, credentials.Username)
	assert.Empty(t, credentials.Password)
}

func TestResolveSecretMLflowCredentials_Bearer(t *testing.T) {
	clientSet := k8sfake.NewClientset(&corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:      CredentialSecretName,
			Namespace: "ns1",
		},
		Data: map[string][]byte{
			"token": []byte("custom-token"),
		},
	})

	credentials, err := ResolveSecretMLflowCredentials(
		context.Background(),
		clientSet,
		"ns1",
		&commonplugins.CredentialSecretRef{TokenKey: "token"},
		AuthTypeBearer,
	)
	require.NoError(t, err)
	assert.Equal(t, AuthTypeBearer, credentials.AuthType)
	assert.Equal(t, "custom-token", credentials.BearerToken)
}

func TestResolveSecretMLflowCredentials_BasicAuthMissingPasswordKey(t *testing.T) {
	clientSet := k8sfake.NewClientset(&corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:      CredentialSecretName,
			Namespace: "ns1",
		},
		Data: map[string][]byte{
			"username": []byte("user"),
		},
	})

	_, err := ResolveSecretMLflowCredentials(
		context.Background(),
		clientSet,
		"ns1",
		&commonplugins.CredentialSecretRef{
			UsernameKey: "username",
			PasswordKey: "custom-password-field",
		},
		AuthTypeBasicAuth,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "required MLflow password credential")
	assert.NotContains(t, err.Error(), "custom-password-field")
}

func TestGetExperimentByName_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, pathExperimentsGetByName, r.URL.Path)
		assert.Equal(t, "my-experiment", r.URL.Query().Get("experiment_name"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"experiment":{"experiment_id":"42","name":"my-experiment"}}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	exp, err := c.GetExperimentByName(context.Background(), "my-experiment")
	require.NoError(t, err)
	assert.Equal(t, "42", exp.ID)
	assert.Equal(t, "my-experiment", exp.Name)
}

func TestGetExperimentByName_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error_code":"RESOURCE_DOES_NOT_EXIST","message":"not found"}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	_, err := c.GetExperimentByName(context.Background(), "missing")
	require.Error(t, err)
	assert.True(t, IsNotFoundError(err))
}

func TestCreateExperiment_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, pathExperimentsCreate, r.URL.Path)

		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))
		assert.Equal(t, "test-exp", payload["name"])

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"experiment_id":"99"}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	id, err := c.CreateExperiment(context.Background(), "test-exp", nil)
	require.NoError(t, err)
	assert.Equal(t, "99", id)
}

func TestCreateExperiment_WithDescription(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))
		assert.Equal(t, "test-exp", payload["name"])
		assert.Equal(t, "my description", payload["description"])

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"experiment_id":"100"}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	desc := "my description"
	id, err := c.CreateExperiment(context.Background(), "test-exp", &desc)
	require.NoError(t, err)
	assert.Equal(t, "100", id)
}

func TestCreateExperiment_AlreadyExistsRecoversByName(t *testing.T) {
	// A concurrent or lost-response create leaves the experiment already
	// present; CreateExperiment recovers its id via get-by-name instead of
	// failing.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathExperimentsCreate:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error_code":"RESOURCE_ALREADY_EXISTS","message":"experiment already exists"}`))
		case pathExperimentsGetByName:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"experiment":{"experiment_id":"77","name":"test-exp"}}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	id, err := c.CreateExperiment(context.Background(), "test-exp", nil)
	require.NoError(t, err)
	assert.Equal(t, "77", id)
}

func TestCreateExperiment_RetriesTransientThenSucceeds(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable) // transient 503
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"experiment_id":"88"}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	id, err := c.CreateExperiment(context.Background(), "test-exp", nil)
	require.NoError(t, err)
	assert.Equal(t, "88", id)
	assert.GreaterOrEqual(t, atomic.LoadInt32(&calls), int32(2), "should have retried the transient failure")
}

func TestCreateRun_IdempotentRecoversAfterTransientFailure(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	// The first create times out server-side (503) but the run was committed;
	// the client finds it by its idempotency tag and reuses it — no duplicate.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathRunsCreate:
			w.WriteHeader(http.StatusServiceUnavailable)
		case pathRunsSearch:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"runs":[{"info":{"run_id":"existing-run"}}]}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	tags := []Tag{{Key: IdempotencyTagKey, Value: "kfp-run-123"}}
	runID, err := c.CreateRun(context.Background(), "exp-1", "parent", tags)
	require.NoError(t, err)
	assert.Equal(t, "existing-run", runID, "should reuse the run found by idempotency tag")
}

var tagCondition = regexp.MustCompile("tags.`([^`]+)` = '([^']*)'")

// Two requests for the same recurring tick share a KFP run ID and therefore an
// idempotency key. A transient create failure in one request must not adopt the
// parent run created by the other, or cleanup of a rejected request could close
// a parent that a running Workflow still uses.
func TestCreateRun_IdempotentRecoveryIgnoresConcurrentRequestRun(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	var createCalls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathRunsCreate:
			if atomic.AddInt32(&createCalls, 1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"own-run"}}}`))
		case pathRunsSearch:
			var body struct {
				Filter string `json:"filter"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			// Only the concurrent request's run exists. Like MLflow, return it when
			// every tag condition in the filter matches its tags.
			otherRunTags := map[string]string{IdempotencyTagKey: "kfp-run-shared", CreateRequestTagKey: "other-request"}
			for _, cond := range tagCondition.FindAllStringSubmatch(body.Filter, -1) {
				if otherRunTags[cond[1]] != cond[2] {
					_, _ = w.Write([]byte(`{"runs":[]}`))
					return
				}
			}
			_, _ = w.Write([]byte(`{"runs":[{"info":{"run_id":"other-request-run"}}]}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	tags := []Tag{{Key: IdempotencyTagKey, Value: "kfp-run-shared"}}
	runID, err := c.CreateRun(context.Background(), "exp-1", "parent", tags)
	require.NoError(t, err)
	assert.Equal(t, "own-run", runID, "recovery must not reuse a run created by a concurrent request")
	assert.Equal(t, int32(2), atomic.LoadInt32(&createCalls))
	assert.Len(t, tags, 1, "CreateRun must not modify the caller's tags")
}

// A retry must still find the run committed by its own lost-response attempt.
func TestCreateRun_IdempotentRecoveryMatchesOwnRequestID(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	var committedRequestID atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathRunsCreate:
			var body struct {
				Tags []map[string]string `json:"tags"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			for _, tag := range body.Tags {
				if tag["key"] == CreateRequestTagKey {
					committedRequestID.Store(tag["value"])
				}
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		case pathRunsSearch:
			var body struct {
				Filter string `json:"filter"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			id, _ := committedRequestID.Load().(string)
			if id != "" && strings.Contains(body.Filter, "'"+id+"'") {
				_, _ = w.Write([]byte(`{"runs":[{"info":{"run_id":"committed-run"}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"runs":[]}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	runID, err := c.CreateRun(context.Background(), "exp-1", "parent", []Tag{{Key: IdempotencyTagKey, Value: "kfp-run-7"}})
	require.NoError(t, err)
	assert.Equal(t, "committed-run", runID)
}

func TestCreateRun_DoesNotRecreateWhenSearchCannotConfirm(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	// The create fails transiently and the idempotency search also fails, so the
	// client cannot tell whether the run committed. It must NOT recreate (that
	// would risk a duplicate) and must issue exactly one create.
	var createCalls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == pathRunsCreate {
			atomic.AddInt32(&createCalls, 1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	tags := []Tag{{Key: IdempotencyTagKey, Value: "kfp-run-9"}}
	_, err := c.CreateRun(context.Background(), "exp-1", "parent", tags)
	require.Error(t, err)
	assert.Equal(t, int32(1), atomic.LoadInt32(&createCalls), "must not recreate the run when the idempotency search cannot confirm its state")
}

func TestCreateRun_NoIdempotencyTag_CreatedOnce(t *testing.T) {
	var createCalls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == pathRunsCreate {
			atomic.AddInt32(&createCalls, 1)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"run-once"}}}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	runID, err := c.CreateRun(context.Background(), "exp-1", "run", nil)
	require.NoError(t, err)
	assert.Equal(t, "run-once", runID)
	assert.Equal(t, int32(1), atomic.LoadInt32(&createCalls), "without an idempotency tag the run is created exactly once")
}

func TestCreateRun_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, pathRunsCreate, r.URL.Path)

		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))
		assert.Equal(t, "exp-1", payload["experiment_id"])
		assert.Equal(t, "my-run", payload["run_name"])
		assert.NotNil(t, payload["start_time"])

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"run-abc"}}}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	runID, err := c.CreateRun(context.Background(), "exp-1", "my-run", nil)
	require.NoError(t, err)
	assert.Equal(t, "run-abc", runID)
}

func TestCreateRun_WithTags(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))

		tags, ok := payload["tags"].([]interface{})
		require.True(t, ok)
		assert.Len(t, tags, 2)

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"run-tagged"}}}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	tags := []Tag{
		{Key: "k1", Value: "v1"},
		{Key: "k2", Value: "v2"},
	}
	runID, err := c.CreateRun(context.Background(), "exp-1", "tagged-run", tags)
	require.NoError(t, err)
	assert.Equal(t, "run-tagged", runID)
}

func TestCreateRun_ServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error_code":"INVALID_PARAMETER_VALUE","message":"bad param"}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	_, err := c.CreateRun(context.Background(), "exp-1", "fail-run", nil)
	require.Error(t, err)
	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, "INVALID_PARAMETER_VALUE", apiErr.ErrorCode)
}

func TestUpdateRun_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, pathRunsUpdate, r.URL.Path)

		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))
		assert.Equal(t, "run-1", payload["run_id"])
		assert.Equal(t, "FINISHED", payload["status"])

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	err := c.UpdateRun(context.Background(), "run-1", "FINISHED", nil)
	require.NoError(t, err)
}

func TestUpdateRun_WithEndTime(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))
		assert.Equal(t, "run-1", payload["run_id"])
		assert.NotNil(t, payload["end_time"])

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	endTime := int64(1700000000000)
	err := c.UpdateRun(context.Background(), "run-1", "FAILED", &endTime)
	require.NoError(t, err)
}

func TestSetTag_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, pathRunsSetTag, r.URL.Path)

		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))
		assert.Equal(t, "run-1", payload["run_id"])
		assert.Equal(t, "my-key", payload["key"])
		assert.Equal(t, "my-value", payload["value"])

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	err := c.SetTag(context.Background(), "run-1", "my-key", "my-value")
	require.NoError(t, err)
}

func TestSearchRuns_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, pathRunsSearch, r.URL.Path)

		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))

		ids := payload["experiment_ids"].([]interface{})
		assert.Len(t, ids, 1)
		assert.Equal(t, "exp-1", ids[0])
		assert.Equal(t, "tags.status = 'RUNNING'", payload["filter"])

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"runs":[{"info":{"run_id":"r1"}},{"info":{"run_id":"r2"}}],"next_page_token":"tok2"}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	result, err := c.SearchRuns(context.Background(), []string{"exp-1"}, "tags.status = 'RUNNING'", 100, "")
	require.NoError(t, err)
	assert.Len(t, result.Runs, 2)
	assert.Equal(t, "tok2", result.NextPageToken)
}

func TestSearchRuns_EmptyResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"runs":[]}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	result, err := c.SearchRuns(context.Background(), []string{"exp-1"}, "", 10, "")
	require.NoError(t, err)
	assert.Empty(t, result.Runs)
	assert.Empty(t, result.NextPageToken)
}

func TestSearchRuns_WithPageToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))
		assert.Equal(t, "page-2", payload["page_token"])

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"runs":[]}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	_, err := c.SearchRuns(context.Background(), []string{"exp-1"}, "", 10, "page-2")
	require.NoError(t, err)
}

func TestIsNotFoundError_True(t *testing.T) {
	err := &APIError{StatusCode: 404, ErrorCode: "RESOURCE_DOES_NOT_EXIST", Message: "not found"}
	assert.True(t, IsNotFoundError(err))
}

func TestIsNotFoundError_ByStatusCode(t *testing.T) {
	err := &APIError{StatusCode: http.StatusNotFound, ErrorCode: "UNKNOWN"}
	assert.True(t, IsNotFoundError(err))
}

func TestIsNotFoundError_False(t *testing.T) {
	err := &APIError{StatusCode: 500, ErrorCode: "INTERNAL_ERROR"}
	assert.False(t, IsNotFoundError(err))
}

func TestIsNotFoundError_NonAPIError(t *testing.T) {
	assert.False(t, IsNotFoundError(assert.AnError))
}

func TestIsAlreadyExistsError_True(t *testing.T) {
	err := &APIError{StatusCode: 409, ErrorCode: "RESOURCE_ALREADY_EXISTS"}
	assert.True(t, IsAlreadyExistsError(err))
}

func TestIsAlreadyExistsError_False(t *testing.T) {
	err := &APIError{StatusCode: 409, ErrorCode: "OTHER"}
	assert.False(t, IsAlreadyExistsError(err))
}

func TestIsAlreadyExistsError_NonAPIError(t *testing.T) {
	assert.False(t, IsAlreadyExistsError(assert.AnError))
}

func TestAPIError_ErrorString(t *testing.T) {
	err := &APIError{StatusCode: 400, ErrorCode: "BAD_REQUEST", Message: "invalid param"}
	assert.Equal(t, "MLflow API error (HTTP 400, BAD_REQUEST): invalid param", err.Error())
}

func TestDoWithRetry_RetriesOn5xx(t *testing.T) {
	var callCount int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&callCount, 1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error_code":"SERVICE_UNAVAILABLE","message":"retry later"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	// Use UpdateRun (idempotent) to verify that retryable endpoints are retried.
	c := newTestClientWithFastRetry(t, server.URL)
	err := c.UpdateRun(context.Background(), "run-1", "FINISHED", nil)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, atomic.LoadInt32(&callCount), int32(3))
}

func TestDoWithRetry_NoRetryOn4xx(t *testing.T) {
	var callCount int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&callCount, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error_code":"INVALID_PARAMETER_VALUE","message":"bad"}`))
	}))
	defer server.Close()

	// Use SetTag (idempotent, retryable) to verify 4xx stops retries.
	c := newTestClientWithFastRetry(t, server.URL)
	err := c.SetTag(context.Background(), "run-1", "key", "val")
	require.Error(t, err)
	assert.Equal(t, int32(1), atomic.LoadInt32(&callCount))
}

func TestDoWithRetry_SkipsRetryForRunsCreate(t *testing.T) {
	var callCount int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&callCount, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error_code":"SERVICE_UNAVAILABLE","message":"retry later"}`))
	}))
	defer server.Close()

	c := newTestClientWithFastRetry(t, server.URL)
	_, err := c.CreateRun(context.Background(), "exp-1", "test-run", nil)
	require.Error(t, err)
	// Non-idempotent endpoint: should be called exactly once, no retries.
	assert.Equal(t, int32(1), atomic.LoadInt32(&callCount))
}

func TestCreateExperiment_RetriesExhaustedOnPersistentFailure(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	var callCount int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&callCount, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error_code":"SERVICE_UNAVAILABLE","message":"retry later"}`))
	}))
	defer server.Close()

	c := newTestClientWithFastRetry(t, server.URL)
	_, err := c.CreateExperiment(context.Background(), "test-exp", nil)
	require.Error(t, err)
	// The transport still does not blindly retry the create; the method-level
	// idempotent retry attempts it MaxIdempotentAttempts times before giving up.
	assert.Equal(t, int32(MaxIdempotentAttempts), atomic.LoadInt32(&callCount))
}

func TestDoWithRetry_SkipsRetryForLogBatch(t *testing.T) {
	var callCount int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&callCount, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error_code":"SERVICE_UNAVAILABLE","message":"retry later"}`))
	}))
	defer server.Close()

	c := newTestClientWithFastRetry(t, server.URL)
	err := c.LogBatch(context.Background(), LogBatchRequest{RunID: "run-1"})
	require.Error(t, err)
	assert.Equal(t, int32(1), atomic.LoadInt32(&callCount))
}

func TestBuildURL_AppendsPath(t *testing.T) {
	c, _ := NewClient(Config{Endpoint: "http://mlflow.example.com/prefix"})
	u := c.buildURL("/api/2.0/mlflow/experiments/create")
	assert.Equal(t, "http://mlflow.example.com/prefix/api/2.0/mlflow/experiments/create", u.String())
}

func TestBuildURL_TrimsTrailingSlash(t *testing.T) {
	c, _ := NewClient(Config{Endpoint: "http://mlflow.example.com/prefix/"})
	u := c.buildURL("/api/2.0/mlflow/runs/create")
	assert.Equal(t, "http://mlflow.example.com/prefix/api/2.0/mlflow/runs/create", u.String())
}

// A retried 5xx is the server's answer. Callers decide on the status, so it
// must survive the retries whether they run out or the deadline ends them.
func TestDoWithRetry_KeepsTheStatusWhenRetriesRunOut(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error_code":"TEMPORARILY_UNAVAILABLE","message":"try later"}`))
			}))
			defer server.Close()

			_, err := newTestClient(t, server.URL).GetRun(context.Background(), "run-1")

			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, status, apiErr.StatusCode)
			assert.Equal(t, "try later", apiErr.Message)
		})
	}
}

func TestDoWithRetry_KeepsTheStatusWhenTheDeadlineEndsRetries(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			defer server.Close()
			c, err := NewClient(Config{Endpoint: server.URL, Retry: RetryPolicy{
				InitialInterval: 20 * time.Millisecond, MaxInterval: 20 * time.Millisecond, MaxElapsedTime: time.Minute,
			}})
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()

			_, err = c.GetRun(ctx, "run-1")

			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, status, apiErr.StatusCode)
		})
	}
}

func TestDoWithRetry_ReturnsCancellationAfterAServerError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	c, err := NewClient(Config{Endpoint: server.URL, Retry: RetryPolicy{
		InitialInterval: 20 * time.Millisecond, MaxInterval: 20 * time.Millisecond, MaxElapsedTime: time.Minute,
	}})
	require.NoError(t, err)

	_, err = c.GetRun(ctx, "run-1")

	require.ErrorIs(t, err, context.Canceled)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The last attempt describes the server now: a refused connection after an
// earlier 503 is not a 503.
func TestRetryRoundTripper_ReportsTheLastAttempt(t *testing.T) {
	calls := 0
	rt := &retryRoundTripper{
		next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
			return nil, syscall.ECONNREFUSED
		}),
		retry: RetryPolicy{InitialInterval: time.Millisecond, MaxInterval: time.Millisecond, MaxElapsedTime: 30 * time.Millisecond},
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://mlflow.example.com"+pathRunsGet, nil)
	require.NoError(t, err)

	resp, err := rt.RoundTrip(req)

	assert.Nil(t, resp)
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
}

// Cancellation after a 5xx ends the call with the cancellation, not with the
// answer the server gave.
func TestRetryRoundTripper_CancellationAfterAnAnswerEndsWithCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &retryRoundTripper{
		next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			cancel()
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}),
		retry: RetryPolicy{InitialInterval: time.Millisecond, MaxInterval: time.Millisecond, MaxElapsedTime: time.Second},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://mlflow.example.com"+pathRunsGet, nil)
	require.NoError(t, err)

	resp, err := rt.RoundTrip(req)

	assert.Nil(t, resp)
	require.ErrorIs(t, err, context.Canceled)
}

// A deadline that ends the next attempt must not hide the answer the first
// attempt got.
func TestCallWithIdempotentRetry_KeepsTheAnswerWhenTheDeadlineEndsTheNextAttempt(t *testing.T) {
	c := newTestClient(t, "http://mlflow.example.com")
	ctx, cancel := context.WithTimeout(context.Background(), idempotentRetryInitialBackoff+100*time.Millisecond)
	defer cancel()
	attempts := 0

	_, err := c.callWithIdempotentRetry(ctx, func() ([]byte, error) {
		attempts++
		if attempts == 1 {
			return nil, &APIError{StatusCode: http.StatusInternalServerError, Message: "try later"}
		}
		<-ctx.Done()
		return nil, &url.Error{Op: "Get", URL: "http://mlflow.example.com", Err: ctx.Err()}
	})

	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
}

// When every attempt ends before the deadline, a 500 followed by client
// timeouts still counts as the answer MLflow gave.
func TestCallWithIdempotentRetry_KeepsTheAnswerWhenTimeoutsUseUpTheAttempts(t *testing.T) {
	c := newTestClient(t, "http://mlflow.example.com")
	attempts := 0

	_, err := c.callWithIdempotentRetry(context.Background(), func() ([]byte, error) {
		attempts++
		if attempts == 1 {
			return nil, &APIError{StatusCode: http.StatusInternalServerError, Message: "try later"}
		}
		return nil, &url.Error{Op: "Get", URL: "http://mlflow.example.com", Err: context.DeadlineExceeded}
	})

	require.Equal(t, MaxIdempotentAttempts, attempts)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
}

// A connection error after an answer means the server is not answering now,
// so the connection error is what the caller gets when the attempts run out.
func TestCallWithIdempotentRetry_ReturnsTheConnectionErrorAfterAnAnswerWhenAttemptsRunOut(t *testing.T) {
	c := newTestClient(t, "http://mlflow.example.com")
	attempts := 0

	_, err := c.callWithIdempotentRetry(context.Background(), func() ([]byte, error) {
		attempts++
		if attempts == 1 {
			return nil, &APIError{StatusCode: http.StatusServiceUnavailable, Message: "try later"}
		}
		return nil, &url.Error{Op: "Get", URL: "http://mlflow.example.com", Err: syscall.ECONNREFUSED}
	})

	require.Equal(t, MaxIdempotentAttempts, attempts)
	var apiErr *APIError
	assert.False(t, errors.As(err, &apiErr), "the 503 must not hide the later connection error")
	assert.ErrorIs(t, err, syscall.ECONNREFUSED)
}

// http.Client.Timeout can end the last attempt with a plain transport error
// instead of a context error. The answer from the attempt before still stands.
func TestRetryRoundTripper_KeepsTheAnswerWhenTheTimerEndsTheLastAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	calls := 0
	rt := &retryRoundTripper{
		next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
			time.Sleep(time.Until(deadline))
			return nil, errors.New("net/http: request canceled")
		}),
		retry: RetryPolicy{InitialInterval: time.Millisecond, MaxInterval: time.Millisecond, MaxElapsedTime: time.Minute},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://mlflow.example.com"+pathRunsGet, nil)
	require.NoError(t, err)

	resp, err := rt.RoundTrip(req)

	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

// The client timeout and the operation deadline end together here, so the
// transport sees either one first. Both must keep the 500 from the first attempt.
func TestGetRun_KeepsTheAnswerWhenTheClientTimeoutEndsTheLastAttempt(t *testing.T) {
	const runs = 10
	lost := 0
	for i := 0; i < runs; i++ {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			<-r.Context().Done()
		}))
		c, err := NewClient(Config{
			Endpoint:   server.URL,
			HTTPClient: &http.Client{Timeout: 300 * time.Millisecond},
			Retry:      RetryPolicy{InitialInterval: time.Millisecond, MaxInterval: time.Millisecond, MaxElapsedTime: time.Minute},
		})
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)

		_, err = c.GetRun(ctx, "run-1")

		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			lost++
		}
		cancel()
		server.Close()
	}
	assert.Zero(t, lost, "runs that lost the 500 out of %d", runs)
}

// A connection reset inside an attempt means the server stopped answering, so
// the 500 from an earlier attempt must not survive the timeouts that follow.
func TestGetRun_DropsTheEarlierAnswerWhenAResetFollowsIt(t *testing.T) {
	status := func(code int, closeConn bool) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			if closeConn {
				// A reset on a reused connection is retried by net/http itself, so
				// the reset has to arrive on a new one.
				w.Header().Set("Connection", "close")
			}
			w.WriteHeader(code)
		}
	}
	reset := func(w http.ResponseWriter) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	}
	tests := []struct {
		name string
		// Replies by request number. Every other request waits for the timeout.
		replies map[int32]func(http.ResponseWriter)
	}{
		{
			name: "after a 503 in the same attempt",
			replies: map[int32]func(http.ResponseWriter){
				1: status(http.StatusInternalServerError, false),
				3: status(http.StatusServiceUnavailable, true),
				4: reset,
			},
		},
		{
			name: "as the first request of a later attempt",
			replies: map[int32]func(http.ResponseWriter){
				1: status(http.StatusInternalServerError, false),
				3: reset,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restore := idempotentRetryInitialBackoff
			idempotentRetryInitialBackoff = time.Millisecond
			defer func() { idempotentRetryInitialBackoff = restore }()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if reply, ok := tt.replies[requests.Add(1)]; ok {
					reply(w)
					return
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			c, err := NewClient(Config{
				Endpoint:   server.URL,
				HTTPClient: &http.Client{Timeout: 300 * time.Millisecond},
				Retry:      RetryPolicy{InitialInterval: time.Millisecond, MaxInterval: time.Millisecond, MaxElapsedTime: time.Minute},
			})
			require.NoError(t, err)

			_, err = c.GetRun(context.Background(), "run-1")

			// A slow machine can let the timer end an attempt before the reset,
			// which leaves a 503 or the 500 itself. Only the 500 is wrong here.
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				assert.NotEqual(t, http.StatusInternalServerError, apiErr.StatusCode, "the 500 must not outlive a reset")
			}
			assert.True(t, isRetryableTransientError(err), "the caller must see a transient failure, got %v", err)
		})
	}
}

// ---- Helpers ----

func newTestClient(t *testing.T, endpoint string) *Client {
	t.Helper()
	c, err := NewClient(Config{
		Endpoint: endpoint,
		Retry: RetryPolicy{
			InitialInterval: 1 * time.Millisecond,
			MaxInterval:     5 * time.Millisecond,
			MaxElapsedTime:  50 * time.Millisecond,
		},
	})
	require.NoError(t, err)
	return c
}

func newTestClientWithFastRetry(t *testing.T, endpoint string) *Client {
	t.Helper()
	c, err := NewClient(Config{
		Endpoint: endpoint,
		Retry: RetryPolicy{
			InitialInterval: 1 * time.Millisecond,
			MaxInterval:     10 * time.Millisecond,
			MaxElapsedTime:  2 * time.Second,
			Multiplier:      1.5,
		},
	})
	require.NoError(t, err)
	return c
}

// TestMLflowRuntimeConfig_JSONFieldAlignment verifies that the JSON keys produced by
// marshaling MLflowRuntimeConfig.
func TestMLflowRuntimeConfig_JSONFieldAlignment(t *testing.T) {
	cfg := MLflowRuntimeConfig{
		Endpoint:           "http://mlflow:5000",
		Workspace:          "ns1",
		WorkspacesEnabled:  true,
		ParentRunID:        "parent-1",
		ExperimentID:       "exp-1",
		AuthType:           "kubernetes",
		Timeout:            "30s",
		InsecureSkipVerify: true,
		InjectUserEnvVars:  true,
	}
	data, err := json.Marshal(cfg)
	require.NoError(t, err)

	var raw map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &raw))

	expectedKeys := []string{
		"endpoint",
		"workspacesEnabled",
		"workspace",
		"parentRunId",
		"experimentId",
		"authType",
		"timeout",
		"insecureSkipVerify",
		"injectUserEnvVars",
	}
	for _, key := range expectedKeys {
		assert.Contains(t, raw, key, "MLflowRuntimeConfig JSON must contain KEP key %q", key)
	}
	assert.Len(t, raw, len(expectedKeys), "MLflowRuntimeConfig JSON must contain exactly the KEP-defined keys")
}

// TestMLflowRuntimeConfig_OmitEmptyFields verifies that omitempty fields are excluded
// when their zero values are set.
func TestMLflowRuntimeConfig_OmitEmptyFields(t *testing.T) {
	cfg := MLflowRuntimeConfig{
		Endpoint:    "http://mlflow:5000",
		ParentRunID: "parent-1",
		AuthType:    "kubernetes",
	}
	data, err := json.Marshal(cfg)
	require.NoError(t, err)

	var raw map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &raw))

	// Fields with omitempty and zero values should be absent.
	assert.NotContains(t, raw, "workspace", "workspace should be omitted when empty")
	assert.NotContains(t, raw, "workspacesEnabled", "workspacesEnabled should be omitted when false")
	assert.NotContains(t, raw, "timeout", "timeout should be omitted when empty")
	assert.NotContains(t, raw, "insecureSkipVerify", "insecureSkipVerify should be omitted when false")
	assert.NotContains(t, raw, "injectUserEnvVars", "injectUserEnvVars should be omitted when false")

	// Required fields should always be present.
	assert.Contains(t, raw, "endpoint")
	assert.Contains(t, raw, "parentRunId")
	assert.Contains(t, raw, "experimentId") // present but empty string
	assert.Contains(t, raw, "authType")
}

// TestMLflowRuntimeConfig_RoundTrip verifies that marshaling and unmarshaling
// MLflowRuntimeConfig produces an identical struct.
func TestMLflowRuntimeConfig_RoundTrip(t *testing.T) {
	original := MLflowRuntimeConfig{
		Endpoint:           "http://mlflow:5000",
		Workspace:          "workspace-1",
		ParentRunID:        "parent-run-123",
		ExperimentID:       "exp-456",
		AuthType:           "kubernetes",
		Timeout:            "15s",
		InsecureSkipVerify: true,
		InjectUserEnvVars:  true,
	}
	data, err := json.Marshal(original)
	require.NoError(t, err)

	var decoded MLflowRuntimeConfig
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, original, decoded)
}

func TestLogBatch_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, pathRunsLogBatch, r.URL.Path)

		body, _ := io.ReadAll(r.Body)
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &payload))
		assert.Equal(t, "exp-1", payload["run_id"])
		assert.Equal(t, testFormattedMetrics(), payload["metrics"])
		assert.Equal(t, testFormattedParams(), payload["params"])
		assert.Equal(t, testFormattedTags(), payload["tags"])

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)

	err := c.LogBatch(context.Background(), testLogBatchRequest())
	require.NoError(t, err)
}

func TestLogBatch_ServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error_code":"INVALID_PARAMETER_VALUE","message":"bad param"}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)

	err := c.LogBatch(context.Background(), testLogBatchRequest())
	require.Error(t, err)
	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, "INVALID_PARAMETER_VALUE", apiErr.ErrorCode)
}

func testLogBatchRequest() LogBatchRequest {
	return LogBatchRequest{
		RunID: "exp-1",
		Metrics: []Metric{
			{Key: "CreateTimeSinceEpoch", Value: 1742826366000},
		},
		Params: []Param{
			{Key: "input-parameter-key", Value: "input-parameter-value"},
		},
		Tags: []Tag{
			{Key: "tag-key", Value: "tag-value"},
		},
	}
}

func testFormattedMetrics() []interface{} {
	return []interface{}{
		map[string]interface{}{
			"key":       "CreateTimeSinceEpoch",
			"step":      float64(0),
			"timestamp": float64(0),
			"value":     float64(1742826366000),
		},
	}
}

func testFormattedParams() []interface{} {
	return []interface{}{
		map[string]interface{}{
			"key":   "input-parameter-key",
			"value": "input-parameter-value",
		},
	}
}

func testFormattedTags() []interface{} {
	return []interface{}{
		map[string]interface{}{
			"key":   "tag-key",
			"value": "tag-value",
		},
	}
}

func TestGetExperimentByName_RetriesTransientThenSucceeds(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable) // transient — the pre-create lookup under load
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"experiment":{"experiment_id":"42","name":"exp"}}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	exp, err := c.GetExperimentByName(context.Background(), "exp")
	require.NoError(t, err)
	assert.Equal(t, "42", exp.ID)
	assert.GreaterOrEqual(t, atomic.LoadInt32(&calls), int32(2), "the read must retry the transient failure")
}

func TestSearchRuns_RetriesTransientThenSucceeds(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusBadGateway) // transient 502 on the POST search
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"runs":[{"info":{"run_id":"r1"}}]}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	resp, err := c.SearchRuns(context.Background(), []string{"exp-1"}, "", 1, "")
	require.NoError(t, err)
	require.Len(t, resp.Runs, 1)
	assert.GreaterOrEqual(t, atomic.LoadInt32(&calls), int32(2), "the search must retry the transient failure")
}

func TestGetExperimentByName_DoesNotRetryDefinitiveError(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusNotFound) // 4xx — definitive, not retryable
		_, _ = w.Write([]byte(`{"error_code":"RESOURCE_DOES_NOT_EXIST","message":"nope"}`))
	}))
	defer server.Close()

	c := newTestClient(t, server.URL)
	_, err := c.GetExperimentByName(context.Background(), "exp")
	require.Error(t, err)
	assert.Equal(t, int32(1), atomic.LoadInt32(&calls), "a definitive 4xx must not be retried")
}

// TestGetExperimentByName_RetriesClientTimeoutWithFreshRequest exercises the
// exact path this fix targets: the first request exceeds the per-call HTTP
// timeout (which the retryRoundTripper treats as permanent and does NOT retry
// inside a single Do), and callWithIdempotentRetry recovers it by issuing a
// fresh request. Without the method-level retry this test fails.
func TestGetExperimentByName_RetriesClientTimeoutWithFreshRequest(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			time.Sleep(300 * time.Millisecond) // first request exceeds the client timeout below
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"experiment":{"experiment_id":"77","name":"exp"}}`))
	}))
	defer server.Close()

	// Short per-call timeout so the first (slow) request times out; the round
	// tripper will not retry that timeout, so recovery must come from the
	// method-level fresh-request retry.
	c, err := NewClient(Config{
		Endpoint:   server.URL,
		HTTPClient: &http.Client{Timeout: 100 * time.Millisecond},
	})
	require.NoError(t, err)

	exp, err := c.GetExperimentByName(context.Background(), "exp")
	require.NoError(t, err)
	assert.Equal(t, "77", exp.ID)
	assert.GreaterOrEqual(t, atomic.LoadInt32(&calls), int32(2), "the per-call timeout must be retried with a fresh request")
}

func TestGetRun_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, pathRunsGet, r.URL.Path)
		assert.Equal(t, "run-1", r.URL.Query().Get("run_id"))
		_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"run-1","experiment_id":"7","status":"RUNNING"},` +
			`"data":{"tags":[{"key":"owner","value":"kfp"}]}}}`))
	}))
	defer server.Close()

	run, err := newTestClient(t, server.URL).GetRun(context.Background(), "run-1")

	require.NoError(t, err)
	assert.Equal(t, "7", run.Info.ExperimentID)
	assert.Equal(t, "RUNNING", run.Info.Status)
	assert.Equal(t, []Tag{{Key: "owner", Value: "kfp"}}, run.Data.Tags)
}

func TestGetRun_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error_code":"RESOURCE_DOES_NOT_EXIST","message":"gone"}`))
	}))
	defer server.Close()

	_, err := newTestClient(t, server.URL).GetRun(context.Background(), "run-1")

	require.Error(t, err)
	assert.True(t, IsNotFoundError(err))
}

func TestGetRun_RetriesTransientThenSucceeds(t *testing.T) {
	restore := idempotentRetryInitialBackoff
	idempotentRetryInitialBackoff = time.Millisecond
	defer func() { idempotentRetryInitialBackoff = restore }()

	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"run-1","status":"RUNNING"},"data":{}}}`))
	}))
	defer server.Close()

	run, err := newTestClientWithFastRetry(t, server.URL).GetRun(context.Background(), "run-1")

	require.NoError(t, err)
	assert.Equal(t, "RUNNING", run.Info.Status)
	assert.Equal(t, int32(2), atomic.LoadInt32(&calls))
}
