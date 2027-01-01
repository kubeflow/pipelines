// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLivenessServer(t *testing.T) {
	server := newLivenessServer()
	require.Equal(t, ":8889", server.Addr)
	require.Positive(t, server.ReadTimeout, "liveness server must bound reads")
	require.Positive(t, server.WriteTimeout, "liveness server must bound writes")

	response := httptest.NewRecorder()
	server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/livez", nil))
	require.Equal(t, http.StatusOK, response.Code)
}

func TestParseOptionalInt64(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected *int64
	}{
		{"empty string returns nil", "", nil},
		{"whitespace returns nil", "  ", nil},
		{"valid positive", "1000", int64Ptr(1000)},
		{"zero", "0", int64Ptr(0)},
		{"negative returns nil", "-1", nil},
		{"invalid string returns nil", "abc", nil},
		{"leading/trailing whitespace trimmed", " 42 ", int64Ptr(42)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseOptionalInt64(tt.input)
			if tt.expected == nil {
				assert.Nil(t, got)
			} else {
				assert.NotNil(t, got)
				assert.Equal(t, *tt.expected, *got)
			}
		})
	}
}

func TestParseOptionalBool(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected *bool
	}{
		{"empty string returns nil", "", nil},
		{"whitespace returns nil", "  ", nil},
		{"true", "true", boolPtr(true)},
		{"false", "false", boolPtr(false)},
		{"True (case insensitive)", "True", boolPtr(true)},
		{"FALSE (case insensitive)", "FALSE", boolPtr(false)},
		{"1 is true", "1", boolPtr(true)},
		{"0 is false", "0", boolPtr(false)},
		{"invalid string returns nil", "abc", nil},
		{"leading/trailing whitespace trimmed", " true ", boolPtr(true)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseOptionalBool(tt.input)
			if tt.expected == nil {
				assert.Nil(t, got)
			} else {
				assert.NotNil(t, got)
				assert.Equal(t, *tt.expected, *got)
			}
		})
	}
}

func TestGrpcCustomMatcher(t *testing.T) {
	tests := []struct {
		name          string
		headerKey     string
		expectedKey   string
		expectedMatch bool
	}{
		{
			name:          "matching kubeflow user ID header",
			headerKey:     common.GoogleIAPUserIdentityHeader,
			expectedKey:   common.GoogleIAPUserIdentityHeader,
			expectedMatch: true,
		},
		{
			name:          "matching header case insensitive",
			headerKey:     "X-Goog-Authenticated-User-Email",
			expectedKey:   "x-goog-authenticated-user-email",
			expectedMatch: true,
		},
		{
			name:          "non-matching header returns false",
			headerKey:     "Authorization",
			expectedKey:   "authorization",
			expectedMatch: false,
		},
		{
			name:          "empty header returns false",
			headerKey:     "",
			expectedKey:   "",
			expectedMatch: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, matched := grpcCustomMatcher(tt.headerKey)
			assert.Equal(t, tt.expectedKey, key)
			assert.Equal(t, tt.expectedMatch, matched)
		})
	}
}

func TestApiServerInterceptor(t *testing.T) {
	t.Run("successful handler call", func(t *testing.T) {
		expectedResponse := "success"
		handler := func(ctx context.Context, req interface{}) (interface{}, error) {
			return expectedResponse, nil
		}
		info := &grpc.UnaryServerInfo{FullMethod: "/api.TestService/TestMethod"}

		response, err := apiServerInterceptor(context.Background(), "request", info, handler)
		assert.NoError(t, err)
		assert.Equal(t, expectedResponse, response)
	})

	t.Run("handler returns error", func(t *testing.T) {
		handler := func(ctx context.Context, req interface{}) (interface{}, error) {
			return nil, fmt.Errorf("something went wrong")
		}
		info := &grpc.UnaryServerInfo{FullMethod: "/api.TestService/FailMethod"}

		response, err := apiServerInterceptor(context.Background(), "request", info, handler)
		assert.Nil(t, response)
		assert.Error(t, err)
		// The interceptor converts errors to gRPC status errors
		grpcStatus, ok := status.FromError(err)
		assert.True(t, ok)
		assert.Equal(t, codes.Internal, grpcStatus.Code())
	})
}

