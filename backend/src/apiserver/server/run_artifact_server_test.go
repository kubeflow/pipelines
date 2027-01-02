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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/gorilla/mux"
	"github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authv1 "k8s.io/api/authentication/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// createWorkflowWithArtifact creates a workflow with a single artifact for testing
func createWorkflowWithArtifact(runUUID, nodeID, artifactName, artifactPath string) *util.Workflow {
	return util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: v1.TypeMeta{
			APIVersion: "argoproj.io/v1alpha1",
			Kind:       "Workflow",
		},
		ObjectMeta: v1.ObjectMeta{
			Name:              "test-pipeline-0",
			Namespace:         "ns1",
			UID:               "workflow1",
			Labels:            map[string]string{util.LabelKeyWorkflowRunId: runUUID},
			CreationTimestamp: v1.NewTime(time.Unix(11, 0).UTC()),
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "Workflow",
				Name:       "test-pipeline-0",
				UID:        types.UID(runUUID),
			}},
		},
		Status: v1alpha1.WorkflowStatus{
			Nodes: map[string]v1alpha1.NodeStatus{
				nodeID: {
					Outputs: &v1alpha1.Outputs{
						Artifacts: []v1alpha1.Artifact{
							{
								Name: artifactName,
								ArtifactLocation: v1alpha1.ArtifactLocation{
									S3: &v1alpha1.S3Artifact{
										Key: artifactPath,
									},
								},
							},
						},
					},
				},
			},
		},
	})
}

func syncArtifactWorkflowWithFakeCluster(
	t *testing.T,
	clientManager *resource.FakeClientManager,
	workflow *util.Workflow,
) {
	t.Helper()
	ctx := context.Background()
	workflowClient := clientManager.ExecClient().Execution(workflow.ExecutionNamespace())
	liveWorkflow, err := workflowClient.Get(ctx, workflow.ExecutionName(), v1.GetOptions{})
	require.NoError(t, err)
	workflow.UID = liveWorkflow.ExecutionObjectMeta().UID
	workflow.SetVersion(liveWorkflow.Version())
	_, err = workflowClient.Update(ctx, workflow, v1.UpdateOptions{})
	require.NoError(t, err)
}

func TestReadArtifact_Succeed(t *testing.T) {
	expectedContent := "test artifact content"
	filePath := "test/artifact.txt"

	// Setup test data
	resourceManager, manager, run := initWithOneTimeRun(t)
	defer resourceManager.Close()

	defer func() {
		if err := manager.DeleteRun(context.Background(), run.UUID); err != nil {
			t.Logf("Failed to clean up test run: %v", err)
		}
	}()

	err := resourceManager.ObjectStore().AddFile(context.TODO(), []byte(expectedContent), filePath)
	require.NoError(t, err, "Failed to add file to object store")

	workflow := createWorkflowWithArtifact(run.UUID, "node-1", "artifact-1", filePath)
	syncArtifactWorkflowWithFakeCluster(t, resourceManager, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err, "Failed to report workflow resource")

	runArtifactServer := NewRunArtifactServer(manager)

	url := fmt.Sprintf("/apis/v2/runs/%s/nodes/node-1/artifacts/artifact-1:read", run.UUID)
	req := httptest.NewRequest("GET", url, nil)

	req = mux.SetURLVars(req, map[string]string{
		"run_id":        run.UUID,
		"node_id":       "node-1",
		"artifact_name": "artifact-1",
	})

	rr := httptest.NewRecorder()

	runArtifactServer.ReadArtifact(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	validateHeaders(t, rr)

	responseBody, err := io.ReadAll(rr.Body)
	require.NoError(t, err, "Failed to read response body")

	var jsonResponse map[string]string
	err = json.Unmarshal(responseBody, &jsonResponse)
	require.NoError(t, err, "Failed to parse JSON response")

	decodedData, err := base64.StdEncoding.DecodeString(jsonResponse["data"])
	require.NoError(t, err, "Failed to decode base64 data")

	require.Equal(t, expectedContent, string(decodedData))
}

func validateHeaders(t *testing.T, rr *httptest.ResponseRecorder) {
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
	assert.Equal(t, "no-cache, private", rr.Header().Get("Cache-Control"))
	assert.Empty(t, rr.Header().Get("Content-Encoding"), "Content-Encoding should not be set for JSON response")
}

func TestReadArtifact_RunNotFound(t *testing.T) {
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer clientManager.Close()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})

	runArtifactServer := NewRunArtifactServer(resourceManager)

	url := "/apis/v2/runs/non-existent-run-id/nodes/node-1/artifacts/artifact-1:read"
	req := httptest.NewRequest("GET", url, nil)

	req = mux.SetURLVars(req, map[string]string{
		"run_id":        "non-existent-run-id",
		"node_id":       "node-1",
		"artifact_name": "artifact-1",
	})

	rr := httptest.NewRecorder()

	runArtifactServer.ReadArtifact(rr, req)

	require.NotEqual(t, http.StatusOK, rr.Code)
}

