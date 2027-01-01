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

package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/validation"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type pipelineDownloadResponse struct {
	io.Reader
	code   int
	closed bool
}

func (r *pipelineDownloadResponse) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: r.code, Status: http.StatusText(r.code), Body: r}, nil
}

func (r *pipelineDownloadResponse) Close() error {
	r.closed = true
	return nil
}

func createPipelineFromTestURL(ctx context.Context, server *PipelineServer, route string) error {
	return createPipelineFromSource(ctx, server, route, "https://source.example.test/spec.zip?test=source-marker")
}

func createPipelineFromSource(ctx context.Context, server *PipelineServer, route, source string) error {
	version := &apiv2.PipelineVersion{
		PipelineId: DefaultFakeUUID, Name: "v1",
		PackageUrl: &apiv2.Url{PipelineUrl: source},
	}
	var err error
	if route == "version" {
		_, err = server.CreatePipelineVersion(ctx, &apiv2.CreatePipelineVersionRequest{
			PipelineId: version.PipelineId, PipelineVersion: version,
		})
	} else {
		_, err = server.CreatePipelineAndVersion(ctx, &apiv2.CreatePipelineAndVersionRequest{
			Pipeline: &apiv2.Pipeline{Name: "pipeline"}, PipelineVersion: version,
		})
	}
	return err
}

func TestPipelineDownloadErrors(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, false)
	clients := resource.NewFakeClientManagerOrFatalV2()
	defer clients.Close()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
	for _, tc := range []struct {
		name    string
		code    int
		readErr error
		want    codes.Code
	}{
		{"source forbidden", 403, nil, codes.InvalidArgument},
		{"source missing", 404, nil, codes.InvalidArgument},
		{"source error", 500, nil, codes.Internal},
		{"source unavailable", 503, nil, codes.Unavailable},
		{"source timed out", 504, nil, codes.DeadlineExceeded},
		{"interrupted body", 200, io.ErrUnexpectedEOF, codes.Internal},
		{"body timed out", 200, context.DeadlineExceeded, codes.DeadlineExceeded},
		{"body canceled", 200, context.Canceled, codes.Canceled},
		{"invalid package", 200, nil, codes.InvalidArgument},
	} {
		for _, route := range []string{"pipeline and version", "version"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				upstream := &pipelineDownloadResponse{code: tc.code, Reader: strings.NewReader("invalid archive")}
				if tc.readErr != nil {
					upstream.Reader = iotest.ErrReader(tc.readErr)
				}
				server := createPipelineServer(manager, &http.Client{Transport: upstream})
				err := createPipelineFromTestURL(t.Context(), server, route)
				require.Error(t, err)
				st := status.Convert(util.ToGRPCError(err))
				require.Equal(t, tc.want, st.Code())
				require.True(t, upstream.closed)
				require.NotContains(t, st.Proto().String(), "source-marker")
			})
		}
	}
}

func TestPipelineDownloadDNSTimeout(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, false)
	defer viper.Set(common.PipelineURLValidationEnabled, viper.Get(common.PipelineURLValidationEnabled))
	viper.Set(common.PipelineURLValidationEnabled, true)
	previous := net.DefaultResolver
	defer func() { net.DefaultResolver = previous }()
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, context.DeadlineExceeded
		},
	}
	clients := resource.NewFakeClientManagerOrFatalV2()
	defer clients.Close()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
	pipeline := createPipelineServer(manager, &http.Client{Transport: errorRoundTripper{err: errors.New("unexpected download")}})
	_, err := pipeline.CreatePipelineAndVersion(t.Context(), &apiv2.CreatePipelineAndVersionRequest{
		Pipeline: &apiv2.Pipeline{Name: "pipeline"},
		PipelineVersion: &apiv2.PipelineVersion{
			Name: "v1", PackageUrl: &apiv2.Url{PipelineUrl: "https://storage.googleapis.com/spec.yaml"},
		},
	})
	require.Equal(t, codes.DeadlineExceeded, status.Code(util.ToGRPCError(err)))
}

