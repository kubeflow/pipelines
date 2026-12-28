// Copyright 2018 The Kubeflow Authors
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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/template"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	fakeVersionUUID = "123e4567-e89b-12d3-a456-526655440000"
	fakeVersionName = "a_fake_version_name"
	fakeDescription = "a_fake_description"
)

func requireUploadError(t *testing.T, response *httptest.ResponseRecorder) apiError {
	t.Helper()
	var body apiError
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.NotEmpty(t, body.ErrorMessage)
	assert.Equal(t, body.ErrorMessage, body.ErrorDetails)
	return body
}

func TestUploadPipelineAuthorization(t *testing.T) {
	for _, apiVersion := range []string{"v2"} {
		for _, versionUpload := range []bool{false, true} {
			for _, tc := range []struct {
				name      string
				namespace string
				multiUser bool
				allowed   bool
			}{
				{name: "shared allowed", multiUser: true, allowed: true},
				{name: "shared denied", multiUser: true},
				{name: "sentinel shared allowed", namespace: model.NoNamespace, multiUser: true, allowed: true},
				{name: "sentinel shared denied", namespace: model.NoNamespace, multiUser: true},
				{name: "namespaced allowed", namespace: "tenant-ns", multiUser: true, allowed: true},
				{name: "namespaced denied", namespace: "tenant-ns", multiUser: true},
				{name: "single user shared"},
				{name: "single user namespaced", namespace: "tenant-ns"},
			} {
				t.Run(fmt.Sprintf("%s/version=%t/%s", apiVersion, versionUpload, tc.name), func(t *testing.T) {
					for _, key := range []string{common.MultiUserMode, common.RequireNamespaceForPipelines, common.KubeflowUserIDHeader, common.PodNamespace} {
						previous := viper.Get(key)
						t.Cleanup(func() { viper.Set(key, previous) })
					}
					viper.Set(common.PodNamespace, "kfp-system-test")
					viper.Set(common.MultiUserMode, false)
					viper.Set(common.KubeflowUserIDHeader, "kubeflow-userid")
					viper.Set(common.RequireNamespaceForPipelines, false)
					clients, server := setupClientManagerAndServer()
					t.Cleanup(func() { clients.Close() })
					if versionUpload {
						_, err := server.resourceManager.CreatePipeline(&model.Pipeline{
							Name: "existing-pipeline", Namespace: tc.namespace,
						})
						require.NoError(t, err)
					}
					review := &recordingSubjectAccessReviewClient{allowed: tc.allowed}
					clients.SubjectAccessReviewClientFake = review
					server = updateClientManager(clients, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))
					viper.Set(common.MultiUserMode, tc.multiUser)
					buffer, writer := setupWriter("")
					setWriterWithBuffer("uploadfile", "hello-world.yaml", v2SpecHelloWorld, writer)
					endpoint := "/apis/" + apiVersion + "/pipelines/upload?name=test-pipeline&namespace=" + tc.namespace
					handler := server.UploadPipeline
					if versionUpload {
						endpoint = "/apis/" + apiVersion + "/pipelines/upload_version?name=test-version&pipelineid=" + DefaultFakeUUID
						handler = server.UploadPipelineVersion
					}
					body := bytes.NewReader(buffer.Bytes())
					request := httptest.NewRequest(http.MethodPost, endpoint, body)
					request.Header.Set("Expect", "100-continue")
					request.Header.Set("Content-Type", writer.FormDataContentType())
					request.Header.Set("kubeflow-userid", common.GetKubeflowUserIDPrefix()+"tenant@example.com")
					response := httptest.NewRecorder()
					handler(response, request)
					if tc.multiUser && !tc.allowed {
						assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
						// Denials must not trigger a 100 Continue or parse the form.
						assert.Nil(t, request.MultipartForm)
						assert.Equal(t, buffer.Len(), body.Len())
						responseError := requireUploadError(t, response)
						assert.Contains(t, responseError.ErrorMessage, "permission to create pipelines.pipelines.kubeflow.org")
						switch {
						case versionUpload:
							assert.Contains(t, responseError.ErrorMessage, "parent pipeline's namespace")
							assert.NotContains(t, responseError.ErrorMessage, "tenant-ns")
							assert.NotContains(t, responseError.ErrorMessage, "kfp-system-test")
						case tc.namespace == "" || tc.namespace == model.NoNamespace:
							assert.Contains(t, responseError.ErrorMessage, `namespace "kfp-system-test"`)
							assert.Contains(t, responseError.ErrorMessage, "specify your user namespace")
						default:
							assert.Contains(t, responseError.ErrorMessage, `namespace "tenant-ns"`)
							assert.Contains(t, responseError.ErrorMessage, "For a new pipeline, check the upload namespace")
							assert.Contains(t, responseError.ErrorMessage, "Ask your administrator for permission in the applicable namespace")
							assert.NotContains(t, responseError.ErrorMessage, "Check the upload namespace or")
						}
						if !versionUpload {
							assert.Contains(t, responseError.ErrorMessage, "version uploads inherit their parent pipeline's namespace")
						}
						assert.NotContains(t, response.Body.String(), "tenant@example.com")
						assert.NotContains(t, response.Body.String(), "ResourceAttributes")
					} else {
						require.Equal(t, http.StatusOK, response.Code, response.Body.String())
						pipelineID := fakeVersionUUID
						if versionUpload {
							pipelineID = DefaultFakeUUID
						}
						pipeline, err := clients.PipelineStore().GetPipeline(pipelineID)
						require.NoError(t, err)
						expectedStoredNamespace := tc.namespace
						if !tc.multiUser && !versionUpload {
							expectedStoredNamespace = ""
						}
						assert.Equal(t, expectedStoredNamespace, pipeline.Namespace)
					}
					if !tc.multiUser {
						assert.Empty(t, review.requests)
						return
					}
					expectedNamespace := tc.namespace
					if expectedNamespace == "" || expectedNamespace == model.NoNamespace {
						expectedNamespace = "kfp-system-test"
					}
					require.Len(t, review.requests, 1)
					var expectedName string
					if versionUpload {
						expectedName = "existing-pipeline"
					}
					assert.Equal(t, authorizationv1.ResourceAttributes{
						Name:      expectedName,
						Namespace: expectedNamespace, Verb: common.RbacResourceVerbCreate,
						Group: common.RbacPipelinesGroup, Version: common.RbacPipelinesVersion,
						Resource: common.RbacResourceTypePipelines,
					}, review.requests[0])
				})
			}
		}
	}
}

