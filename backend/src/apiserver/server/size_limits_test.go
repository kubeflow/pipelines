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
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/require"
)

func sizeLimitedPackage(t *testing.T, format, name string, data []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	switch format {
	case "zip":
		writer := zip.NewWriter(&buffer)
		entry, err := writer.Create(name)
		require.NoError(t, err)
		_, err = entry.Write(data)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
	case "tgz":
		compressed := gzip.NewWriter(&buffer)
		writer := tar.NewWriter(compressed)
		require.NoError(t, writer.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}))
		_, err := writer.Write(data)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		require.NoError(t, compressed.Close())
	default:
		return data
	}
	return buffer.Bytes()
}

func TestConfiguredPipelineReadLimits(t *testing.T) {
	for _, format := range []string{"yaml", "zip", "tgz"} {
		t.Run(format, func(t *testing.T) {
			payload := []byte(strings.Repeat("x", 1024))
			packed := sizeLimitedPackage(t, format, "pipeline.yaml", payload)
			for _, tc := range []struct {
				name        string
				input, spec int
				setting     string
			}{
				{"exact limits", len(packed), len(payload), ""},
				{"input exceeded", len(packed) - 1, len(payload), common.MaxPipelineUploadBytesEnv},
				{"spec exceeded", len(packed), len(payload) - 1, common.MaxPipelineSpecBytesEnv},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv(common.MaxPipelineUploadBytesEnv, strconv.Itoa(tc.input))
					t.Setenv(common.MaxPipelineSpecBytesEnv, strconv.Itoa(tc.spec))
					t.Setenv(common.MaxPipelineUpdateBodyBytesEnv, "")
					got, err := ReadPipelineFileWithConfiguredLimits("package."+format, bytes.NewReader(packed))
					if tc.setting == "" {
						require.NoError(t, err)
						require.Equal(t, payload, got)
					} else {
						var limitErr *common.SizeLimitError
						require.ErrorAs(t, err, &limitErr)
						require.Equal(t, tc.setting, limitErr.Setting)
						limit := tc.spec
						if tc.setting == common.MaxPipelineUploadBytesEnv {
							limit = tc.input
						}
						require.Equal(t, int64(limit), limitErr.Limit)
						require.Contains(t, limitErr.Error(), "exceeds maximum")
					}
				})
			}
		})
	}
}

func TestConfiguredPipelineReadAboveOriginalDefault(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), common.MaxFileLength+1)
	t.Setenv(common.MaxPipelineUploadBytesEnv, strconv.Itoa(len(payload)))
	t.Setenv(common.MaxPipelineSpecBytesEnv, strconv.Itoa(len(payload)))
	t.Setenv(common.MaxPipelineUpdateBodyBytesEnv, "")
	got, err := ReadPipelineFileWithConfiguredLimits("pipeline.yaml", bytes.NewReader(payload))
	require.NoError(t, err)
	require.Equal(t, payload, got)
}

func TestConfiguredUploadHTTPSizeErrors(t *testing.T) {
	const secret = "private-payload-marker"
	for _, version := range []bool{false, true} {
		for _, tc := range []struct {
			name, format, entry, setting string
			input, spec                  int
			status                       int
		}{
			{"input", "yaml", "pipeline.yaml", common.MaxPipelineUploadBytesEnv, 8, 1024, http.StatusRequestEntityTooLarge},
			{"raw spec", "yaml", "pipeline.yaml", common.MaxPipelineSpecBytesEnv, 4096, 8, http.StatusRequestEntityTooLarge},
			{"zip spec", "zip", "pipeline.yaml", common.MaxPipelineSpecBytesEnv, 4096, 8, http.StatusRequestEntityTooLarge},
			{"tgz spec", "tgz", "pipeline.yaml", common.MaxPipelineSpecBytesEnv, 4096, 8, http.StatusRequestEntityTooLarge},
			{"malformed archive", "zip", secret + ".txt", "", 4096, 1024, http.StatusBadRequest},
		} {
			t.Run(fmt.Sprintf("v2/version=%t/%s", version, tc.name), func(t *testing.T) {
				t.Setenv(common.MaxPipelineUploadBytesEnv, strconv.Itoa(tc.input))
				t.Setenv(common.MaxPipelineSpecBytesEnv, strconv.Itoa(tc.spec))
				t.Setenv(common.MaxPipelineUpdateBodyBytesEnv, "")
				clients, server := setupClientManagerAndServer()
				t.Cleanup(func() { clients.Close() })
				buffer, writer := setupWriter("")
				packed := sizeLimitedPackage(t, tc.format, tc.entry, []byte(secret))
				setWriterWithBuffer("uploadfile", "package."+tc.format, string(packed), writer)
				endpoint := "/apis/v2" + "/pipelines/upload?name=test"
				handler := server.UploadPipeline
				if version {
					_, err := server.resourceManager.CreatePipeline(&model.Pipeline{Name: "existing-pipeline"})
					require.NoError(t, err)
					endpoint = "/apis/v2" + "/pipelines/upload_version?pipelineid=" + DefaultFakeUUID
					handler = server.UploadPipelineVersion
				}
				response := uploadPipeline(endpoint, bytes.NewReader(buffer.Bytes()), writer, handler)
				require.Equal(t, tc.status, response.Code, response.Body.String())
				require.NotContains(t, response.Body.String(), secret)
				if tc.setting != "" {
					require.Contains(t, response.Body.String(), tc.setting)
					require.Contains(t, response.Body.String(), "8 bytes")
					require.Contains(t, response.Body.String(), "administrator")
				} else {
					require.Contains(t, response.Body.String(), "Failed to")
					require.NotContains(t, response.Body.String(), "Expecting a pipeline.yaml")
				}
			})
		}
	}
}

