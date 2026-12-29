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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gorilla/mux"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/s3bucket"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestNewRunLogServer(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := NewRunLogServer(manager)
	assert.NotNil(t, server)
	assert.NotNil(t, server.resourceManager)
	assert.NotNil(t, server.httpClient)
}

func TestRunLogServer_writeErrorToResponse(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := NewRunLogServer(manager)

	recorder := httptest.NewRecorder()
	server.writeErrorToResponse(recorder, http.StatusBadRequest, assert.AnError)

	assert.Equal(t, http.StatusBadRequest, recorder.Code)

	var errorResponse apiError
	err := json.Unmarshal(recorder.Body.Bytes(), &errorResponse)
	assert.Nil(t, err)
	assert.Contains(t, errorResponse.ErrorMessage, assert.AnError.Error())
}

func TestReadRunLog_MissingRunId(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := NewRunLogServer(manager)

	// URL path is irrelevant here — mux.SetURLVars overrides variable extraction.
	req := httptest.NewRequest("GET", "/test", nil)
	req = mux.SetURLVars(req, map[string]string{})

	recorder := httptest.NewRecorder()
	server.ReadRunLog(recorder, req)

	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Equal(t, "private, no-store", recorder.Result().Header.Get("Cache-Control"))
	assert.Contains(t, recorder.Body.String(), RunKey)
}

func TestReadRunLog_MissingNodeId(t *testing.T) {
	clients, manager, _ := initWithExperiment(t)
	defer clients.Close()
	server := NewRunLogServer(manager)

	// URL path is irrelevant here — mux.SetURLVars overrides variable extraction.
	req := httptest.NewRequest("GET", "/test", nil)
	req = mux.SetURLVars(req, map[string]string{
		RunKey: "some-run-id",
	})

	recorder := httptest.NewRecorder()
	server.ReadRunLog(recorder, req)

	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Equal(t, "private, no-store", recorder.Result().Header.Get("Cache-Control"))
	assert.Contains(t, recorder.Body.String(), NodeKey)
}

func TestReadRunLog_Unauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()

	// Deny access for the log read while keeping the seeded run intact, so the
	// request reaches the authorization check rather than failing earlier.
	clients.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	server := NewRunLogServer(manager)

	req := httptest.NewRequest("GET", "/apis/v2/runs/"+run.UUID+"/nodes/node-1/log", nil)
	req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
	req = mux.SetURLVars(req, map[string]string{
		RunKey:  run.UUID,
		NodeKey: "node-1",
	})

	recorder := httptest.NewRecorder()
	server.ReadRunLog(recorder, req)

	assert.Equal(t, http.StatusForbidden, recorder.Code)
	assert.Equal(t, "application/json", recorder.Result().Header.Get("Content-Type"))
	assert.Contains(t, recorder.Body.String(), "Check if you have access to namespace")
}

// Shared read mode auto-approves the get and list verbs, so log reads use the
// dedicated readLog verb to stay behind a SubjectAccessReview. This pins that:
// an unauthorized caller must still get a 403 with shared read enabled.
func TestReadRunLog_SharedReadModeStillDenied(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.MultiUserModeSharedReadAccess, "true")
	defer viper.Set(common.MultiUserModeSharedReadAccess, "false")

	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()

	clients.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	server := NewRunLogServer(manager)

	req := httptest.NewRequest("GET", "/apis/v2/runs/"+run.UUID+"/nodes/node-1/log", nil)
	req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
	req = mux.SetURLVars(req, map[string]string{
		RunKey:  run.UUID,
		NodeKey: "node-1",
	})

	recorder := httptest.NewRecorder()
	server.ReadRunLog(recorder, req)

	assert.Equal(t, http.StatusForbidden, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "Check if you have access to namespace")
}

// A pod whose run id label does not match the requested run is rejected inside
// ReadLog, after the handler has already started its response. This pins that
// the handler does not commit a 200 before that validation: the failure must
// still surface to the client as a non-2xx JSON response.
func TestReadRunLog_PodNotFromRun(t *testing.T) {
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()

	foreignPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "victim-pod",
			Namespace: "ns1",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: "some-other-run"},
		},
	}
	clients.KubernetesCoreClientFake = client.NewFakeKubernetesCoreClientWithPod(foreignPod)
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false})
	server := NewRunLogServer(manager)

	req := httptest.NewRequest("GET", "/apis/v2/runs/"+run.UUID+"/nodes/victim-pod/log", nil)
	req = mux.SetURLVars(req, map[string]string{
		RunKey:  run.UUID,
		NodeKey: "victim-pod",
	})

	recorder := httptest.NewRecorder()
	server.ReadRunLog(recorder, req)

	assert.Equal(t, http.StatusForbidden, recorder.Code)
	assert.Empty(t, recorder.Header().Get("X-KFP-Log-Source"))
	assert.Equal(t, "application/json", recorder.Result().Header.Get("Content-Type"))
	assert.NotContains(t, recorder.Body.String(), "victim-pod")
}