type uploadTestRoute struct {
	path    string
	handler http.HandlerFunc
}

func multiUserUploadRoutes(t *testing.T, review client.SubjectAccessReviewInterface) []uploadTestRoute {
	t.Helper()
	for _, key := range []string{common.MultiUserMode, common.KubeflowUserIDHeader, common.PodNamespace} {
		previous := viper.Get(key)
		t.Cleanup(func() { viper.Set(key, previous) })
	}
	viper.Set(common.PodNamespace, "kfp-system-test")
	viper.Set(common.MultiUserMode, false)
	viper.Set(common.KubeflowUserIDHeader, "kubeflow-userid")
	clients, server := setupClientManagerAndServer()
	t.Cleanup(func() { clients.Close() })
	_, err := server.resourceManager.CreatePipeline(&model.Pipeline{Name: "parent", Namespace: "team"})
	require.NoError(t, err)
	clients.SubjectAccessReviewClientFake = review
	server = updateClientManager(clients, util.NewUUIDGenerator())
	viper.Set(common.MultiUserMode, true)
	return []uploadTestRoute{
		{"/apis/v2/pipelines/upload?namespace=team", server.UploadPipeline},
		{"/apis/v2/pipelines/upload_version?pipelineid=" + DefaultFakeUUID, server.UploadPipelineVersion},
	}
}

func TestPipelineUploadAuthorizationOutage(t *testing.T) {
	buffer, writer := setupWriter("")
	setWriterWithBuffer(FormFileKey, "pipeline.yaml", v2SpecHelloWorld, writer)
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
			for _, route := range multiUserUploadRoutes(t, tc.review) {
				t.Run(route.path, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodPost, route.path, bytes.NewReader(buffer.Bytes()))
					req.Header.Set("Content-Type", writer.FormDataContentType())
					req.Header.Set("kubeflow-userid", common.GetKubeflowUserIDPrefix()+"tenant@example.com")
					w := httptest.NewRecorder()
					route.handler(w, req)
					assert.Equal(t, tc.status, w.Code)
					assert.Contains(t, requireUploadError(t, w).ErrorMessage, "Retry later")
					assert.NotContains(t, w.Body.String(), "tenant@example.com")
					assert.NotContains(t, w.Body.String(), "SubjectAccessReview")
					assert.Nil(t, req.MultipartForm)
				})
			}
		})
	}
}

type uploadDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *uploadDeadlineRecorder) SetReadDeadline(d time.Time) error {
	w.deadlines = append(w.deadlines, d)
	return nil
}

// Simulate a deadline expiring on the first read, without sleeping.
type timedOutUploadBody struct {
	t      *testing.T
	writer *uploadDeadlineRecorder
}

func (b timedOutUploadBody) Read([]byte) (int, error) {
	require.Len(b.t, b.writer.deadlines, 1)
	require.False(b.t, b.writer.deadlines[0].IsZero())
	return 0, os.ErrDeadlineExceeded
}