func TestMultiUserUploadSizeLimits(t *testing.T) {
	spec := []byte(v2SpecHelloWorld)
	packed := sizeLimitedPackage(t, "zip", "pipeline.yaml", spec)
	buf, writer := setupWriter("")
	setWriterWithBuffer(FormFileKey, "pipeline.zip", string(packed), writer)
	review := &recordingSubjectAccessReviewClient{allowed: true}
	for _, route := range multiUserUploadRoutes(t, review) {
		for _, tc := range []struct {
			name          string
			authenticated bool
			upload, spec  int
			status        int
			message       string
		}{
			{"no identity", false, len(packed) - 1, len(spec), http.StatusUnauthorized, "Pipeline upload authentication failed"},
			{"package too large", true, len(packed) - 1, len(spec), http.StatusRequestEntityTooLarge, common.MaxPipelineUploadBytesEnv},
			{"spec too large", true, len(packed), len(spec) - 1, http.StatusRequestEntityTooLarge, common.MaxPipelineSpecBytesEnv},
			{"exact limits", true, len(packed), len(spec), http.StatusOK, ""},
		} {
			t.Run(route.path+"/"+tc.name, func(t *testing.T) {
				t.Setenv(common.MaxPipelineUploadBytesEnv, strconv.Itoa(tc.upload))
				t.Setenv(common.MaxPipelineSpecBytesEnv, strconv.Itoa(tc.spec))
				req := httptest.NewRequest(http.MethodPost, route.path, bytes.NewReader(buf.Bytes()))
				req.Header.Set("Content-Type", writer.FormDataContentType())
				if tc.authenticated {
					req.Header.Set("kubeflow-userid", common.GetKubeflowUserIDPrefix()+"tenant@example.com")
				}
				before := len(review.requests)
				w := httptest.NewRecorder()
				route.handler(w, req)
				require.Equal(t, tc.status, w.Code, w.Body.String())
				if tc.message != "" {
					require.Contains(t, w.Body.String(), tc.message)
				}
				if tc.authenticated {
					require.Len(t, review.requests, before+1)
				} else {
					require.Len(t, review.requests, before)
					require.Nil(t, req.MultipartForm)
				}
			})
		}
	}
}

func TestConfiguredPipelineTraversalLimit(t *testing.T) {
	// A tiny compressed package can spend the extraction budget before the
	// pipeline entry is found. Raising the input limit must not relax traversal.
	packed := sizeLimitedPackage(t, "tgz", "unrelated.txt", bytes.Repeat([]byte("x"), (1<<20)+1024))
	t.Setenv(common.MaxPipelineUploadBytesEnv, "32768")
	t.Setenv(common.MaxPipelineSpecBytesEnv, "8")
	t.Setenv(common.MaxPipelineUpdateBodyBytesEnv, "")
	_, err := ReadPipelineFileWithConfiguredLimits("package.tgz", bytes.NewReader(packed))
	var limitErr *common.SizeLimitError
	require.ErrorAs(t, err, &limitErr)
	require.Equal(t, "pipeline_archive_traversal", limitErr.Control)
	require.Equal(t, common.MaxPipelineSpecBytesEnv, limitErr.Setting)
	require.Equal(t, int64((1<<20)+8), limitErr.Limit)
}

func TestUploadReleasesMultipartFiles(t *testing.T) {
	for _, version := range []bool{false, true} {
		t.Run(fmt.Sprintf("version=%t", version), func(t *testing.T) {
			t.Setenv(common.MaxPipelineUploadBytesEnv, strconv.Itoa(len(v2SpecHelloWorld)))
			clients, server := setupClientManagerAndServer()
			t.Cleanup(func() { clients.Close() })
			endpoint := "/apis/v2/pipelines/upload?name=test"
			handler := server.UploadPipeline
			if version {
				_, err := server.resourceManager.CreatePipeline(&model.Pipeline{Name: "existing-pipeline"})
				require.NoError(t, err)
				server = updateClientManager(clients, util.NewFakeUUIDGeneratorOrFatal(fakeVersionUUID, nil))
				endpoint = "/apis/v2/pipelines/upload_version?pipelineid=" + DefaultFakeUUID
				handler = server.UploadPipelineVersion
			}

			// The configured upload limit applies to the selected file only.
			buf, writer := setupWriter("")
			require.NoError(t, writer.WriteField("ignored", strings.Repeat("x", (1<<20)+4096)))
			setWriterWithBuffer(FormFileKey, "pipeline.yaml", v2SpecHelloWorld, writer)
			request := httptest.NewRequest(http.MethodPost, endpoint, buf)
			if version {
				request.ContentLength = -1
			}
			request.Header.Set("Content-Type", writer.FormDataContentType())
			// Force this small upload onto disk without a large test fixture.
			require.NoError(t, request.ParseMultipartForm(0))
			form := request.MultipartForm
			t.Cleanup(func() { form.RemoveAll() })
			require.Len(t, form.File[FormFileKey], 1)
			response := httptest.NewRecorder()
			handler(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			file, err := form.File[FormFileKey][0].Open()
			if file != nil {
				file.Close()
			}
			require.ErrorIs(t, err, os.ErrNotExist, "the handler must remove temporary uploads")
		})
	}
}