func TestInitCerts(t *testing.T) {
	originalCertPath := *tlsCertPath
	originalKeyPath := *tlsCertKeyPath
	t.Cleanup(func() {
		*tlsCertPath = originalCertPath
		*tlsCertKeyPath = originalKeyPath
	})

	t.Run("no certs provided returns nil", func(t *testing.T) {
		*tlsCertPath = ""
		*tlsCertKeyPath = ""

		tlsCfg, err := initCerts()
		assert.NoError(t, err)
		assert.Nil(t, tlsCfg)
	})

	t.Run("cert path without key path returns error", func(t *testing.T) {
		*tlsCertPath = "/some/cert.pem"
		*tlsCertKeyPath = ""

		tlsCfg, err := initCerts()
		assert.Error(t, err)
		assert.Nil(t, tlsCfg)
		assert.Contains(t, err.Error(), "missing tlsCertKeyPath")
	})

	t.Run("key path without cert path returns error", func(t *testing.T) {
		*tlsCertPath = ""
		*tlsCertKeyPath = "/some/key.pem"

		tlsCfg, err := initCerts()
		assert.Error(t, err)
		assert.Nil(t, tlsCfg)
		assert.Contains(t, err.Error(), "missing tlsCertPath")
	})

	t.Run("invalid cert files returns error", func(t *testing.T) {
		tempDir := t.TempDir()
		certFile := filepath.Join(tempDir, "cert.pem")
		keyFile := filepath.Join(tempDir, "key.pem")
		require.NoError(t, os.WriteFile(certFile, []byte("not a cert"), 0600))
		require.NoError(t, os.WriteFile(keyFile, []byte("not a key"), 0600))

		*tlsCertPath = certFile
		*tlsCertKeyPath = keyFile

		tlsCfg, err := initCerts()
		assert.Error(t, err)
		assert.Nil(t, tlsCfg)
	})

	t.Run("valid cert files returns tls config", func(t *testing.T) {
		tempDir := t.TempDir()
		certFile := filepath.Join(tempDir, "cert.pem")
		keyFile := filepath.Join(tempDir, "key.pem")
		generateSelfSignedCert(t, certFile, keyFile)

		*tlsCertPath = certFile
		*tlsCertKeyPath = keyFile

		tlsCfg, err := initCerts()
		assert.NoError(t, err)
		assert.NotNil(t, tlsCfg)
		assert.Len(t, tlsCfg.Certificates, 1)
	})
}

func TestGetPVCSpec(t *testing.T) {
	t.Run("no workspace config returns nil", func(t *testing.T) {
		viper.Reset()

		pvcSpec, err := getPVCSpec()
		assert.NoError(t, err)
		assert.Nil(t, pvcSpec)
	})

	t.Run("valid workspace config returns PVC spec", func(t *testing.T) {
		viper.Reset()
		storageName := "standard"
		viper.Set("workspace.volumeclaimtemplatespec.accessmodes", []string{"ReadWriteOnce"})
		viper.Set("workspace.volumeclaimtemplatespec.storageclassname", storageName)

		pvcSpec, err := getPVCSpec()
		require.NoError(t, err)
		require.NotNil(t, pvcSpec)
		require.NotNil(t, pvcSpec.StorageClassName)
		assert.Equal(t, storageName, *pvcSpec.StorageClassName)
	})

	t.Run("missing access modes returns error", func(t *testing.T) {
		viper.Reset()
		storageName := "standard"
		viper.Set("workspace.volumeclaimtemplatespec.storageclassname", storageName)

		pvcSpec, err := getPVCSpec()
		assert.Error(t, err)
		assert.Nil(t, pvcSpec)
		assert.Contains(t, err.Error(), "must specify accessModes and storageClassName")
	})

	t.Run("missing storage class name returns error", func(t *testing.T) {
		viper.Reset()
		viper.Set("workspace.volumeclaimtemplatespec.accessmodes", []string{"ReadWriteOnce"})

		pvcSpec, err := getPVCSpec()
		assert.Error(t, err)
		assert.Nil(t, pvcSpec)
		assert.Contains(t, err.Error(), "must specify accessModes and storageClassName")
	})

	t.Run("empty storage class name returns error", func(t *testing.T) {
		viper.Reset()
		viper.Set("workspace.volumeclaimtemplatespec.accessmodes", []string{"ReadWriteOnce"})
		viper.Set("workspace.volumeclaimtemplatespec.storageclassname", "")

		pvcSpec, err := getPVCSpec()
		assert.Error(t, err)
		assert.Nil(t, pvcSpec)
	})

	t.Cleanup(func() {
		viper.Reset()
	})
}

// generateSelfSignedCert creates a self-signed TLS certificate and key for testing.
func generateSelfSignedCert(t *testing.T, certPath, keyPath string) {
	t.Helper()

	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{Organization: []string{"Test"}},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(time.Hour),
	}

	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	require.NoError(t, err)

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	err = os.WriteFile(certPath, certPEM, 0600)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(privateKey)
	require.NoError(t, err)

	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	err = os.WriteFile(keyPath, keyPEM, 0600)
	require.NoError(t, err)
}