func TestRejectedUploadReadDeadline(t *testing.T) {
	for _, route := range multiUserUploadRoutes(t, &recordingSubjectAccessReviewClient{allowed: false}) {
		t.Run(route.path, func(t *testing.T) {
			w := &uploadDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			req := httptest.NewRequest(http.MethodPost, route.path, timedOutUploadBody{t, w})
			req.ContentLength = 512
			req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
			req.Header.Set("kubeflow-userid", common.GetKubeflowUserIDPrefix()+"tenant@example.com")
			start := time.Now()
			route.handler(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
			require.Contains(t, w.Body.String(), "permission to create")
			require.Nil(t, req.MultipartForm)
			require.Len(t, w.deadlines, 1)
			assert.True(t, w.deadlines[0].After(start))
			assert.WithinDuration(t, time.Now(), w.deadlines[0], 5*time.Second)
			assert.Equal(t, "close", w.Header().Get("Connection"))
		})
	}
}

func TestRejectedUploadHTTPBody(t *testing.T) {
	buffer, writer := setupWriter("")
	setWriterWithBuffer(FormFileKey, "pipeline.yaml", v2SpecHelloWorld, writer)
	for _, route := range multiUserUploadRoutes(t, &recordingSubjectAccessReviewClient{allowed: false}) {
		form := writer.FormDataContentType()
		length := int64(buffer.Len())
		for _, tc := range []struct {
			name        string
			major       int
			length      int64
			contentType string
			remaining   int
			unsupported bool
		}{
			{"no deadline support", 1, length, form, buffer.Len(), true},
			{"HTTP1 fixed length", 1, length, form, 0, false},
			{"HTTP1 stream", 1, -1, form, buffer.Len(), false},
			{"HTTP2", 2, length, form, buffer.Len(), false},
			{"not a form", 1, length, "text/plain", buffer.Len(), false},
			{"missing boundary", 1, length, "multipart/form-data", buffer.Len(), false},
		} {
			t.Run(route.path+"/"+tc.name, func(t *testing.T) {
				body := bytes.NewReader(buffer.Bytes())
				req := httptest.NewRequest(http.MethodPost, route.path, body)
				req.ProtoMajor, req.ContentLength = tc.major, tc.length
				req.Header.Set("Content-Type", tc.contentType)
				req.Header.Set("kubeflow-userid", common.GetKubeflowUserIDPrefix()+"tenant@example.com")
				w := httptest.NewRecorder()
				if tc.unsupported {
					route.handler(w, req)
					assert.Equal(t, "close", w.Header().Get("Connection"))
				} else {
					rec := &uploadDeadlineRecorder{ResponseRecorder: w}
					route.handler(rec, req)
					if tc.remaining == 0 {
						require.Len(t, rec.deadlines, 2)
						assert.False(t, rec.deadlines[0].IsZero())
						assert.True(t, rec.deadlines[1].IsZero())
					} else {
						assert.Empty(t, rec.deadlines)
					}
				}
				require.Equal(t, http.StatusForbidden, w.Code)
				require.Contains(t, w.Body.String(), "permission to create")
				require.Nil(t, req.MultipartForm)
				require.Equal(t, tc.remaining, body.Len())
			})
		}
	}
}

// TODO: move other upload pipeline tests into this table driven test
func TestUploadPipeline(t *testing.T) {
	tt := []struct {
		name string
		spec []byte
	}{{
		name: "upload IR pipeline JSON",
		spec: []byte(testIRPipeline),
	}, {
		name: "upload IR pipeline YAML",
		spec: []byte(v2SpecHelloWorld),
	}}
	for _, test := range tt {
		t.Run(test.name, func(t *testing.T) {
			clientManager, server := setupClientManagerAndServer()
			bytesBuffer, writer := setupWriter("")
			setWriterWithBuffer("uploadfile", "hello-world.yaml", string(test.spec), writer)
			response := uploadPipeline("/apis/v2/pipelines/upload",
				bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)

			if response.Code != 200 {
				t.Fatalf("Upload response is not 200, message: %s", response.Body.String())
			}

			parsedResponse := struct {
				ID         string `json:"id"`
				PipelineID string `json:"pipeline_id"`
				CreatedAt  string `json:"created_at"`
			}{}
			json.Unmarshal(response.Body.Bytes(), &parsedResponse)

			// Verify time format is RFC3339.
			assert.Equal(t, "1970-01-01T00:00:01Z", parsedResponse.CreatedAt)

			// The response uses pipeline_id, not the obsolete id field.
			assert.Equal(t, "", parsedResponse.ID)
			assert.Equal(t, "123e4567-e89b-12d3-a456-426655440000", parsedResponse.PipelineID)

			opts, err := list.NewOptions(&model.Pipeline{}, 2, "", nil)
			assert.Nil(t, err)

			// Verify metadata in db
			pkgsExpect := []*model.Pipeline{
				{
					UUID:           DefaultFakeUUID,
					CreatedAtInSec: 1,
					Name:           "hello-world.yaml",
					DisplayName:    "hello-world.yaml",
					Status:         model.PipelineReady,
					Namespace:      "",
				},
			}
			pkgsExpect2 := []*model.PipelineVersion{
				{
					UUID:           DefaultFakeUUID,
					CreatedAtInSec: 2,
					Name:           "hello-world.yaml",
					DisplayName:    "hello-world.yaml",
					Parameters:     "[]",
					Status:         model.PipelineVersionReady,
					PipelineId:     DefaultFakeUUID,
				},
			}

			pkg, totalSize, str, err := clientManager.PipelineStore().ListPipelines(&model.FilterContext{}, opts, nil)
			assert.Nil(t, err)
			assert.Equal(t, str, "")
			assert.Equal(t, 1, totalSize)
			assert.Equal(t, pkgsExpect, pkg)

			opts2, _ := list.NewOptions(&model.PipelineVersion{}, 2, "", nil)
			pkg2, totalSize, str, err := clientManager.PipelineStore().ListPipelineVersions(DefaultFakeUUID, opts2, nil)
			assert.Nil(t, err)
			assert.Equal(t, str, "")
			assert.Equal(t, 1, totalSize)
			pkgsExpect2[0].PipelineSpec = pkg2[0].PipelineSpec
			assert.Equal(t, pkgsExpect2, pkg2)

			// Upload a new version under this pipeline

			// Set the fake uuid generator with a new uuid to avoid generate a same uuid as above.
			server = updateClientManager(clientManager, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))
			response = uploadPipeline("/apis/v2/pipelines/upload_version?name="+fakeVersionName+"&pipelineid="+DefaultFakeUUID+"&description="+fakeDescription,
				bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipelineVersion)
			assert.Equal(t, 200, response.Code)
			assert.Contains(t, response.Body.String(), `"created_at":"1970-01-01T00:00:03Z"`)

			opts, err = list.NewOptions(&model.PipelineVersion{}, 2, "", nil)
			assert.Nil(t, err)

			// Verify metadata in db
			versionsExpect := []*model.PipelineVersion{
				{
					UUID:           DefaultFakeUUID,
					CreatedAtInSec: 2,
					Name:           "hello-world.yaml",
					DisplayName:    "hello-world.yaml",
					Parameters:     "[]",
					Status:         model.PipelineVersionReady,
					PipelineId:     DefaultFakeUUID,
					PipelineSpec:   model.LargeText(test.spec),
				},
				{
					UUID:           fakeVersionUUID,
					CreatedAtInSec: 3,
					Name:           fakeVersionName,
					DisplayName:    fakeVersionName,
					Description:    fakeDescription,
					Parameters:     "[]",
					Status:         model.PipelineVersionReady,
					PipelineId:     DefaultFakeUUID,
					PipelineSpec:   model.LargeText(test.spec),
				},
			}
			// Expect 2 versions, one is created by default when creating pipeline and the other is what we manually created
			versions, totalSize, str, err := clientManager.PipelineStore().ListPipelineVersions(DefaultFakeUUID, opts, nil)
			assert.Nil(t, err)
			assert.Equal(t, str, "")
			assert.Equal(t, 2, totalSize)
			versionsExpect[0].PipelineSpec = versions[0].PipelineSpec
			versionsExpect[1].PipelineSpec = versions[1].PipelineSpec
			assert.Equal(t, versionsExpect, versions)
		})
	}
}