// TestReadArtifact_ErrorResponse reads the response through Result() because it
// reflects the headers committed by WriteHeader, unlike rr.Header().
func TestReadArtifact_ErrorResponse(t *testing.T) {
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer clientManager.Close()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	runArtifactServer := NewRunArtifactServer(resourceManager)

	tests := []struct {
		name         string
		vars         map[string]string
		wantStatus   int
		wantErrorMsg string
	}{
		{
			name:         "missing run_id",
			vars:         map[string]string{"node_id": "node-1", "artifact_name": "artifact-1"},
			wantStatus:   http.StatusBadRequest,
			wantErrorMsg: "run_id",
		},
		{
			name:         "run not found",
			vars:         map[string]string{"run_id": "non-existent-run-id", "node_id": "node-1", "artifact_name": "artifact-1"},
			wantStatus:   http.StatusNotFound,
			wantErrorMsg: "artifact not found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/apis/v2/runs/run/nodes/node-1/artifacts/artifact-1:read", nil)
			rr := httptest.NewRecorder()

			runArtifactServer.ReadArtifact(rr, mux.SetURLVars(req, tt.vars))

			res := rr.Result()
			defer res.Body.Close()
			assert.Equal(t, tt.wantStatus, res.StatusCode)
			assert.Equal(t, "application/json", res.Header.Get("Content-Type"))
			var body apiError
			require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
			assert.Contains(t, body.ErrorMessage, tt.wantErrorMsg)
			assert.NotEmpty(t, body.ErrorDetails)
		})
	}
}

// TestReadArtifact_ChunkedResponse validates that the HTTP endpoint
// actually streams the response in chunks, not loading it all into memory.
// This is the critical test that proves the endpoint prevents OOM errors.
func TestReadArtifact_ChunkedResponse(t *testing.T) {
	largeFileSize := 10 * 1024 * 1024 // 10MB
	t.Log("Creating test file for HTTP endpoint streaming test...")
	largeContent := make([]byte, largeFileSize)
	// Fill with predictable pattern (faster than random)
	for i := 0; i < len(largeContent); i += 1024 * 1024 {
		for j := 0; j < 1024*1024 && i+j < len(largeContent); j++ {
			largeContent[i+j] = byte((j / 1024) % 256)
		}
	}
	filePath := "test/large_artifact.bin"

	// Setup test data
	resourceManager, manager, run := initWithOneTimeRun(t)
	defer resourceManager.Close()

	defer func() {
		if err := manager.DeleteRun(context.Background(), run.UUID); err != nil {
			t.Logf("Failed to clean up test run: %v", err)
		}
	}()

	err := resourceManager.ObjectStore().AddFile(context.TODO(), largeContent, filePath)
	require.NoError(t, err, "Failed to add large file to object store")

	workflow := createWorkflowWithArtifact(run.UUID, "node-1", "large-artifact", filePath)
	syncArtifactWorkflowWithFakeCluster(t, resourceManager, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err, "Failed to report workflow resource")

	runArtifactServer := NewRunArtifactServer(manager)

	url := fmt.Sprintf("/apis/v2/runs/%s/nodes/node-1/artifacts/large-artifact:read", run.UUID)
	req := httptest.NewRequest("GET", url, nil)

	req = mux.SetURLVars(req, map[string]string{
		"run_id":        run.UUID,
		"node_id":       "node-1",
		"artifact_name": "large-artifact",
	})

	// Use a custom ResponseRecorder that tracks write operations
	rr := &ChunkedResponseRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		WriteCount:       0,
		ChunkSizes:       []int{},
	}

	runArtifactServer.ReadArtifact(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	validateHeaders(t, rr.ResponseRecorder)

	// Calculate statistics first
	maxChunkSize := 0
	totalSize := 0
	for _, size := range rr.ChunkSizes {
		if size > maxChunkSize {
			maxChunkSize = size
		}
		totalSize += size
	}

	// Log streaming statistics (before assertions so we can debug failures)
	t.Logf("Large file streaming results:")
	t.Logf("  - File size: %d MB", largeFileSize/(1024*1024))
	t.Logf("  - Write operations: %d", rr.WriteCount)
	t.Logf("  - Max chunk size: %d KB", maxChunkSize/1024)
	t.Logf("  - Total chunks: %d", len(rr.ChunkSizes))
	t.Logf("  - Total response size: %d bytes", totalSize)

	// Validate that response was written in chunks
	assert.Greater(t, rr.WriteCount, 10, fmt.Sprintf("%dMB file should be written in many chunks", largeFileSize/(1024*1024)))

	// Response will be larger than original due to base64 encoding (~33% overhead)
	assert.Greater(t, totalSize, largeFileSize, "Response should be larger due to base64 encoding")

	// Most importantly: verify chunked streaming (no single large write)
	assert.Less(t, maxChunkSize, 10*1024*1024, "No single chunk should be larger than 10MB - proves streaming")

	t.Logf("All assertions passed: HTTP endpoint correctly streams large files without loading them into memory")
}