// Subtests must not run in parallel: they mutate package-level flags.
func TestInitConfig(t *testing.T) {
	t.Run("success with valid config file", func(t *testing.T) {
		viper.Reset()
		tempDir := t.TempDir()
		configFile := filepath.Join(tempDir, "config.json")
		require.NoError(t, os.WriteFile(configFile, []byte(`{}`), 0600))

		originalConfigPath := *configPath
		*configPath = tempDir
		t.Cleanup(func() {
			*configPath = originalConfigPath
			viper.Reset()
		})

		err := initConfig()
		assert.NoError(t, err)
	})

	t.Run("error with missing config file", func(t *testing.T) {
		viper.Reset()
		originalConfigPath := *configPath
		*configPath = "/nonexistent/path"
		t.Cleanup(func() {
			*configPath = originalConfigPath
			viper.Reset()
		})

		err := initConfig()
		assert.Error(t, err)
		var configNotFound viper.ConfigFileNotFoundError
		assert.ErrorAs(t, err, &configNotFound)
	})
}

// Subtests must not run in parallel: they mutate package-level flags.
func TestRegisterHTTPHandlerFromEndpoint(t *testing.T) {
	t.Run("success without TLS", func(t *testing.T) {
		handler := func(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
			return nil
		}
		serveMux := runtime.NewServeMux()

		err := registerHTTPHandlerFromEndpoint(context.Background(), handler, "TestService", serveMux, nil)
		assert.NoError(t, err)
	})

	t.Run("success with TLS", func(t *testing.T) {
		handler := func(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
			return nil
		}
		serveMux := runtime.NewServeMux()
		tlsCfg := &tls.Config{}

		err := registerHTTPHandlerFromEndpoint(context.Background(), handler, "TestService", serveMux, tlsCfg)
		assert.NoError(t, err)
	})

	t.Run("handler returns error", func(t *testing.T) {
		handler := func(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
			return fmt.Errorf("registration failed")
		}
		serveMux := runtime.NewServeMux()

		err := registerHTTPHandlerFromEndpoint(context.Background(), handler, "FailService", serveMux, nil)
		assert.ErrorContains(t, err, "failed to register FailService handler")
		assert.ErrorContains(t, err, "registration failed")
	})

	t.Run("uses configured RPC port in endpoint", func(t *testing.T) {
		originalPort := *rpcPortFlag
		*rpcPortFlag = ":9999"
		t.Cleanup(func() { *rpcPortFlag = originalPort })

		var capturedEndpoint string
		handler := func(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
			capturedEndpoint = endpoint
			return nil
		}
		serveMux := runtime.NewServeMux()

		err := registerHTTPHandlerFromEndpoint(context.Background(), handler, "TestService", serveMux, nil)
		assert.NoError(t, err)
		assert.Equal(t, "localhost:9999", capturedEndpoint)
	})
}