func TestUploadPipelineV2_NameValidation(t *testing.T) {
	v2Template, _ := template.New([]byte(v2SpecHelloWorld), template.TemplateOptions{CacheDisabled: true})
	v2spec := string(v2Template.Bytes())

	v2Template, _ = template.New([]byte(v2SpecHelloWorldDash), template.TemplateOptions{CacheDisabled: true})
	v2specDash := string(v2Template.Bytes())

	v2Template, _ = template.New([]byte(v2SpecHelloWorldCapitalized), template.TemplateOptions{CacheDisabled: true})
	invalidV2specCapitalized := string(v2Template.Bytes())

	v2Template, _ = template.New([]byte(v2SpecHelloWorldDot), template.TemplateOptions{CacheDisabled: true})
	invalidV2specDot := string(v2Template.Bytes())

	v2Template, _ = template.New([]byte(v2SpecHelloWorldLong), template.TemplateOptions{CacheDisabled: true})
	invalidV2specLong := string(v2Template.Bytes())

	tt := []struct {
		name    string
		spec    []byte
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid - original",
			spec:    []byte(v2spec),
			wantErr: false,
			errMsg:  "",
		},
		{
			name:    "valid - dash",
			spec:    []byte(v2specDash),
			wantErr: false,
			errMsg:  "",
		},
		{
			name:    "invalid - capitalized",
			spec:    []byte(invalidV2specCapitalized),
			wantErr: true,
			errMsg:  "pipeline's name must contain only lowercase",
		},
		{
			name:    "invalid - dot",
			spec:    []byte(invalidV2specDot),
			wantErr: true,
			errMsg:  "pipeline's name must contain only lowercase",
		},
		{
			name:    "invalid - too long",
			spec:    []byte(invalidV2specLong),
			wantErr: true,
			errMsg:  "pipeline's name must contain no more than 128 characters",
		},
	}
	for _, test := range tt {
		t.Run(test.name, func(t *testing.T) {
			_, server := setupClientManagerAndServer()
			bytesBuffer, writer := setupWriter("")
			setWriterWithBuffer("uploadfile", "hello-world.yaml", string(test.spec), writer)
			response := uploadPipeline("/apis/v2/pipelines/upload",
				bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)

			if test.wantErr {
				assert.NotEqual(t, 200, response.Code)
				assert.Contains(t, response.Body.String(), test.errMsg)
			} else {
				assert.Equal(t, 200, response.Code)

				parsedResponse := struct {
					ID         string `json:"id"`
					PipelineID string `json:"pipeline_id"`
					CreatedAt  string `json:"created_at"`
				}{}
				json.Unmarshal(response.Body.Bytes(), &parsedResponse)

				// Verify time format is RFC3339.
				assert.Equal(t, "1970-01-01T00:00:01Z", parsedResponse.CreatedAt)

				// The response uses pipeline_id, not the obsolete id field.
				assert.Equal(t, "", parsedResponse.ID)
				assert.Equal(t, "123e4567-e89b-12d3-a456-426655440000", parsedResponse.PipelineID)
			}
		})
	}
}

func TestUploadPipeline_NameAndNamespaceTooLong(t *testing.T) {
	type testCase struct {
		name       string
		query      string
		wantStatus int
		wantErrMsg string
	}

	cases := []testCase{
		{
			name:       "name too long",
			query:      "?name=" + url.PathEscape(strings.Repeat("a", 129)),
			wantStatus: http.StatusBadRequest,
			wantErrMsg: "Pipeline.Name length cannot exceed 128",
		},
		{
			name:       "namespace too long",
			query:      "?namespace=" + url.PathEscape(strings.Repeat("n", 64)),
			wantStatus: http.StatusBadRequest,
			wantErrMsg: "Pipeline.Namespace length cannot exceed 63",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, server := setupClientManagerAndServer()
			bytesBuffer, writer := setupWriter("")
			setWriterWithBuffer("uploadfile", "hello.yaml",
				testIRPipeline, writer)
			endpoint := "/apis/v2/pipelines/upload" + tc.query
			resp := uploadPipeline(endpoint,
				bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
			assert.Equal(t, tc.wantStatus, resp.Code)
			assert.Contains(t, resp.Body.String(), tc.wantErrMsg)
		})
	}
}

func TestUploadPipeline_Tarball(t *testing.T) {
	clientManager, server := setupClientManagerAndServer()
	bytesBuffer, writer := setupWriter("")
	setWriterFromFile("uploadfile", "arguments.tar.gz", "test/arguments_tarball/arguments.tar.gz", writer)
	response := uploadPipeline("/apis/v2/pipelines/upload",
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)

	// Verify time format is RFC3339
	assert.Contains(t, response.Body.String(), `"created_at":"1970-01-01T00:00:01Z"`)

	opts, err := list.NewOptions(&model.Pipeline{}, 2, "", nil)
	assert.Nil(t, err)
	// Verify metadata in db
	pkgsExpect := []*model.Pipeline{
		{
			UUID:           DefaultFakeUUID,
			CreatedAtInSec: 1,
			Name:           "arguments.tar.gz",
			DisplayName:    "arguments.tar.gz",
			Status:         model.PipelineReady,
			Namespace:      "",
		},
	}
	pkg, totalSize, str, err := clientManager.PipelineStore().ListPipelines(&model.FilterContext{}, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, str, "")
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, pkgsExpect, pkg)

	pkgsExpect2 := []*model.PipelineVersion{
		{
			UUID:           DefaultFakeUUID,
			CreatedAtInSec: 2,
			Name:           "arguments.tar.gz",
			DisplayName:    "arguments.tar.gz",
			Parameters:     "[]",
			Status:         model.PipelineVersionReady,
			PipelineId:     DefaultFakeUUID,
			PipelineSpec:   canonicalUploadedIR(t),
		},
	}
	opts2, _ := list.NewOptions(&model.PipelineVersion{}, 2, "", nil)
	pkg2, totalSize, str, err := clientManager.PipelineStore().ListPipelineVersions(DefaultFakeUUID, opts2, nil)
	assert.Nil(t, err)
	assert.Equal(t, str, "")
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, pkgsExpect2, pkg2)

	// Upload a new version under this pipeline

	// Set the fake uuid generator with a new uuid to avoid generate a same uuid as above.
	server = updateClientManager(clientManager, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))
	bytesBuffer, writer = setupWriter("")
	setWriterFromFile("uploadfile", "arguments-version.tar.gz", "test/arguments_tarball/arguments-version.tar.gz", writer)
	response = uploadPipeline("/apis/v2/pipelines/upload_version?pipelineid="+DefaultFakeUUID,
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipelineVersion)
	assert.Equal(t, 200, response.Code)
	assert.Contains(t, response.Body.String(), `"created_at":"1970-01-01T00:00:03Z"`)

	opts, err = list.NewOptions(&model.PipelineVersion{}, 2, "", nil)
	assert.Nil(t, err)
	// Verify metadata in db
	versionsExpect := []*model.PipelineVersion{
		{
			UUID:           DefaultFakeUUID,
			CreatedAtInSec: 2,
			Name:           "arguments.tar.gz",
			DisplayName:    "arguments.tar.gz",
			Parameters:     "[]",
			Status:         model.PipelineVersionReady,
			PipelineId:     DefaultFakeUUID,
			PipelineSpec:   canonicalUploadedIR(t),
		},
		{
			UUID:           fakeVersionUUID,
			CreatedAtInSec: 3,
			Name:           "arguments-version.tar.gz",
			DisplayName:    "arguments-version.tar.gz",
			Parameters:     "[]",
			Status:         model.PipelineVersionReady,
			PipelineId:     DefaultFakeUUID,
			PipelineSpec:   canonicalUploadedIR(t),
		},
	}
	// Expect 2 versions, one is created by default when creating pipeline and the other is what we manually created
	versions, totalSize, str, err := clientManager.PipelineStore().ListPipelineVersions(DefaultFakeUUID, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, str, "")
	assert.Equal(t, 2, totalSize)
	assert.Equal(t, versionsExpect, versions)
}