// ChunkedResponseRecorder tracks write operations to validate chunked streaming
type ChunkedResponseRecorder struct {
	*httptest.ResponseRecorder
	WriteCount int
	ChunkSizes []int
}

func (r *ChunkedResponseRecorder) Write(p []byte) (int, error) {
	r.WriteCount++
	r.ChunkSizes = append(r.ChunkSizes, len(p))
	return r.ResponseRecorder.Write(p)
}

func TestReadArtifact_ArtifactNotFound(t *testing.T) {
	resourceManager, manager, run := initWithOneTimeRun(t)
	defer resourceManager.Close()

	defer func() {
		if err := manager.DeleteRun(context.Background(), run.UUID); err != nil {
			t.Logf("Failed to clean up test run: %v", err)
		}
	}()

	workflow := createWorkflowWithArtifact(run.UUID, "node-1", "artifact-1", "test/nonexistent.txt")
	syncArtifactWorkflowWithFakeCluster(t, resourceManager, workflow)
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err, "Failed to report workflow resource")

	runArtifactServer := NewRunArtifactServer(manager)

	url := fmt.Sprintf("/apis/v2/runs/%s/nodes/node-1/artifacts/artifact-1:read", run.UUID)
	req := httptest.NewRequest("GET", url, nil)

	req = mux.SetURLVars(req, map[string]string{
		"run_id":        run.UUID,
		"node_id":       "node-1",
		"artifact_name": "artifact-1",
	})

	rr := httptest.NewRecorder()

	runArtifactServer.ReadArtifact(rr, req)

	require.NotEqual(t, http.StatusOK, rr.Code)
}

func TestReadArtifact_MissingParameters(t *testing.T) {
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer clientManager.Close()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})

	runArtifactServer := NewRunArtifactServer(resourceManager)

	testCases := []struct {
		name               string
		vars               map[string]string
		checkSpecificError bool
		expectedMsg        string
	}{
		{
			name:               "Missing all parameters",
			vars:               map[string]string{},
			checkSpecificError: false,
			expectedMsg:        "", // Don't check specific message when all params are missing
		},
		{
			name:               "Missing run_id",
			vars:               map[string]string{"node_id": "node-1", "artifact_name": "artifact-1"},
			checkSpecificError: true,
			expectedMsg:        "missing path parameter: 'run_id'",
		},
		{
			name:               "Missing node_id",
			vars:               map[string]string{"run_id": "run-1", "artifact_name": "artifact-1"},
			checkSpecificError: true,
			expectedMsg:        "missing path parameter: 'node_id'",
		},
		{
			name:               "Missing artifact_name",
			vars:               map[string]string{"run_id": "run-1", "node_id": "node-1"},
			checkSpecificError: true,
			expectedMsg:        "missing path parameter: 'artifact_name'",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/test", nil)
			req = mux.SetURLVars(req, tc.vars)

			rr := httptest.NewRecorder()

			runArtifactServer.ReadArtifact(rr, req)

			require.Equal(t, http.StatusBadRequest, rr.Code)

			var errorResponse apiError
			err := json.Unmarshal(rr.Body.Bytes(), &errorResponse)
			require.NoError(t, err)

			if tc.checkSpecificError {
				// For specific parameter tests, check the exact error message
				require.Equal(t, tc.expectedMsg, errorResponse.ErrorMessage)
			} else {
				// For "Missing all parameters", just verify we get a missing parameter error
				// without depending on which specific parameter is checked first
				require.Contains(t, errorResponse.ErrorMessage, "missing path parameter:")
			}
		})
	}
}