func TestResolveWebhookTLSPaths(t *testing.T) {
	allFilesExist := func(string) bool { return true }
	noFilesExist := func(string) bool { return false }

	t.Run("webhook-specific paths used when both are set and files exist", func(t *testing.T) {
		certPath, keyPath, useTLS, err := resolveWebhookTLSPaths(
			"/webhook/cert.pem", "/webhook/key.pem",
			"/server/cert.pem", "/server/key.pem",
			allFilesExist,
		)
		assert.NoError(t, err)
		assert.True(t, useTLS)
		assert.Equal(t, "/webhook/cert.pem", certPath)
		assert.Equal(t, "/webhook/key.pem", keyPath)
	})

	t.Run("webhook paths set but files missing returns error", func(t *testing.T) {
		_, _, useTLS, err := resolveWebhookTLSPaths(
			"/webhook/cert.pem", "/webhook/key.pem",
			"/server/cert.pem", "/server/key.pem",
			noFilesExist,
		)
		assert.Error(t, err)
		assert.False(t, useTLS)
		assert.Contains(t, err.Error(), "webhook TLS certificate/key paths are set but files do not exist")
	})

	t.Run("falls back to server paths when webhook paths are empty", func(t *testing.T) {
		certPath, keyPath, useTLS, err := resolveWebhookTLSPaths(
			"", "",
			"/server/cert.pem", "/server/key.pem",
			allFilesExist,
		)
		assert.NoError(t, err)
		assert.True(t, useTLS)
		assert.Equal(t, "/server/cert.pem", certPath)
		assert.Equal(t, "/server/key.pem", keyPath)
	})

	t.Run("server paths set but files missing returns error", func(t *testing.T) {
		_, _, useTLS, err := resolveWebhookTLSPaths(
			"", "",
			"/server/cert.pem", "/server/key.pem",
			noFilesExist,
		)
		assert.Error(t, err)
		assert.False(t, useTLS)
		assert.Contains(t, err.Error(), "API server TLS certificate/key paths are set but files do not exist")
	})

	t.Run("no TLS paths configured returns useTLS false", func(t *testing.T) {
		certPath, keyPath, useTLS, err := resolveWebhookTLSPaths(
			"", "",
			"", "",
			allFilesExist,
		)
		assert.NoError(t, err)
		assert.False(t, useTLS)
		assert.Empty(t, certPath)
		assert.Empty(t, keyPath)
	})

	t.Run("webhook cert missing but key exists checks both", func(t *testing.T) {
		fileExistsOnlyKey := func(path string) bool {
			return path == "/webhook/key.pem"
		}
		_, _, useTLS, err := resolveWebhookTLSPaths(
			"/webhook/cert.pem", "/webhook/key.pem",
			"", "",
			fileExistsOnlyKey,
		)
		assert.Error(t, err)
		assert.False(t, useTLS)
	})

	t.Run("server cert exists but key missing returns error", func(t *testing.T) {
		fileExistsOnlyCert := func(path string) bool {
			return path == "/server/cert.pem"
		}
		_, _, useTLS, err := resolveWebhookTLSPaths(
			"", "",
			"/server/cert.pem", "/server/key.pem",
			fileExistsOnlyCert,
		)
		assert.Error(t, err)
		assert.False(t, useTLS)
	})

	t.Run("only webhook cert path set (no key) falls through to server paths", func(t *testing.T) {
		// When only one of the webhook paths is set, it doesn't match the
		// "both set" condition, so it falls through to server path logic.
		certPath, keyPath, useTLS, err := resolveWebhookTLSPaths(
			"/webhook/cert.pem", "",
			"/server/cert.pem", "/server/key.pem",
			allFilesExist,
		)
		assert.NoError(t, err)
		assert.True(t, useTLS)
		assert.Equal(t, "/server/cert.pem", certPath)
		assert.Equal(t, "/server/key.pem", keyPath)
	})

	t.Run("only server cert path set (no key) returns no TLS", func(t *testing.T) {
		certPath, keyPath, useTLS, err := resolveWebhookTLSPaths(
			"", "",
			"/server/cert.pem", "",
			allFilesExist,
		)
		assert.NoError(t, err)
		assert.False(t, useTLS)
		assert.Empty(t, certPath)
		assert.Empty(t, keyPath)
	})

	t.Run("uses real temp files to verify file existence check", func(t *testing.T) {
		tempDir := t.TempDir()
		certFile := filepath.Join(tempDir, "cert.pem")
		keyFile := filepath.Join(tempDir, "key.pem")
		require.NoError(t, os.WriteFile(certFile, []byte("cert"), 0600))
		require.NoError(t, os.WriteFile(keyFile, []byte("key"), 0600))

		certPath, keyPath, useTLS, err := resolveWebhookTLSPaths(
			certFile, keyFile,
			"", "",
			common.FileExists,
		)
		assert.NoError(t, err)
		assert.True(t, useTLS)
		assert.Equal(t, certFile, certPath)
		assert.Equal(t, keyFile, keyPath)
	})

	t.Run("real temp files only cert exists returns error", func(t *testing.T) {
		tempDir := t.TempDir()
		certFile := filepath.Join(tempDir, "cert.pem")
		keyFile := filepath.Join(tempDir, "key.pem")
		require.NoError(t, os.WriteFile(certFile, []byte("cert"), 0600))
		// keyFile intentionally not created

		_, _, useTLS, err := resolveWebhookTLSPaths(
			certFile, keyFile,
			"", "",
			common.FileExists,
		)
		assert.Error(t, err)
		assert.False(t, useTLS)
	})
}

func int64Ptr(v int64) *int64 { return &v }
func boolPtr(v bool) *bool    { return &v }

type errReader struct{ err error }

func (e errReader) Read(p []byte) (n int, err error) { return 0, e.err }