func TestReadRunLog_AuthorizedOverPlainHTTP(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	clients, manager, run := initWithOneTimeRun(t) // default SAR fake authorizes
	defer clients.Close()
	server := NewRunLogServer(manager)

	req := httptest.NewRequest("GET", "/apis/v2/runs/"+run.UUID+"/nodes/node-1/log", nil)
	req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")

	_, authErr := server.authorize(req, run.UUID, func(string) bool { return true })
	assert.NoError(t, authErr)
}

type logTestKubernetesCore struct {
	kubernetes.Interface
}

func (c *logTestKubernetesCore) PodClient(namespace string) typedcorev1.PodInterface {
	return c.CoreV1().Pods(namespace)
}

func (c *logTestKubernetesCore) GetClientSet() kubernetes.Interface {
	return c.Interface
}

func TestReadRunLog_ForwardsFollowQueryToPodLogs(t *testing.T) {
	for _, tc := range []struct {
		query      string
		wantFollow bool
	}{
		{query: "", wantFollow: false},
		{query: "?follow=false", wantFollow: false},
		{query: "?follow=true", wantFollow: true},
	} {
		t.Run(tc.query, func(t *testing.T) {
			clients, _, run := initWithOneTimeRun(t)
			defer clients.Close()
			logRequests := make(chan string, 1)
			kubeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/namespaces/ns1/pods/node-1":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(&corev1.Pod{
						TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
						ObjectMeta: metav1.ObjectMeta{Name: "node-1", Namespace: "ns1", Labels: map[string]string{util.LabelKeyWorkflowRunId: run.UUID}},
					})
				case "/api/v1/namespaces/ns1/pods/node-1/log":
					logRequests <- r.URL.Query().Get("follow")
					w.Header().Set("Content-Type", "text/plain")
					_, _ = w.Write([]byte("IR run log\n"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer kubeServer.Close()
			kubeClient, err := kubernetes.NewForConfig(&rest.Config{Host: kubeServer.URL})
			require.NoError(t, err)
			clients.KubernetesCoreClientFake = &logTestKubernetesCore{Interface: kubeClient}
			manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
			server := NewRunLogServer(manager)
			router := mux.NewRouter()
			router.HandleFunc("/apis/v2/runs/{run_id}/nodes/{node_id}/log", server.ReadRunLog).Methods(http.MethodGet)
			req := httptest.NewRequest(http.MethodGet, "/apis/v2/runs/"+run.UUID+"/nodes/node-1/log"+tc.query, nil)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Equal(t, "IR run log\n", response.Body.String())
			require.Equal(t, tc.wantFollow, response.Flushed)
			require.Equal(t, "text/plain", response.Header().Get("Content-Type"))
			require.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
			select {
			case follow := <-logRequests:
				require.Equal(t, tc.wantFollow, follow == "true")
			default:
				t.Fatal("the request did not reach pod logs")
			}
		})
	}
}

type archiveClientManager struct {
	resource.ClientManagerInterface
	store storage.ObjectStore
}

func (c *archiveClientManager) ObjectStore() storage.ObjectStore { return c.store }