func TestReadArtifact_Unauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	clientManager, manager, run := initWithOneTimeRun(t)
	require.NotNil(t, clientManager, "Failed to create client manager")
	require.NotNil(t, manager, "Failed to create manager")
	require.NotNil(t, run, "Failed to create run")

	clientManager.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})

	expectedContent := "test artifact content"
	filePath := "test/artifact.txt"

	err := resourceManager.ObjectStore().AddFile(context.TODO(), []byte(expectedContent), filePath)
	require.NoError(t, err, "Failed to add file to object store")

	workflow := createWorkflowWithArtifact(run.UUID, "node-1", "artifact-1", filePath)
	syncArtifactWorkflowWithFakeCluster(t, clientManager, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err, "Failed to report workflow resource")

	runArtifactServer := NewRunArtifactServer(resourceManager)

	url := fmt.Sprintf("/apis/v2/runs/%s/nodes/node-1/artifacts/artifact-1:read", run.UUID)
	req := httptest.NewRequest("GET", url, nil)
	// Identity arrives as an HTTP header, as it does in a real deployment.
	req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")

	req = mux.SetURLVars(req, map[string]string{
		"run_id":        run.UUID,
		"node_id":       "node-1",
		"artifact_name": "artifact-1",
	})

	rr := httptest.NewRecorder()

	runArtifactServer.ReadArtifact(rr, req)

	require.Equal(t, http.StatusForbidden, rr.Code)

	var errorResponse apiError
	err = json.Unmarshal(rr.Body.Bytes(), &errorResponse)
	require.NoError(t, err)

	require.Contains(t, errorResponse.ErrorMessage, "User 'user@google.com' is not authorized")
	require.NotContains(t, errorResponse.ErrorMessage, "this is not allowed", "review reasons can contain stored resource details")
	require.NotContains(t, errorResponse.ErrorMessage, run.K8SName)
}

// ReadArtifact is registered directly on the HTTP mux, so the caller identity
// arrives in the request headers rather than in gRPC metadata. An authorized
// caller must be able to read the artifact in multi-user mode.
func TestReadArtifact_AuthorizedOverPlainHTTP(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	clientManager, manager, run := initWithOneTimeRun(t) // default SAR fake authorizes
	defer clientManager.Close()

	expectedContent := "test artifact content"
	filePath := "test/artifact.txt"
	err := clientManager.ObjectStore().AddFile(context.TODO(), []byte(expectedContent), filePath)
	require.NoError(t, err, "Failed to add file to object store")

	workflow := createWorkflowWithArtifact(run.UUID, "node-1", "artifact-1", filePath)
	syncArtifactWorkflowWithFakeCluster(t, clientManager, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err, "Failed to report workflow resource")

	url := fmt.Sprintf("/apis/v2/runs/%s/nodes/node-1/artifacts/artifact-1:read", run.UUID)
	req := httptest.NewRequest("GET", url, nil)
	req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
	req = mux.SetURLVars(req, map[string]string{
		"run_id":        run.UUID,
		"node_id":       "node-1",
		"artifact_name": "artifact-1",
	})

	rr := httptest.NewRecorder()
	reviews := &recordingSubjectAccessReviewClient{allowed: true}
	clientManager.SubjectAccessReviewClientFake = reviews
	manager = resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{})
	NewRunArtifactServer(manager).ReadArtifact(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Len(t, reviews.requests, 1)
	require.Equal(t, common.RbacResourceVerbReadArtifact, reviews.requests[0].Verb)
	require.Equal(t, run.Namespace, reviews.requests[0].Namespace)
	require.Equal(t, run.K8SName, reviews.requests[0].Name)

	var jsonResponse map[string]string
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &jsonResponse))
	decodedData, err := base64.StdEncoding.DecodeString(jsonResponse["data"])
	require.NoError(t, err)
	require.Equal(t, expectedContent, string(decodedData))
}