func TestUploadPipeline_CodeSourceUrl(t *testing.T) {
	clientManager, server := setupClientManagerAndServer()
	bytesBuffer, writer := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello-world.yaml", testIRPipeline, writer)
	response := uploadPipeline(
		fmt.Sprintf("/apis/v2/pipelines/upload?name=%s&code_source_url=%s",
			url.PathEscape("my-pipeline"), url.PathEscape("https://github.com/example/repo")),
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)

	// Verify the pipeline version stored in DB has CodeSourceUrl set
	opts, _ := list.NewOptions(&model.PipelineVersion{}, 2, "", nil)
	versions, totalSize, _, err := clientManager.PipelineStore().ListPipelineVersions(DefaultFakeUUID, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, "https://github.com/example/repo", versions[0].CodeSourceUrl)
}

func TestUploadPipelineVersion_CodeSourceUrl(t *testing.T) {
	clientManager, server := setupClientManagerAndServer()
	// First create a pipeline
	bytesBuffer, writer := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello-world.yaml", testIRPipeline, writer)
	response := uploadPipeline("/apis/v2/pipelines/upload",
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)

	// Upload a version with code_source_url
	server = updateClientManager(clientManager, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))
	bytesBuffer, writer = setupWriter("")
	setWriterWithBuffer("uploadfile", "hello-world.yaml", testIRPipeline, writer)
	response = uploadPipeline(
		fmt.Sprintf("/apis/v2/pipelines/upload_version?name=%s&pipelineid=%s&code_source_url=%s",
			url.PathEscape(fakeVersionName), DefaultFakeUUID, url.PathEscape("https://github.com/example/repo")),
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipelineVersion)
	assert.Equal(t, 200, response.Code)

	// Verify the pipeline version stored in DB has CodeSourceUrl set
	pipelineVersion, err := clientManager.PipelineStore().GetPipelineVersion(fakeVersionUUID)
	assert.Nil(t, err)
	assert.Equal(t, "https://github.com/example/repo", pipelineVersion.CodeSourceUrl)
}

func TestUploadPipeline_GetFormFileError(t *testing.T) {
	_, server := setupClientManagerAndServer()
	bytesBuffer, writer := setupWriter("I am invalid file")
	writer.CreateFormFile("uploadfile", "hello-world.yaml")
	writer.Close()
	response := uploadPipeline("/apis/v2/pipelines/upload",
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 400, response.Code)
	assert.Contains(t, requireUploadError(t, response).ErrorMessage, "Failed to read pipeline")
}

func TestUploadPipeline_SpecifyFileName(t *testing.T) {
	clientManager, server := setupClientManagerAndServer()
	bytesBuffer, writer := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello-world.yaml", testIRPipeline, writer)
	response := uploadPipeline(fmt.Sprintf("/apis/v2/pipelines/upload?name=%s", url.PathEscape("foo-bar")),
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)

	opts, err := list.NewOptions(&model.Pipeline{}, 2, "", nil)
	assert.Nil(t, err)
	// Verify metadata in db
	pkgsExpect := []*model.Pipeline{
		{
			UUID:           DefaultFakeUUID,
			CreatedAtInSec: 1,
			Name:           "foo-bar",
			DisplayName:    "foo-bar",
			Status:         model.PipelineReady,
			Namespace:      "",
		},
	}
	pkg, totalSize, str, err := clientManager.PipelineStore().ListPipelines(&model.FilterContext{}, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, str, "")
	assert.Equal(t, pkgsExpect, pkg)

	opts2, err := list.NewOptions(&model.PipelineVersion{}, 2, "", nil)
	assert.Nil(t, err)
	pkgsExpect2 := []*model.PipelineVersion{
		{
			UUID:           DefaultFakeUUID,
			CreatedAtInSec: 2,
			Name:           "foo-bar",
			DisplayName:    "foo-bar",
			Parameters:     "[]",
			Status:         model.PipelineVersionReady,
			PipelineId:     DefaultFakeUUID,
			PipelineSpec:   canonicalTestIR(t),
		},
	}
	pkg2, totalSize, str, err := clientManager.PipelineStore().ListPipelineVersions(DefaultFakeUUID, opts2, nil)
	assert.Nil(t, err)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, str, "")
	assert.Equal(t, pkgsExpect2, pkg2)
}

func TestUploadPipeline_SpecifyFileDescription(t *testing.T) {
	clientManager, server := setupClientManagerAndServer()
	bytesBuffer, writer := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello-world.yaml", testIRPipeline, writer)
	response := uploadPipeline(fmt.Sprintf("/apis/v2/pipelines/upload?name=%s&description=%s", url.PathEscape("foo-bar"),
		url.PathEscape("description of foo bar")),
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)

	opts, err := list.NewOptions(&model.Pipeline{}, 2, "", nil)
	assert.Nil(t, err)

	// Verify metadata in db
	pkgsExpect := []*model.Pipeline{
		{
			UUID:           DefaultFakeUUID,
			CreatedAtInSec: 1,
			Name:           "foo-bar",
			DisplayName:    "foo-bar",
			Status:         model.PipelineReady,
			Description:    "description of foo bar",
			Namespace:      "",
		},
	}
	pkg, totalSize, str, err := clientManager.PipelineStore().ListPipelines(&model.FilterContext{}, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, str, "")
	assert.Equal(t, pkgsExpect, pkg)

	opts2, err := list.NewOptions(&model.PipelineVersion{}, 2, "", nil)
	assert.Nil(t, err)
	pkgsExpect2 := []*model.PipelineVersion{
		{
			UUID:           DefaultFakeUUID,
			Description:    "description of foo bar",
			CreatedAtInSec: 2,
			Name:           "foo-bar",
			DisplayName:    "foo-bar",
			Parameters:     "[]",
			Status:         model.PipelineVersionReady,
			PipelineId:     DefaultFakeUUID,
			PipelineSpec:   canonicalTestIR(t),
		},
	}
	pkg2, totalSize, str, err := clientManager.PipelineStore().ListPipelineVersions(DefaultFakeUUID, opts2, nil)
	assert.Nil(t, err)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, str, "")
	assert.Equal(t, pkgsExpect2, pkg2)
}