func TestPipelineUploadLocalReadFailure(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, false)
	clients, server := setupClientManagerAndServer()
	defer clients.Close()
	parent, err := server.resourceManager.CreatePipeline(&model.Pipeline{Name: "parent"})
	require.NoError(t, err)
	for _, tc := range []struct {
		path    string
		handler http.HandlerFunc
	}{
		{"/apis/v2/pipelines/upload", server.UploadPipeline},
		{"/apis/v2/pipelines/upload_version?pipelineid=" + parent.UUID, server.UploadPipelineVersion},
	} {
		t.Run(tc.path, func(t *testing.T) {
			body, writer := setupWriter("")
			setWriterWithBuffer(FormFileKey, "valid.yaml", testIRPipeline, writer)
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(body.Bytes()))
			req.Header.Set("Content-Type", writer.FormDataContentType())
			// Force this small, valid form to disk, then simulate loss of its temporary file.
			require.NoError(t, req.ParseMultipartForm(1))
			require.NoError(t, req.MultipartForm.RemoveAll())
			_, _, err := req.FormFile(FormFileKey)
			require.ErrorIs(t, err, os.ErrNotExist)
			response := httptest.NewRecorder()
			tc.handler(response, req)
			require.Equal(t, http.StatusInternalServerError, response.Code)
			require.Contains(t, response.Body.String(), "failed to read the uploaded pipeline. Retry later")
			require.NotContains(t, response.Body.String(), syscall.ENOENT.Error())
			require.NotContains(t, response.Body.String(), os.TempDir())

			// A configured read can also fail after opening the multipart file.
			t.Setenv(common.MaxPipelineUploadBytesEnv, "private-invalid-limit")
			invalid := uploadPipeline(tc.path, bytes.NewReader(body.Bytes()), writer, tc.handler)
			require.Equal(t, http.StatusInternalServerError, invalid.Code)
			require.JSONEq(t, response.Body.String(), invalid.Body.String())
		})
	}
}

func TestPipelineUploadReadDiagnostics(t *testing.T) {
	// Capture glog in a subprocess so the server's stderr stays untouched.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPipelineUploadLocalReadFailure$", "-logtostderr")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	for _, cause := range []string{common.MaxPipelineUploadBytesEnv, syscall.ENOENT.Error()} {
		require.Equal(t, 2, strings.Count(string(output), cause), "each upload route should log %q once", cause)
	}
	require.NotContains(t, string(output), "private-invalid-limit")
	require.NotContains(t, string(output), "multipart-")
}