func TestReadArtifactAccessErrors(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, true)
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()

	for _, tc := range []struct {
		name   string
		review client.SubjectAccessReviewInterface
		want   int
	}{
		{"missing identity", nil, http.StatusUnauthorized},
		{"review timeout", logReviewTimeout{}, http.StatusServiceUnavailable},
		{"review transport error", client.NewFakeSubjectAccessReviewClientError(), http.StatusInternalServerError},
		{"review evaluation error", &taskAccessReview{evaluationError: true}, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clients.SubjectAccessReviewClientFake = tc.review
			server := NewRunArtifactServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))
			request := httptest.NewRequest(http.MethodGet, "/artifact", nil)
			if tc.review != nil {
				request.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
			}
			request = mux.SetURLVars(request, map[string]string{RunKey: run.UUID, NodeKey: "node", ArtifactNameKey: "result"})
			response := httptest.NewRecorder()
			server.ReadArtifact(response, request)
			require.Equal(t, tc.want, response.Code)
			if tc.want == http.StatusUnauthorized {
				require.Equal(t, "Bearer", response.Header().Get("WWW-Authenticate"))
			}
			var body apiError
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			require.NotEmpty(t, body.ErrorMessage)
			require.Equal(t, body.ErrorMessage, body.ErrorDetails)
			require.NotContains(t, body.ErrorMessage, "user@google.com")
			require.NotContains(t, body.ErrorMessage, "SubjectAccessReview")
			require.NotContains(t, body.ErrorMessage, run.UUID)

			// Missing identity must give the same response for any run ID.
			// Authenticated callers still need a scope before a review can run.
			missing := mux.SetURLVars(request, map[string]string{RunKey: "missing", NodeKey: "node", ArtifactNameKey: "result"})
			noRun := httptest.NewRecorder()
			server.ReadArtifact(noRun, missing)
			if tc.review == nil {
				require.Equal(t, http.StatusUnauthorized, noRun.Code)
				require.Equal(t, response.Body.String(), noRun.Body.String())
			} else {
				require.Equal(t, http.StatusForbidden, noRun.Code)
			}
		})
	}
}

type artifactReviewClients struct {
	*resource.FakeClientManager
	authenticators []auth.Authenticator
}

func (c artifactReviewClients) ArtifactAuthenticators() []auth.Authenticator {
	return c.authenticators
}

type countingTokenReviewer struct {
	client.TokenReviewInterface
	calls int
}

func (r *countingTokenReviewer) Create(ctx context.Context, review *authv1.TokenReview, opts v1.CreateOptions) (*authv1.TokenReview, error) {
	r.calls++
	return r.TokenReviewInterface.Create(ctx, review, opts)
}