func TestUploadPipelineVersion_GetFromFileError(t *testing.T) {
	clientManager, server := setupClientManagerAndServer()
	bytesBuffer, writer := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello-world.yaml", testIRPipeline, writer)
	response := uploadPipeline("/apis/v2/pipelines/upload",
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)
	// Upload a new version under this pipeline

	// Set the fake uuid generator with a new uuid to avoid generate a same uuid as above.
	server = updateClientManager(clientManager, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))
	bytesBuffer, writer = setupWriter("I am invalid file")
	writer.CreateFormFile("uploadfile", "hello-world.yaml")
	writer.Close()
	response = uploadPipeline("/apis/v2/pipelines/upload_version?name="+fakeVersionName+"&pipelineid="+DefaultFakeUUID,
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipelineVersion)
	assert.Equal(t, 400, response.Code)
	assert.Contains(t, requireUploadError(t, response).ErrorMessage, "Failed to create a pipeline version")
}

func TestUploadPipelineVersion_NameTooLong(t *testing.T) {
	_, server := setupClientManagerAndServer()
	// a valid workflow body
	bytesBuffer, writer := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello.yaml", testIRPipeline, writer)
	response := uploadPipeline("/apis/v2/pipelines/upload",
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)

	// a name too long（>127）
	longName := strings.Repeat("a", 128)
	endpoint := fmt.Sprintf("/apis/v2/pipelines/upload_version?name=%s&pipelineid=%s",
		url.PathEscape(longName), DefaultFakeUUID)

	resp := uploadPipeline(endpoint,
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipelineVersion)

	assert.Equal(t, http.StatusBadRequest, resp.Code)
	assert.Contains(t, resp.Body.String(), "PipelineVersion.Name length cannot exceed")
}

func TestUploadPipelineVersion_InvalidName(t *testing.T) {
	clientManager, server := setupClientManagerAndServer()
	// First create a valid pipeline
	bytesBuffer, writer := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello.yaml", testIRPipeline, writer)
	response := uploadPipeline("/apis/v2/pipelines/upload",
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)

	// Set a new UUID to avoid collision with the default version
	server = updateClientManager(clientManager, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))

	// Upload a version with a v2 spec that has an invalid pipeline name (uppercase)
	v2Template, _ := template.New([]byte(v2SpecHelloWorldCapitalized), template.TemplateOptions{CacheDisabled: true})
	invalidSpec := string(v2Template.Bytes())

	bytesBuffer2, writer2 := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello.yaml", invalidSpec, writer2)
	endpoint := fmt.Sprintf("/apis/v2/pipelines/upload_version?pipelineid=%s",
		DefaultFakeUUID)
	resp := uploadPipeline(endpoint,
		bytes.NewReader(bytesBuffer2.Bytes()), writer2, server.UploadPipelineVersion)

	assert.Equal(t, http.StatusBadRequest, resp.Code)
	assert.Contains(t, resp.Body.String(), "pipeline's name must contain only lowercase")
}

func TestUploadPipelineVersion_SameSpecBecomesLatest(t *testing.T) {
	clientManager, server := setupClientManagerAndServer()
	bytesBuffer, writer := setupWriter("")
	setWriterFromFile("uploadfile", "arguments.tar.gz", "test/arguments_tarball/arguments.tar.gz", writer)
	response := uploadPipeline("/apis/v2/pipelines/upload",
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)

	pipelineVersion, err := clientManager.PipelineStore().GetPipelineVersion(DefaultFakeUUID)
	assert.Nil(t, err)
	assert.Equal(t, pipelineVersion.PipelineId, DefaultFakeUUID)

	// Every successful version upload becomes the latest version.

	// Set the fake uuid generator with a new uuid to avoid generate a same uuid as above.
	server = updateClientManager(clientManager, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))
	bytesBuffer, writer = setupWriter("")
	setWriterFromFile("uploadfile", "arguments-version.tar.gz", "test/arguments_tarball/arguments.tar.gz", writer)
	response = uploadPipeline("/apis/v2/pipelines/upload_version?pipelineid="+DefaultFakeUUID,
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipelineVersion)
	assert.Equal(t, 200, response.Code)

	_, err = clientManager.PipelineStore().GetPipeline(DefaultFakeUUID)
	assert.Nil(t, err)
	latestVersion, err := clientManager.PipelineStore().GetDefaultPipelineVersion(DefaultFakeUUID)
	require.NoError(t, err)
	assert.Equal(t, fakeVersionUUID, latestVersion.UUID)
	assert.Equal(t, pipelineVersion.PipelineSpec, latestVersion.PipelineSpec)
}

func TestUploadPipelineVersion_ChangedSpecBecomesLatest(t *testing.T) {
	clientManager, server := setupClientManagerAndServer()
	bytesBuffer, writer := setupWriter("")
	setWriterFromFile("uploadfile", "arguments.tar.gz", "test/arguments_tarball/arguments.tar.gz", writer)
	response := uploadPipeline("/apis/v2/pipelines/upload",
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipeline)
	assert.Equal(t, 200, response.Code)

	pipelineVersion, err := clientManager.PipelineStore().GetPipelineVersion(DefaultFakeUUID)
	assert.Nil(t, err)
	assert.Equal(t, pipelineVersion.PipelineId, DefaultFakeUUID)

	// Every successful version upload becomes the latest version.
	server = updateClientManager(clientManager, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))
	bytesBuffer, writer = setupWriter("")
	setWriterWithBuffer("uploadfile", "hello-world-updated.yaml", v2SpecHelloWorldDash, writer)
	response = uploadPipeline("/apis/v2/pipelines/upload_version?pipelineid="+DefaultFakeUUID,
		bytes.NewReader(bytesBuffer.Bytes()), writer, server.UploadPipelineVersion)
	assert.Equal(t, 200, response.Code)

	pipelineVersion2, err := clientManager.PipelineStore().GetDefaultPipelineVersion(DefaultFakeUUID)
	require.NoError(t, err)
	assert.Equal(t, pipelineVersion2.UUID, fakeVersionUUID)
	assert.NotEqual(t, pipelineVersion.PipelineSpec, pipelineVersion2.PipelineSpec)
}