func TestClearTagsMiddleware(t *testing.T) {
	t.Setenv(common.MaxPipelineUpdateBodyBytesEnv, "")
	limitErrorJSON, err := json.Marshal(map[string]interface{}{
		"code":    3,
		"message": common.SizeLimitErrorMessage("pipeline_update_body", MaxUpdateRequestBodySize, common.MaxPipelineUpdateBodyBytesEnv),
	})
	require.NoError(t, err)
	tests := []struct {
		name                 string
		method               string
		path                 string
		reqBodyStr           string
		reqBodyReader        io.Reader // if set, overrides reqBodyStr
		setupReq             func(*http.Request)
		expectedStatus       int
		expectedClearTags    string
		expectDownstreamCall bool
		expectedErrorJSON    string
	}{
		{
			name:                 "not an update path",
			method:               http.MethodPut,
			path:                 "/apis/v2/experiments/123",
			reqBodyStr:           `{"tags":{}}`,
			expectedStatus:       http.StatusOK,
			expectedClearTags:    "",
			expectDownstreamCall: true,
		},
		{
			name:                 "not a PUT/PATCH",
			method:               http.MethodPost,
			path:                 "/apis/v2/pipelines/123",
			reqBodyStr:           `{"tags":{}}`,
			expectedStatus:       http.StatusOK,
			expectedClearTags:    "",
			expectDownstreamCall: true,
		},
		{
			name:                 "pipeline update with empty tags triggers header",
			method:               http.MethodPatch,
			path:                 "/apis/v2/pipelines/123",
			reqBodyStr:           `{"tags":{}}`,
			expectedStatus:       http.StatusOK,
			expectedClearTags:    "true",
			expectDownstreamCall: true,
		},
		{
			name:                 "pipeline version update with empty tags triggers header",
			method:               http.MethodPatch,
			path:                 "/apis/v2/pipelines/123/versions/456",
			reqBodyStr:           `{"tags":{}}`,
			expectedStatus:       http.StatusOK,
			expectedClearTags:    "true",
			expectDownstreamCall: true,
		},
		{
			name:                 "non-empty tags does not trigger header",
			method:               http.MethodPatch,
			path:                 "/apis/v2/pipelines/123",
			reqBodyStr:           `{"tags":{"k":"v"}}`,
			expectedStatus:       http.StatusOK,
			expectedClearTags:    "",
			expectDownstreamCall: true,
		},
		{
			name:                 "body exactly at limit is accepted and preserved",
			method:               http.MethodPatch,
			path:                 "/apis/v2/pipelines/123",
			reqBodyStr:           strings.Repeat("a", MaxUpdateRequestBodySize),
			expectedStatus:       http.StatusOK,
			expectedClearTags:    "",
			expectDownstreamCall: true,
		},
		{
			name:                 "body one byte over limit is rejected with 413",
			method:               http.MethodPatch,
			path:                 "/apis/v2/pipelines/123",
			reqBodyReader:        strings.NewReader(strings.Repeat("a", MaxUpdateRequestBodySize+1)),
			expectedStatus:       http.StatusRequestEntityTooLarge,
			expectDownstreamCall: false,
			expectedErrorJSON:    string(limitErrorJSON),
		},
		{
			name:   "unknown content length over limit is rejected with 413",
			method: http.MethodPatch,
			path:   "/apis/v2/pipelines/123",
			setupReq: func(r *http.Request) {
				r.ContentLength = -1
				r.Body = io.NopCloser(strings.NewReader(strings.Repeat("a", MaxUpdateRequestBodySize+1)))
			},
			expectedStatus:       http.StatusRequestEntityTooLarge,
			expectDownstreamCall: false,
			expectedErrorJSON:    string(limitErrorJSON),
		},
		{
			name:                 "unrelated reader failure yields 400",
			method:               http.MethodPatch,
			path:                 "/apis/v2/pipelines/123",
			reqBodyReader:        errReader{err: errors.New("synthetic network error")},
			expectedStatus:       http.StatusBadRequest,
			expectDownstreamCall: false,
			expectedErrorJSON:    `{"code":3,"message":"Failed to read request body"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			downstreamCalled := false
			var readBody []byte
			downstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				downstreamCalled = true
				if r.Body != nil {
					readBody, _ = io.ReadAll(r.Body)
				}
				w.WriteHeader(http.StatusOK)
			})
			handler := clearTagsMiddleware(downstream)

			var reqBody io.Reader
			if tt.reqBodyReader != nil {
				reqBody = tt.reqBodyReader
			} else {
				reqBody = strings.NewReader(tt.reqBodyStr)
			}
			req := httptest.NewRequest(tt.method, tt.path, reqBody)

			if tt.setupReq != nil {
				tt.setupReq(req)
			}

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			assert.Equal(t, tt.expectedStatus, rec.Code)
			assert.Equal(t, tt.expectDownstreamCall, downstreamCalled)

			if tt.expectDownstreamCall {
				assert.Equal(t, tt.expectedClearTags, req.Header.Get(common.ClearTagsMetadataKey))
				// Ensure body is preserved entirely if we supplied a readable string
				if tt.reqBodyReader == nil && tt.setupReq == nil {
					assert.Equal(t, tt.reqBodyStr, string(readBody), "Downstream body should exactly match original body")
				}
			} else {
				// Assert structured JSON error
				assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				assert.JSONEq(t, tt.expectedErrorJSON, rec.Body.String())
			}
		})
	}
}

func TestClearTagsMiddlewareConfiguredLimit(t *testing.T) {
	for _, method := range []string{http.MethodPatch, http.MethodPut} {
		for _, path := range []string{
			"/apis/v2/pipelines/123",
			"/apis/v2/pipelines/123/versions/456",
		} {
			for _, size := range []int{15, 16, 17} {
				t.Run(fmt.Sprintf("%s/%s/%d", method, path, size), func(t *testing.T) {
					t.Setenv(common.MaxPipelineUpdateBodyBytesEnv, "16")
					body := strings.Repeat("a", size)
					called := false
					handler := clearTagsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						called = true
						got, err := io.ReadAll(r.Body)
						require.NoError(t, err)
						assert.Equal(t, body, string(got))
					}))
					req := httptest.NewRequest(method, path, strings.NewReader(body))
					req.ContentLength = -1
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					if size <= 16 {
						assert.Equal(t, http.StatusOK, rec.Code)
						assert.True(t, called)
					} else {
						assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
						assert.False(t, called)
						assert.Contains(t, rec.Body.String(), common.MaxPipelineUpdateBodyBytesEnv)
						assert.Contains(t, rec.Body.String(), "16 bytes")
						assert.NotContains(t, rec.Body.String(), body)
					}
				})
			}
		}
	}
}

func TestClearTagsMiddlewareInvalidLimit(t *testing.T) {
	for _, setting := range []string{"0", "-1", "invalid", "134217729"} {
		t.Run(setting, func(t *testing.T) {
			t.Setenv(common.MaxPipelineUpdateBodyBytesEnv, setting)
			called := false
			handler := clearTagsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
			}))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/apis/v2/pipelines/123", strings.NewReader(`{"tags":{}}`)))
			assert.False(t, called)
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.JSONEq(t, `{"code":13,"message":"Invalid server size-limit configuration; contact your administrator"}`, rec.Body.String())
		})
	}
}

func noOpHandler(w http.ResponseWriter, r *http.Request) {}

func newNoOpHTTPRouterDeps() HTTPRouterDeps {
	return HTTPRouterDeps{
		UploadPipeline:        noOpHandler,
		UploadPipelineVersion: noOpHandler,
		ReadRunLog:            noOpHandler,
		ReadArtifact:          noOpHandler,
	}
}

// collectRegisteredRoutes walks a mux.Router and returns a map of
// path template to HTTP methods (nil means all methods accepted).
func collectRegisteredRoutes(t *testing.T, router *mux.Router) map[string][]string {
	t.Helper()
	registeredRoutes := make(map[string][]string)
	err := router.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		pathTemplate, err := route.GetPathTemplate()
		if err != nil {
			return nil // skip routes without path templates
		}
		methods, _ := route.GetMethods()
		registeredRoutes[pathTemplate] = methods
		return nil
	})
	require.NoError(t, err)
	return registeredRoutes
}

func TestBuildHTTPRouter_AllRoutesRegistered(t *testing.T) {
	router := buildHTTPRouter(newNoOpHTTPRouterDeps(), http.HandlerFunc(noOpHandler), "database")
	registeredRoutes := collectRegisteredRoutes(t, router)

	expectedRoutes := []struct {
		path            string
		expectedMethods []string
	}{
		{"/apis/v2/pipelines/upload", nil},
		{"/apis/v2/pipelines/upload_version", nil},
		{"/apis/v2/healthz", nil},
		{"/apis/v2/runs/{run_id}/nodes/{node_id}/log", []string{"GET"}},
		{"/apis/v2/runs/{run_id}/nodes/{node_id}/artifacts/{artifact_name}:read", []string{"GET"}},
		{"/metrics", nil},
	}

	for _, expectedRoute := range expectedRoutes {
		t.Run(expectedRoute.path, func(t *testing.T) {
			methods, exists := registeredRoutes[expectedRoute.path]
			assert.True(t, exists, "route %s should be registered", expectedRoute.path)
			if expectedRoute.expectedMethods != nil {
				assert.Equal(t, expectedRoute.expectedMethods, methods)
			}
		})
	}
}

func TestHealthzServedWhilePipelineRefBackfillIsRunning(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(viper.Reset)
	tlsFixture := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsFixture.Close)
	for _, tc := range []struct {
		scheme string
		config *tls.Config
		client *http.Client
	}{
		{"http", nil, &http.Client{}},
		{"https", tlsFixture.TLS.Clone(), tlsFixture.Client()},
	} {
		t.Run(tc.scheme, func(t *testing.T) {
			proxy := &http.Server{Addr: "127.0.0.1:0", Handler: buildHTTPRouter(newNoOpHTTPRouterDeps(), http.HandlerFunc(noOpHandler), "database")}
			started, release := make(chan string, 1), make(chan struct{})
			var workers sync.WaitGroup
			stopped := make(chan error, 1)
			go func() {
				stopped <- serveHTTPProxy(proxy, tc.config, "", "", func(listener net.Listener) {
					started <- listener.Addr().String()
					<-release
				}, &workers)
			}()
			t.Cleanup(func() {
				close(release)
				proxy.Close()
				assert.NoError(t, <-stopped)
				workers.Wait()
			})
			var addr string
			select {
			case addr = <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("backfill did not start")
			}
			tc.client.Timeout = 3 * time.Second
			resp, err := tc.client.Get(tc.scheme + "://" + addr + "/apis/v2/healthz")
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var health healthzResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&health))
			require.Equal(t, "database", health.PipelineStore)
		})
	}
}

func TestBuildHTTPRouter_HealthzResponses(t *testing.T) {
	tests := []struct {
		name          string
		path          string
		pipelineStore string
		commitSHA     string
		tagName       string
		multiUser     bool
		wantV2Store   bool
	}{

		{
			name:          "v2 healthz with database store",
			path:          "/apis/v2/healthz",
			pipelineStore: "database",
			commitSHA:     `sha-"db"`,
			tagName:       `tag-"db"`,
			multiUser:     false,
			wantV2Store:   true,
		},
		{
			name:          "v2 healthz with kubernetes store",
			path:          "/apis/v2/healthz",
			pipelineStore: "kubernetes",
			commitSHA:     `sha-"k8s"`,
			tagName:       `tag-"k8s"`,
			multiUser:     true,
			wantV2Store:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			viper.Set("COMMIT_SHA", tt.commitSHA)
			viper.Set("TAG_NAME", tt.tagName)
			viper.Set(common.MultiUserMode, fmt.Sprintf("%t", tt.multiUser))

			pipelineStore := tt.pipelineStore
			if pipelineStore == "" {
				pipelineStore = "database"
			}
			router := buildHTTPRouter(newNoOpHTTPRouterDeps(), http.HandlerFunc(noOpHandler), pipelineStore)

			request := httptest.NewRequest(http.MethodGet, tt.path, nil)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)

			assert.Equal(t, http.StatusOK, recorder.Code)
			var responseBody map[string]any
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &responseBody))
			assert.Equal(t, tt.commitSHA, responseBody["commit_sha"])
			assert.Equal(t, tt.tagName, responseBody["tag_name"])
			assert.Equal(t, tt.multiUser, responseBody["multi_user"])
			pipelineStoreValue, hasPipelineStore := responseBody["pipeline_store"]
			assert.Equal(t, tt.wantV2Store, hasPipelineStore)
			if tt.wantV2Store {
				assert.Equal(t, tt.pipelineStore, pipelineStoreValue)
			}
		})
	}
}

func TestBuildHTTPRouter_HandlersAreCalled(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		setHandler func(deps *HTTPRouterDeps, handler http.HandlerFunc)
	}{
		{"v2 upload pipeline", http.MethodPost, "/apis/v2/pipelines/upload",
			func(deps *HTTPRouterDeps, handler http.HandlerFunc) { deps.UploadPipeline = handler }},
		{"v2 upload pipeline version", http.MethodPost, "/apis/v2/pipelines/upload_version",
			func(deps *HTTPRouterDeps, handler http.HandlerFunc) { deps.UploadPipelineVersion = handler }},
		{"v2 run log", http.MethodGet, "/apis/v2/runs/run-123/nodes/node-456/log",
			func(deps *HTTPRouterDeps, handler http.HandlerFunc) { deps.ReadRunLog = handler }},
		{"v2 artifact read", http.MethodGet, "/apis/v2/runs/run-123/nodes/node-456/artifacts/my-artifact:read",
			func(deps *HTTPRouterDeps, handler http.HandlerFunc) { deps.ReadArtifact = handler }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handlerCalled := false
			instrumentedHandler := func(w http.ResponseWriter, r *http.Request) {
				handlerCalled = true
				w.WriteHeader(http.StatusOK)
			}

			handlerDeps := newNoOpHTTPRouterDeps()
			tt.setHandler(&handlerDeps, instrumentedHandler)

			router := buildHTTPRouter(handlerDeps, http.HandlerFunc(noOpHandler), "database")

			request := httptest.NewRequest(tt.method, tt.path, nil)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)

			assert.True(t, handlerCalled, "handler for %s should have been called", tt.path)
		})
	}
}

func TestBuildHTTPRouter_UnmatchedAPIsGoToGateway(t *testing.T) {
	gatewayHandlerCalled := false
	gatewayHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatewayHandlerCalled = true
		w.WriteHeader(http.StatusOK)
	})

	router := buildHTTPRouter(newNoOpHTTPRouterDeps(), gatewayHandler, "database")

	request := httptest.NewRequest(http.MethodGet, "/apis/v2/experiments", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	assert.True(t, gatewayHandlerCalled, "requests to /apis/ paths not matching explicit routes should reach the gRPC gateway handler")
}

func TestInitConfigRejectsInvalidServiceAccountAuthorizationMode(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Setenv(common.ServiceAccountAuthorizationMode, "audti")
	tempDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "config.json"), []byte(`{}`), 0600))
	original := *configPath
	*configPath = tempDir
	t.Cleanup(func() { *configPath = original })
	require.ErrorContains(t, initConfig(), "KFP_SECURITY_SERVICE_ACCOUNT_MODE must be enforce or audit")
}

func TestInitConfigRejectsInvalidWorkflowIdentityMode(t *testing.T) {
	viper.Reset()
	tempDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "config.json"), []byte(`{}`), 0600))
	originalConfigPath := *configPath
	*configPath = tempDir
	t.Cleanup(func() { *configPath = originalConfigPath; viper.Reset() })
	t.Setenv(common.WorkflowIdentityMode, "true")
	err := initConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), common.WorkflowIdentityMode)
}

func TestBuildHTTPRouter_UploadsRequirePOST(t *testing.T) {
	unexpected := func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("%s %s reached the upload handler or gateway", r.Method, r.URL.Path)
	}
	deps := newNoOpHTTPRouterDeps()
	deps.UploadPipeline, deps.UploadPipelineVersion = unexpected, unexpected
	router := buildHTTPRouter(deps, http.HandlerFunc(unexpected), "database")
	for _, prefix := range []string{canonicalAPIPath, legacyAPIPath} {
		for _, path := range []string{"/pipelines/upload", "/pipelines/upload_version"} {
			for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
				t.Run(method+" "+prefix+path, func(t *testing.T) {
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, httptest.NewRequest(method, prefix+path, nil))
					require.Equal(t, http.StatusMethodNotAllowed, recorder.Code)
					require.Equal(t, http.MethodPost, recorder.Header().Get("Allow"))
				})
			}
		}
	}
}

func TestBuildHTTPRouter_RunLogRequiresGET(t *testing.T) {
	deps := newNoOpHTTPRouterDeps()
	deps.ReadRunLog = func(http.ResponseWriter, *http.Request) { t.Error("POST reached run log streaming handler") }
	router := buildHTTPRouter(deps, http.NotFoundHandler(), "database")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/apis/v2/runs/run-id/nodes/node-id/log?follow=true", nil))
	assert.Equal(t, http.StatusNotFound, recorder.Code)
}

func TestServeHTTPProxy_ReportsListenFailure(t *testing.T) {
	var workers sync.WaitGroup
	t.Cleanup(workers.Wait)
	// Occupy a port so the proxy's listener cannot bind to it, as happens when
	// --httpPortFlag collides with another listener in the pod.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer occupied.Close()

	httpServer := &http.Server{Addr: occupied.Addr().String(), Handler: http.NotFoundHandler()}
	err = serveHTTPProxy(httpServer, nil, "", "", func(net.Listener) { t.Error("backfill started without a ready listener") }, &workers)
	require.Error(t, err, "a listener that failed to start must be reported so main can exit non-zero")
	assert.NotErrorIs(t, err, http.ErrServerClosed)
}

func TestServeHTTPProxy_ReportsTLSListenFailure(t *testing.T) {
	var workers sync.WaitGroup
	t.Cleanup(workers.Wait)
	httpServer := &http.Server{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler()}
	missing := filepath.Join(t.TempDir(), "missing")
	err := serveHTTPProxy(httpServer, &tls.Config{MinVersion: tls.VersionTLS12}, missing+".crt", missing+".key", func(net.Listener) { t.Error("backfill started without TLS") }, &workers)
	require.Error(t, err)
	assert.NotErrorIs(t, err, http.ErrServerClosed)
}

func TestServeHTTPProxy_CleanShutdownIsNotAnError(t *testing.T) {
	var workers sync.WaitGroup
	t.Cleanup(workers.Wait)
	httpServer := &http.Server{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler()}
	// Shutting down first makes ListenAndServe return ErrServerClosed at once,
	// which is the only stop reason that must not be treated as a failure.
	require.NoError(t, httpServer.Shutdown(context.Background()))
	assert.NoError(t, serveHTTPProxy(httpServer, nil, "", "", func(net.Listener) { t.Error("backfill started without a ready listener") }, &workers))
}