func TestPipelineIODiagnostics(t *testing.T) {
	if os.Getenv("KFP_TEST_PIPELINE_IO_LOG") == "1" {
		for _, cause := range []error{
			&url.Error{Op: "Get", URL: "https://source.example.test/?marker=private", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}},
			&os.PathError{Op: "read", Path: "private-file", Err: syscall.EIO},
			io.ErrUnexpectedEOF,
		} {
			st := status.Convert(util.ToGRPCError(pipelineDownloadError(cause)))
			require.Equal(t, codes.Internal, st.Code())
			require.NotContains(t, st.Proto().String(), "private")
			require.NotContains(t, st.Proto().String(), cause.Error())
		}
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPipelineIODiagnostics$", "-logtostderr")
	cmd.Env = append(os.Environ(), "KFP_TEST_PIPELINE_IO_LOG=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.NotContains(t, string(output), "private")
	for _, cause := range []error{syscall.ECONNREFUSED, syscall.EIO, io.ErrUnexpectedEOF} {
		require.Contains(t, string(output), cause.Error())
	}
}

func TestPipelineDownloadDialTimeout(t *testing.T) {
	defer viper.Set(common.PipelineURLValidationEnabled, viper.Get(common.PipelineURLValidationEnabled))
	viper.Set(common.PipelineURLValidationEnabled, true)

	// A literal address avoids DNS. The expired deadline stops the dial before
	// any connection, independent of the HTTP client's overall timeout.
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	transport := validation.SafePipelineHTTPClient().Transport.(*http.Transport)
	_, err := transport.DialContext(ctx, "tcp", "192.0.2.1:443")
	require.Error(t, err)
	// net/http wraps the dial error in a URL error.
	err = pipelineDownloadError(&url.Error{Op: "Get", URL: "https://source.example.test/?marker=private", Err: err})
	st := status.Convert(util.ToGRPCError(err))
	require.Equal(t, codes.DeadlineExceeded, st.Code())
	require.NotContains(t, st.Proto().String(), "private")
	require.NotContains(t, st.Proto().String(), "192.0.2.1")
}

type cancelingPipelineDownload struct {
	cancel context.CancelFunc
}

func (d cancelingPipelineDownload) RoundTrip(req *http.Request) (*http.Response, error) {
	d.cancel()
	if req.Context().Err() == nil {
		return nil, errors.New("download continued after the caller canceled")
	}
	return nil, req.Context().Err()
}

func TestPipelineDownloadCancellation(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, false)
	clients := resource.NewFakeClientManagerOrFatalV2()
	defer clients.Close()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})

	for _, route := range []string{"pipeline and version", "version"} {
		t.Run(route, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := createPipelineServer(manager, &http.Client{Transport: cancelingPipelineDownload{cancel}})
			err := createPipelineFromTestURL(ctx, server, route)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			st := status.Convert(util.ToGRPCError(err))
			require.Equal(t, codes.Canceled, st.Code())
			require.NotContains(t, st.Proto().String(), "source-marker")
		})
	}
}

func TestPipelineSourceValidation(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, false)
	defer viper.Set(common.PipelineURLValidationEnabled, viper.Get(common.PipelineURLValidationEnabled))
	viper.Set(common.PipelineURLValidationEnabled, true)
	clients := resource.NewFakeClientManagerOrFatalV2()
	defer clients.Close()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
	server := createPipelineServer(manager, &http.Client{Transport: errorRoundTripper{err: errors.New("unexpected download")}})

	for _, route := range []string{"pipeline and version", "version"} {
		t.Run(route+"/malformed", func(t *testing.T) {
			err := createPipelineFromSource(t.Context(), server, route, "https://storage.googleapis.com/%zz/spec.yaml?test=source-marker")
			st := status.Convert(util.ToGRPCError(err))
			require.Equal(t, codes.InvalidArgument, st.Code())
			require.NotContains(t, st.Proto().String(), "source-marker")
		})
	}

	// Cancel during name resolution, before the HTTP transport is reached.
	const source = "https://storage.googleapis.com/spec.yaml?test=source-marker"
	for _, route := range []string{"pipeline and version", "version", "redirect"} {
		t.Run(route+"/cancel DNS", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			previous := net.DefaultResolver
			defer func() { net.DefaultResolver = previous }()
			net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
				cancel()
				return nil, errors.New("interrupted lookup")
			}}
			var err error
			if route == "redirect" {
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, source, nil)
				err = validation.SafePipelineHTTPClient().CheckRedirect(req, nil)
			} else {
				err = createPipelineFromSource(ctx, server, route, source)
			}
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			st := status.Convert(util.ToGRPCError(err))
			require.Equal(t, codes.Canceled, st.Code())
			require.NotContains(t, st.Proto().String(), "source-marker")
		})
	}
}

func TestPipelineDownloadWithQuery(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, false)
	defer viper.Set(common.PipelineURLValidationEnabled, viper.Get(common.PipelineURLValidationEnabled))
	viper.Set(common.PipelineURLValidationEnabled, false)
	for _, tc := range []struct {
		name, path, query, wantName string
	}{
		{"path filename", "/spec.yaml", "download=source-marker", "spec.yaml"},
		{"query filename", "/download", "file=spec.yaml", "download"},
		{"nested filename", "/items", "path=/private/pipeline.yml", "items"},
		{"encoded filename", "/export", "file=private%2Fspec.json&signature=source-marker", "export"},
		{"root path", "/", "file=spec.yaml", ""},
		{"empty path", "", "file=spec.yaml", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPipelineDownloadWithQuery(t, tc.path, tc.query, tc.wantName)
		})
	}
}