func TestReadRunLog_ImportedArchiveStatus(t *testing.T) {
	t.Setenv("KFP_LOG_ARCHIVE_KEY_FORMAT", "")
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	const key = "private-artifacts/tenant-a/workflow-a/2026/11/12/pod-a/main.log"
	const derived = `{"metadata":{"creationTimestamp":"2026-11-12T01:02:03Z"}}`
	recorded := func(key string) string {
		return fmt.Sprintf(`{"status":{"nodes":{"pod-a":{"outputs":{"artifacts":[{"name":"main-logs","s3":{"key":%q}}]}}}}}`, key)
	}
	for _, tc := range []struct {
		name, manifest, code   string
		providerStatus, status int
		marker                 string
	}{
		{"recorded key missing", recorded(key), "NoSuchKey", 404, 404, "unavailable"},
		{"derived key missing", derived, "NoSuchKey", 404, 404, "unavailable"},
		{"missing bucket", derived, "NoSuchBucket", 404, 500, ""},
		{"ambiguous miss", derived, "NotFound", 404, 500, ""},
		{"mismatched status", derived, "NoSuchKey", 500, 500, ""},
		{"access denied", derived, "AccessDenied", 403, 403, ""},
		{"foreign key", recorded("private-artifacts/tenant-a/workflow-b/2026/11/12/pod-a/main.log"), "", 0, 403, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Exercise the SDK, Go CDK and KFP error wrappers together.
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.providerStatus == 0 {
					t.Error("unexpected storage read")
					w.WriteHeader(http.StatusForbidden)
					return
				}
				assert.Equal(t, "/logs/"+key, r.URL.Path)
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(tc.providerStatus)
				fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", tc.code)
			}))
			defer endpoint.Close()
			client := s3.New(s3.Options{
				BaseEndpoint: aws.String(endpoint.URL), Region: "us-east-1", UsePathStyle: true,
				Credentials: aws.AnonymousCredentials{}, RetryMaxAttempts: 1,
			})
			bucket, err := s3bucket.Open(t.Context(), client, "logs", nil)
			require.NoError(t, err)
			defer bucket.Close()
			cm := &archiveClientManager{ClientManagerInterface: clients, store: storage.NewBlobObjectStore(bucket, "")}
			server := NewRunLogServer(resource.NewResourceManager(cm, &resource.ResourceManagerOptions{}))
			_, err = clients.DB().Exec(`UPDATE run_details SET ImportedFrom = ?, Namespace = ?, Name = ?, WorkflowRuntimeManifest = ? WHERE UUID = ?`, "source", "tenant-a", "workflow-a", tc.manifest, run.UUID)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/log", nil)
			req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
			req = mux.SetURLVars(req, map[string]string{RunKey: run.UUID, NodeKey: "pod-a"})
			response := httptest.NewRecorder()
			server.ReadRunLog(response, req)
			assert.Equal(t, tc.status, response.Code)
			assert.Equal(t, tc.marker, response.Result().Header.Get("X-KFP-Log-Source"))
			assert.Equal(t, "private, no-store", response.Result().Header.Get("Cache-Control"))
			assert.NotContains(t, response.Body.String(), "private-artifacts/")
		})
	}
}

func TestRunLogArchiveContextDatabaseFailure(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprintf("multiUser=%t", multi), func(t *testing.T) {
			viper.Set(common.MultiUserMode, multi)
			clients, manager, run := initWithOneTimeRun(t)
			server := NewRunLogServer(manager)
			read := func(id, path string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
				req = mux.SetURLVars(req, map[string]string{RunKey: id, NodeKey: "pod-a"})
				response := httptest.NewRecorder()
				server.ReadRunLog(response, req)
				return response
			}
			missing := read("missing-run", "/log?archive_context=true")
			require.NoError(t, clients.Close())
			assert.Equal(t, http.StatusForbidden, missing.Code)
			assert.Empty(t, missing.Header().Get("X-KFP-Log-Source"))

			// Multi-user requests read the run during authorization. Standalone
			// requests reach the archive-context lookup before reading it.
			outage := read(run.UUID, "/log?archive_context=true")
			assert.Equal(t, http.StatusInternalServerError, outage.Code)
			assert.Empty(t, outage.Header().Get("X-KFP-Log-Source"))
			assert.Equal(t, "private, no-store", outage.Header().Get("Cache-Control"))
			assert.NotContains(t, outage.Body.String(), "database is closed")
			assert.NotContains(t, outage.Body.String(), run.UUID)
			if !multi {
				plain := read(run.UUID, "/log")
				require.Equal(t, http.StatusInternalServerError, plain.Code)
				assert.NotContains(t, plain.Body.String(), "database is closed")
				assert.Contains(t, plain.Body.String(), "failed to read run logs")
			}
		})
	}
}

func TestRunLogArchiveContextAuthorized(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, manager, run := initWithOneTimeRun(t)
	defer clients.Close()
	server := NewRunLogServer(manager)
	req := httptest.NewRequest("GET", "/log?archive_context=true", nil)
	req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
	req = mux.SetURLVars(req, map[string]string{RunKey: run.UUID, NodeKey: "nonexistent-pod"})
	response := httptest.NewRecorder()
	server.ReadRunLog(response, req)
	assert.Equal(t, http.StatusOK, response.Code)
	assert.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
	var identity resource.RunLogArchiveContext
	assert.NoError(t, json.Unmarshal(response.Body.Bytes(), &identity))
	assert.Equal(t, run.UUID, identity.RunID)
	assert.Equal(t, run.Namespace, identity.Namespace)
	assert.Equal(t, run.K8SName, identity.WorkflowName)
	// Imported histories receive the same authorized scope, but archive-only access.
	_, err := clients.DB().Exec("UPDATE run_details SET ImportedFrom = ? WHERE UUID = ?", "foreign-installation", run.UUID)
	assert.NoError(t, err)
	response = httptest.NewRecorder()
	server.ReadRunLog(response, req)
	assert.Equal(t, http.StatusOK, response.Code)
	assert.NoError(t, json.Unmarshal(response.Body.Bytes(), &identity))
	assert.True(t, identity.ArchiveOnly)
	assert.Equal(t, run.K8SName, identity.WorkflowName)
	clients.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	server = NewRunLogServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false}))
	response = httptest.NewRecorder()
	server.ReadRunLog(response, req)
	assert.Equal(t, http.StatusForbidden, response.Code)
	assert.NotContains(t, response.Body.String(), "workflowName")
	assert.Contains(t, response.Body.String(), "failed to authorize the request")
}