func TestUploadPipeline_UpdatesPipelineCountMetric(t *testing.T) {
	t.Run("CollectMetrics enabled updates pipeline and version counts", func(t *testing.T) {
		clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
		defer clientManager.Close()
		resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: true})
		uploadServer := NewPipelineUploadServer(resourceManager, &PipelineUploadServerOptions{CollectMetrics: true})

		pipelinesBefore := promtestutil.ToFloat64(pipelineCount)
		versionsBefore := promtestutil.ToFloat64(pipelineVersionCount)

		// Upload a new pipeline: both pipelineCount and pipelineVersionCount should increment by 1.
		bytesBuffer, writer := setupWriter("")
		setWriterWithBuffer("uploadfile", "hello-world.yaml", v2SpecHelloWorld, writer)
		response := uploadPipeline("/apis/v2beta1/pipelines/upload",
			bytes.NewReader(bytesBuffer.Bytes()), writer, uploadServer.UploadPipeline)
		require.Equal(t, http.StatusOK, response.Code, "upload response: %s", response.Body.String())

		assert.Equal(t, pipelinesBefore+1, promtestutil.ToFloat64(pipelineCount))
		assert.Equal(t, versionsBefore+1, promtestutil.ToFloat64(pipelineVersionCount))

		// Duplicate upload fails with 409 Conflict and must not change either gauge.
		bytesBuffer, writer = setupWriter("")
		setWriterWithBuffer("uploadfile", "hello-world.yaml", v2SpecHelloWorld, writer)
		dupResponse := uploadPipeline("/apis/v2beta1/pipelines/upload",
			bytes.NewReader(bytesBuffer.Bytes()), writer, uploadServer.UploadPipeline)
		require.Equal(t, http.StatusConflict, dupResponse.Code)

		assert.Equal(t, pipelinesBefore+1, promtestutil.ToFloat64(pipelineCount))
		assert.Equal(t, versionsBefore+1, promtestutil.ToFloat64(pipelineVersionCount))

		// Uploading an additional version increments only pipelineVersionCount, not pipelineCount.
		clientManager.UpdateUUID(util.NewFakeUUIDGeneratorOrFatal("123e4567-e89b-12d3-a456-426655440001", nil))
		resourceManager = resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: true})
		uploadServer = NewPipelineUploadServer(resourceManager, &PipelineUploadServerOptions{CollectMetrics: true})
		pipelineServer := NewPipelineServer(resourceManager, &PipelineServerOptions{CollectMetrics: true})
		bytesBuffer, writer = setupWriter("")
		setWriterWithBuffer("uploadfile", "hello-world-v2.yaml", v2SpecHelloWorldDash, writer)
		verResponse := uploadPipeline("/apis/v2beta1/pipelines/upload_version?name=v2&pipelineid="+DefaultFakeUUID,
			bytes.NewReader(bytesBuffer.Bytes()), writer, uploadServer.UploadPipelineVersion)
		require.Equal(t, http.StatusOK, verResponse.Code, "upload version response: %s", verResponse.Body.String())

		assert.Equal(t, pipelinesBefore+1, promtestutil.ToFloat64(pipelineCount))
		assert.Equal(t, versionsBefore+2, promtestutil.ToFloat64(pipelineVersionCount))

		// Deleting the uploaded pipeline brings pipelineCount back to its initial value.
		_, err := pipelineServer.DeletePipeline(context.Background(), &apiv2.DeletePipelineRequest{
			PipelineId: DefaultFakeUUID,
			Cascade:    true,
		})
		require.NoError(t, err)
		assert.Equal(t, pipelinesBefore, promtestutil.ToFloat64(pipelineCount))
	})

	t.Run("CollectMetrics disabled leaves gauges unchanged", func(t *testing.T) {
		clientManager, uploadServer := setupClientManagerAndServer()
		defer clientManager.Close()

		pipelinesBefore := promtestutil.ToFloat64(pipelineCount)
		versionsBefore := promtestutil.ToFloat64(pipelineVersionCount)

		bytesBuffer, writer := setupWriter("")
		setWriterWithBuffer("uploadfile", "hello-world.yaml", v2SpecHelloWorld, writer)
		response := uploadPipeline("/apis/v2beta1/pipelines/upload",
			bytes.NewReader(bytesBuffer.Bytes()), writer, uploadServer.UploadPipeline)
		require.Equal(t, http.StatusOK, response.Code, "upload response: %s", response.Body.String())

		assert.Equal(t, pipelinesBefore, promtestutil.ToFloat64(pipelineCount))
		assert.Equal(t, versionsBefore, promtestutil.ToFloat64(pipelineVersionCount))
	})
}

func setWriterWithBuffer(fieldname string, filename string, buffer string, writer *multipart.Writer) {
	part, _ := writer.CreateFormFile(fieldname, filename)
	io.Copy(part, bytes.NewBufferString(buffer))
	writer.Close()
}

func setWriterFromFile(fieldname string, filename string, filepath string, writer *multipart.Writer) {
	part, _ := writer.CreateFormFile(fieldname, filename)
	fileReader, _ := os.Open(filepath)
	io.Copy(part, fileReader)
	writer.Close()
}

func setupWriter(text string) (*bytes.Buffer, *multipart.Writer) {
	bytesBuffer := &bytes.Buffer{}
	if text != "" {
		bytesBuffer.WriteString(text)
	}
	return bytesBuffer, multipart.NewWriter(bytesBuffer)
}

func setupClientManagerAndServer() (*resource.FakeClientManager, PipelineUploadServer) {
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	server := PipelineUploadServer{resourceManager: resourceManager, options: &PipelineUploadServerOptions{CollectMetrics: false}}
	return clientManager, server
}

func updateClientManager(clientManager *resource.FakeClientManager, uuid util.UUIDGeneratorInterface) PipelineUploadServer {
	clientManager.UpdateUUID(uuid)
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	server := PipelineUploadServer{resourceManager: resourceManager, options: &PipelineUploadServerOptions{CollectMetrics: false}}
	return server
}