func testPipelineDownloadWithQuery(t *testing.T, sourcePath, query, wantName string) {
	requestPath := sourcePath
	if requestPath == "" {
		requestPath = "/"
	}
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != requestPath || r.URL.RawQuery != query {
			http.Error(w, "unexpected pipeline source", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, testIRPipeline)
	}))
	defer files.Close()
	clients := resource.NewFakeClientManagerOrFatalV2()
	defer clients.Close()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
	server := createPipelineServer(manager, files.Client())
	source := files.URL + sourcePath
	if wantName == "" {
		base, err := url.Parse(files.URL)
		require.NoError(t, err)
		wantName = base.Hostname()
	}
	pkg := &apiv2.Url{PipelineUrl: source + "?" + query}
	t.Run("pipeline and version", func(t *testing.T) {
		parent, err := server.CreatePipelineAndVersion(t.Context(), &apiv2.CreatePipelineAndVersionRequest{
			Pipeline: &apiv2.Pipeline{}, PipelineVersion: &apiv2.PipelineVersion{PackageUrl: pkg},
		})
		require.NoError(t, err)
		require.Equal(t, wantName, parent.GetName())
		require.Equal(t, wantName, parent.GetDisplayName())
		stored, err := manager.GetDefaultPipelineVersion(parent.GetPipelineId())
		require.NoError(t, err)
		require.Equal(t, wantName, stored.Name)
		require.Equal(t, source, string(stored.PipelineSpecURI))
	})
	t.Run("version", func(t *testing.T) {
		parent, err := manager.CreatePipeline(&model.Pipeline{Name: "existing"})
		require.NoError(t, err)
		version, err := server.CreatePipelineVersion(t.Context(), &apiv2.CreatePipelineVersionRequest{
			PipelineId:      parent.UUID,
			PipelineVersion: &apiv2.PipelineVersion{PipelineId: parent.UUID, Name: "v1", PackageUrl: pkg},
		})
		require.NoError(t, err)
		stored, err := manager.GetPipelineVersion(version.GetPipelineVersionId())
		require.NoError(t, err)
		require.Equal(t, "v1", stored.Name)
		require.Equal(t, source, string(stored.PipelineSpecURI))
	})
}

func TestPipelineDownloadQueryFormatFallback(t *testing.T) {
	defer viper.Set(common.PipelineURLValidationEnabled, viper.Get(common.PipelineURLValidationEnabled))
	viper.Set(common.PipelineURLValidationEnabled, false)
	for _, tc := range []struct {
		name, path, format string
		wantErr            bool
	}{
		{"extensionless zip", "/download?file=spec.yaml", "zip", false},
		{"extensionless tarball", "/download?file=spec.json", "tgz", false},
		{"archive path", "/package.zip?file=spec.yaml", "plain", true},
		{"unrecognized query", "/download?file=spec.yaml.txt#spec.yaml", "plain", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, err := url.Parse("https://source.example.test" + tc.path)
			require.NoError(t, err)
			packed := sizeLimitedPackage(t, tc.format, "pipeline.yaml", []byte(testIRPipeline))
			response := &pipelineDownloadResponse{code: http.StatusOK, Reader: bytes.NewReader(packed)}
			server := createPipelineServer(nil, &http.Client{Transport: response})
			got, err := server.downloadPipelineFile(t.Context(), source)
			require.True(t, response.closed)
			if tc.wantErr {
				require.Equal(t, codes.InvalidArgument, status.Code(util.ToGRPCError(err)))
				return
			}
			require.NoError(t, err)
			require.Equal(t, testIRPipeline, string(got))
		})
	}
}