type importedLogNamedSAR struct {
	requests []*authzv1.ResourceAttributes
}

func (s *importedLogNamedSAR) Create(_ context.Context, request *authzv1.SubjectAccessReview, _ metav1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	attributes := request.Spec.ResourceAttributes
	s.requests = append(s.requests, attributes)
	allowed := attributes != nil && attributes.Namespace == "tenant-a" && attributes.Name == "allowed-workflow" && attributes.Resource == "runs" && attributes.Verb == common.RbacResourceVerbReadLog
	return &authzv1.SubjectAccessReview{Status: authzv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
}

func TestImportedLogContextUsesExactNamedPermission(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	for _, scope := range []struct {
		namespace, name string
		allowed         bool
	}{
		{"tenant-a", "allowed-workflow", true},
		{"tenant-a", "other-workflow", false},
		{"tenant-b", "allowed-workflow", false},
	} {
		t.Run(scope.namespace+"/"+scope.name, func(t *testing.T) {
			clients, _, run := initWithOneTimeRun(t)
			defer clients.Close()
			_, err := clients.DB().Exec(`UPDATE run_details SET ImportedFrom = ?, Namespace = ?, Name = ? WHERE UUID = ?`, "submitted-source", scope.namespace, scope.name, run.UUID)
			assert.NoError(t, err)
			sar := &importedLogNamedSAR{}
			clients.SubjectAccessReviewClientFake = sar
			server := NewRunLogServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false}))
			req := httptest.NewRequest("GET", "/log?archive_context=true", nil)
			req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
			req = mux.SetURLVars(req, map[string]string{RunKey: run.UUID, NodeKey: "pod-a"})
			response := httptest.NewRecorder()
			server.ReadRunLog(response, req)
			if scope.allowed {
				assert.Equal(t, http.StatusOK, response.Code)
				var result resource.RunLogArchiveContext
				assert.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
				assert.True(t, result.ArchiveOnly)
				assert.Equal(t, scope.namespace, result.Namespace)
				assert.Equal(t, scope.name, result.WorkflowName)
			} else {
				assert.Equal(t, http.StatusForbidden, response.Code)
				assert.NotContains(t, response.Body.String(), "archiveOnly")
			}
			if assert.Len(t, sar.requests, 1) {
				assert.Equal(t, scope.namespace, sar.requests[0].Namespace)
				assert.Equal(t, scope.name, sar.requests[0].Name)
			}
		})
	}
}

func TestRunLogScopeLookup(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	sar := &importedLogNamedSAR{}
	clients.SubjectAccessReviewClientFake = sar
	server := NewRunLogServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false}))
	req := httptest.NewRequest(http.MethodGet, "/log?archive_context=true", nil)
	req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
	req = mux.SetURLVars(req, map[string]string{RunKey: run.UUID, NodeKey: "pod-a"})
	check := func(status int) {
		t.Helper()
		response := httptest.NewRecorder()
		server.ReadRunLog(response, req)
		assert.Equal(t, status, response.Code)
		assert.Empty(t, response.Header().Get("X-KFP-Log-Source"))
		assert.NotContains(t, response.Body.String(), run.UUID)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := clients.DB().Exec(query, args...)
		require.NoError(t, err)
	}

	// A failure reading tasks must not affect a denied request.
	exec("ALTER TABLE tasks RENAME TO unavailable_tasks")
	check(http.StatusForbidden)
	assert.Len(t, sar.requests, 1)

	// A legacy run inherits its experiment namespace without loading tasks.
	exec("UPDATE experiments SET Namespace = 'tenant-a' WHERE UUID = ?", run.ExperimentId)
	exec("UPDATE run_details SET Namespace = '', Name = 'allowed-workflow' WHERE UUID = ?", run.UUID)
	_, authErr := server.authorize(req, run.UUID, func(string) bool { return true })
	assert.NoError(t, authErr)
	exec("UPDATE experiments SET Namespace = '' WHERE UUID = ?", run.ExperimentId)
	check(http.StatusForbidden)
	// Older records may store the scope as a resource reference.
	exec(`INSERT INTO resource_references
		(ResourceUUID, ResourceType, ReferenceUUID, ReferenceName, ReferenceType, Relationship, Payload)
		VALUES (?, 'Run', 'tenant-a', '', 'Namespace', 'Owner', '{"ReferenceType":"Namespace","ReferenceUUID":"tenant-a"}')`, run.UUID)
	_, authErr = server.authorize(req, run.UUID, func(string) bool { return true })
	assert.NoError(t, authErr)
	exec("UPDATE run_details SET Name = '' WHERE UUID = ?", run.UUID)
	check(http.StatusForbidden)
	assert.Len(t, sar.requests, 3)

	exec("UPDATE run_details SET Name = 'allowed-workflow' WHERE UUID = ?", run.UUID)
	exec("DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = 'Run'", run.UUID)
	exec("ALTER TABLE unavailable_tasks RENAME TO tasks")
	exec("ALTER TABLE experiments RENAME TO unavailable_experiments")
	check(http.StatusInternalServerError)
}