func TestRunReadTokenReview(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, true)
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()

	// A successful identity check must reach the denying access review.
	// The general API's client rejects every token, independently of these reads.
	clients.AuthenticatorsFake = auth.GetAuthenticators(client.NewFakeTokenReviewClientUnauthenticated())
	clients.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	for _, tc := range []struct {
		name     string
		reviewer client.TokenReviewInterface
		token    string
		header   bool
		want     int
	}{
		{"review unavailable", client.NewFakeTokenReviewClientError(), "fixture", false, http.StatusServiceUnavailable},
		{"rejected", client.NewFakeTokenReviewClientUnauthenticated(), "fixture", false, http.StatusUnauthorized},
		{"wrong audience", taskTokenReview{wrongAudience: true}, "fixture", false, http.StatusUnauthorized},
		{"empty bearer", client.NewFakeTokenReviewClientError(), "", false, http.StatusUnauthorized},
		{"separate review client", client.NewFakeTokenReviewClient(), "fixture", false, http.StatusForbidden},
		{"identity header first", client.NewFakeTokenReviewClientError(), "fixture", true, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviewer := &countingTokenReviewer{TokenReviewInterface: tc.reviewer}
			chain := auth.GetAuthenticators(reviewer)
			artifacts := NewRunArtifactServer(resource.NewResourceManager(artifactReviewClients{clients, chain}, &resource.ResourceManagerOptions{}))
			logs := NewRunLogServer(resource.NewLogResourceManager(clients, nil, clients.SubjectAccessReviewClient(), chain))
			for route, handler := range map[string]http.HandlerFunc{"artifact": artifacts.ReadArtifact, "log": logs.ReadRunLog} {
				t.Run(route, func(t *testing.T) {
					for _, id := range []string{run.UUID, "missing"} {
						req := httptest.NewRequest(http.MethodGet, "/read?archive_context=true", nil)
						req.Header.Set(common.AuthorizationBearerTokenHeader, common.AuthorizationBearerTokenPrefix+tc.token)
						if tc.header {
							req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
						}
						req = mux.SetURLVars(req, map[string]string{RunKey: id, NodeKey: "pod-a", ArtifactNameKey: "result"})
						w := httptest.NewRecorder()
						before := reviewer.calls
						handler(w, req)
						wantReviews := 1
						if tc.header || tc.token == "" {
							wantReviews = 0
						}
						assert.Equal(t, wantReviews, reviewer.calls-before)
						assert.Equal(t, tc.want, w.Code)
						if tc.want == http.StatusUnauthorized {
							assert.Equal(t, "Bearer", w.Header().Get("WWW-Authenticate"))
						} else {
							assert.Empty(t, w.Header().Get("WWW-Authenticate"))
						}
						assert.NotContains(t, w.Body.String(), "failed to create token review")
						assert.NotContains(t, w.Body.String(), "fixture")
					}
				})
			}
		})
	}
}

func TestReadArtifact_ImportedHistoryCannotReadForeignNamespace(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	clientManager, manager, run := initWithOneTimeRun(t)
	defer clientManager.Close()
	foreignKey := "private-artifacts/tenant-b/run/pod/output"
	require.NoError(t, clientManager.ObjectStore().AddFile(context.Background(), []byte("foreign secret"), foreignKey))
	workflow := createWorkflowWithArtifact(run.UUID, "node-1", "artifact-1", foreignKey)
	syncArtifactWorkflowWithFakeCluster(t, clientManager, workflow)
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)
	_, err = clientManager.DB().Exec(`UPDATE run_details SET ImportedFrom = ?, Namespace = ? WHERE UUID = ?`, "source-installation", "tenant-a", run.UUID)
	require.NoError(t, err)

	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/apis/v2/runs/"+run.UUID+"/nodes/node-1/artifacts/artifact-1:read", nil)
		req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
		req = mux.SetURLVars(req, map[string]string{"run_id": run.UUID, "node_id": "node-1", "artifact_name": "artifact-1"})
		response := httptest.NewRecorder()
		NewRunArtifactServer(manager).ReadArtifact(response, req)
		return response
	}
	foreign := request()
	require.Equal(t, http.StatusForbidden, foreign.Code, foreign.Body.String())
	require.NotContains(t, foreign.Body.String(), "foreign secret")

	// Existing shared-storage histories in the destination tenant retain access.
	ownKey := "private-artifacts/tenant-a/run/pod/output"
	require.NoError(t, clientManager.ObjectStore().AddFile(context.Background(), []byte("own artifact"), ownKey))
	ownWorkflow := createWorkflowWithArtifact(run.UUID, "node-1", "artifact-1", ownKey)
	_, err = clientManager.DB().Exec(`UPDATE run_details SET WorkflowRuntimeManifest = ? WHERE UUID = ?`, ownWorkflow.ToStringForStore(), run.UUID)
	require.NoError(t, err)
	own := request()
	require.Equal(t, http.StatusOK, own.Code, own.Body.String())
	var body map[string]string
	require.NoError(t, json.Unmarshal(own.Body.Bytes(), &body))
	decoded, err := base64.StdEncoding.DecodeString(body["data"])
	require.NoError(t, err)
	require.Equal(t, "own artifact", string(decoded))
}