func uploadPipeline(url string, body io.Reader, writer *multipart.Writer, uploadFunc func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
	req, _ := http.NewRequest("POST", url, body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(uploadFunc)
	handler.ServeHTTP(rr, req)
	return rr
}

var v2SpecHelloWorld = `components:
  comp-hello-world:
    executorLabel: exec-hello-world
    inputDefinitions:
      parameters:
        param1:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-hello-world:
      container:
        args:
        - "--param1"
        - "{{$.inputs.parameters['param1']}}"
        command:
        - sh
        - "-ec"
        - |
          program_path=$(mktemp)
          printf "%s" "$0" > "$program_path"
          python3 -u "$program_path" "$@"
        - |
          def hello_world(param1):
              print(param1)
              return param1

          import argparse
          _parser = argparse.ArgumentParser(prog='Hello world', description='')
          _parser.add_argument("--param1", dest="param1", type=str, required=True, default=argparse.SUPPRESS)
          _parsed_args = vars(_parser.parse_args())

          _outputs = hello_world(**_parsed_args)
        image: python:3.11
pipelineInfo:
  name: hello-world
root:
  dag:
    tasks:
      hello-world:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-hello-world
        inputs:
          parameters:
            param1:
              componentInputParameter: param1
        taskInfo:
          name: hello-world
  inputDefinitions:
    parameters:
      param1:
        parameterType: STRING
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

var v2SpecHelloWorldParams = `components:
  comp-hello-world:
    executorLabel: exec-hello-world
    inputDefinitions:
      parameters:
        param1:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-hello-world:
      container:
        args:
        - "--param1"
        - "{{$.inputs.parameters['param1']}}"
        command:
        - sh
        - "-ec"
        - |
          program_path=$(mktemp)
          printf "%s" "$0" > "$program_path"
          python3 -u "$program_path" "$@"
        - |
          def hello_world(param1):
              print(param1)
              return param1

          import argparse
          _parser = argparse.ArgumentParser(prog='Hello world', description='')
          _parser.add_argument("--param1", dest="param1", type=str, required=True, default=argparse.SUPPRESS)
          _parsed_args = vars(_parser.parse_args())

          _outputs = hello_world(**_parsed_args)
        image: python:3.11
pipelineInfo:
  name: hello-world
root:
  dag:
    tasks:
      hello-world:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-hello-world
        inputs:
          parameters:
            param1:
              componentInputParameter: param1
        taskInfo:
          name: hello-world
  inputDefinitions:
    parameters:
      param1:
        parameterType: STRING
      param2:
        parameterType: BOOLEAN
      param3:
        parameterType: LIST
      param4:
        parameterType: NUMBER_DOUBLE
      param5:
        parameterType: STRUCT
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

var v2SpecHelloWorldDash = `
components:
  comp-hello-world:
    executorLabel: exec-hello-world
deploymentSpec:
  executors:
    exec-hello-world:
      container:
        image: python:3.11
pipelineInfo:
  name: hello-world-
root:
  dag:
    tasks:
      hello-world:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-hello-world
        taskInfo:
          name: hello-world
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

var v2SpecHelloWorldCapitalized = `
components:
  comp-hello-world:
    executorLabel: exec-hello-world
deploymentSpec:
  executors:
    exec-hello-world:
      container:
        image: python:3.11
pipelineInfo:
  name: hEllo-world
root:
  dag:
    tasks:
      hello-world:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-hello-world
        taskInfo:
          name: hello-world
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

var v2SpecHelloWorldLong = `
components:
  comp-hello-world:
    executorLabel: exec-hello-world
deploymentSpec:
  executors:
    exec-hello-world:
      container:
        image: python:3.11
pipelineInfo:
  name: more than  128 characters more than  128 characters more than  128 characters more than  128 characters more than  128 characters
root:
  dag:
    tasks:
      hello-world:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-hello-world
        taskInfo:
          name: hello-world
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

var v2SpecHelloWorldDot = `
components:
  comp-hello-world:
    executorLabel: exec-hello-world
deploymentSpec:
  executors:
    exec-hello-world:
      container:
        image: python:3.11
pipelineInfo:
  name: hello-worl.d
root:
  dag:
    tasks:
      hello-world:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-hello-world
        taskInfo:
          name: hello-world
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

func TestPipelineUploadAuthorizationErrorDoesNotExposeInfrastructureDetails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		want   string
	}{
		{"unauthenticated", util.NewUnauthenticatedError(fmt.Errorf("private authentication detail"), "private identity"), http.StatusUnauthorized, "Authenticate the client"},
		{"unavailable", util.NewUnavailableServerError(fmt.Errorf("private infrastructure detail"), "private review endpoint"), http.StatusServiceUnavailable, "Retry later"},
		{"internal", util.NewInternalServerError(fmt.Errorf("private infrastructure detail"), "private review endpoint"), http.StatusInternalServerError, "Retry later"},
		{"unknown", fmt.Errorf("private unexpected error"), http.StatusInternalServerError, "Retry later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, err := pipelineUploadAuthorizationError(util.Wrap(tc.err, "Authorization Failure"), "tenant-ns", false)
			assert.Equal(t, tc.status, status)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "private")
			assert.NotContains(t, err.Error(), "permission to create")
		})
	}
}

type contextCheckingSubjectAccessReviewClient struct {
	seenErr error
}

func (c *contextCheckingSubjectAccessReviewClient) Create(ctx context.Context, _ *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	c.seenErr = ctx.Err()
	if c.seenErr != nil {
		return nil, c.seenErr
	}
	return &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
}

func TestCanUploadVersionedPipeline_PropagatesRequestContext(t *testing.T) {
	for _, key := range []string{common.MultiUserMode, common.KubeflowUserIDHeader} {
		previous := viper.Get(key)
		t.Cleanup(func() { viper.Set(key, previous) })
	}
	viper.Set(common.MultiUserMode, true)
	viper.Set(common.KubeflowUserIDHeader, "kubeflow-userid")

	clients, _ := setupClientManagerAndServer()
	defer clients.Close()
	reviewClient := &contextCheckingSubjectAccessReviewClient{}
	clients.SubjectAccessReviewClientFake = reviewClient
	server := updateClientManager(clients, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/apis/v2beta1/pipelines/upload?namespace=tenant-ns", nil).WithContext(ctx)
	req.Header.Set("kubeflow-userid", common.GetKubeflowUserIDPrefix()+"tenant@example.com")

	err := server.canUploadVersionedPipeline(req, &authorizationv1.ResourceAttributes{
		Namespace: "tenant-ns",
		Verb:      common.RbacResourceVerbCreate,
	})
	require.Error(t, err)
	assert.ErrorIs(t, reviewClient.seenErr, context.Canceled)
}