type logReviewTimeout struct{}

func (logReviewTimeout) Create(context.Context, *authzv1.SubjectAccessReview, metav1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	return nil, context.DeadlineExceeded
}

func TestRunLogAuthorizationOutage(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	for _, tc := range []struct {
		name   string
		review client.SubjectAccessReviewInterface
		status int
	}{
		{"timeout", logReviewTimeout{}, http.StatusServiceUnavailable},
		{"transport", client.NewFakeSubjectAccessReviewClientError(), http.StatusInternalServerError},
		{"evaluation", &taskAccessReview{evaluationError: true}, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clients.SubjectAccessReviewClientFake = tc.review
			server := NewRunLogServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{CollectMetrics: false}))
			for id, want := range map[string]int{run.UUID: tc.status, "missing-run": http.StatusForbidden} {
				req := httptest.NewRequest(http.MethodGet, "/log", nil)
				req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
				req = mux.SetURLVars(req, map[string]string{RunKey: id, NodeKey: "pod-a"})
				response := httptest.NewRecorder()
				server.ReadRunLog(response, req)
				require.Equal(t, want, response.Code)
				assert.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
				assert.Empty(t, response.Header().Get("X-KFP-Log-Source"))
				assert.NotContains(t, response.Body.String(), id)
				assert.NotContains(t, response.Body.String(), "user@google.com")
				assert.NotContains(t, response.Body.String(), "SubjectAccessReview")
			}
		})
	}
}

// Capture glog in a child process without redirecting the whole test suite's stderr.
func TestUnexpectedLogDenial(t *testing.T) {
	w := httptest.NewRecorder()
	writeRunLogError(w, http.StatusForbidden, fmt.Errorf("unexpected denial cause"), "forbidden")
	require.Equal(t, http.StatusForbidden, w.Code)
	require.NotContains(t, w.Body.String(), "unexpected denial cause")
}

func TestRunLogDatabaseDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, pattern, cause string
		count                int
	}{
		{"unexpected", "^TestUnexpectedLogDenial$", "unexpected denial cause", 1},
		{"standalone", "^TestRunLogArchiveContextDatabaseFailure$/^multiUser=false$", "database is closed", 2},
		{"multi_user", "^TestRunLogArchiveContextDatabaseFailure$/^multiUser=true$", "database is closed", 1},
		{"review_timeout", "^TestRunLogAuthorizationOutage$/^timeout$", "context deadline exceeded", 1},
		{"missing_run", "^TestRunLogAuthorizationOutage$/^timeout$", "Run log denied: NotFound", 1},
		{"pod_ownership", "^TestReadRunLog_PodNotFromRun$", "Run log denied: PermissionDenied", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run="+tc.pattern, "-logtostderr")
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
			count := 0
			for _, line := range strings.Split(string(output), "\n") {
				denied := strings.Contains(line, "Run log denied:")
				if denied {
					require.True(t, strings.HasPrefix(line, "I"), line)
					for _, private := range []string{"user@google.com", "missing-run", "victim-pod", "ns1"} {
						require.NotContains(t, line, private)
					}
				}
				if (denied || strings.Contains(line, "Failed to read run log. Error:")) && strings.Contains(line, tc.cause) {
					count++
				}
			}
			require.Equal(t, tc.count, count, "%s", output)
		})
	}
}
