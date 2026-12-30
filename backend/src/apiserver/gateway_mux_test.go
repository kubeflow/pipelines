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

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	openapi "github.com/go-openapi/runtime"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	runclient "github.com/kubeflow/pipelines/backend/api/v2/go_http_client/run_client"
	runservice "github.com/kubeflow/pipelines/backend/api/v2/go_http_client/run_client/run_service"
	runmodel "github.com/kubeflow/pipelines/backend/api/v2/go_http_client/run_model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
)

func TestGatewayPreservesHTTPMethod(t *testing.T) {
	mux := newGatewayMux(runtime.DefaultHeaderMatcher, &runtime.JSONPb{})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		err := mux.HandlePath(method, "/test", func(w http.ResponseWriter, _ *http.Request, _ map[string]string) {
			w.Header().Set("Handled-By", method)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/test", nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-HTTP-Method-Override", http.MethodGet)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	if got := response.Header().Get("Handled-By"); got != http.MethodPost {
		t.Fatalf("expected POST handler, got %q", got)
	}
}

func TestGatewayRejectsMethodMismatch(t *testing.T) {
	mux := newGatewayMux(runtime.DefaultHeaderMatcher, &runtime.JSONPb{})
	err := mux.HandlePath(http.MethodGet, "/read", func(http.ResponseWriter, *http.Request, map[string]string) {
		t.Error("unexpected GET handler invocation")
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, override := range []string{"", http.MethodPatch} {
		req := httptest.NewRequest(http.MethodPost, "/read", nil)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if override != "" {
			req.Header.Set("X-HTTP-Method-Override", override)
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		if response.Code != http.StatusNotImplemented {
			t.Errorf("expected method mismatch rejection, got %d", response.Code)
		}
	}
}

type gatewayStatusServer struct {
	apiv2.UnimplementedRunServiceServer
	detail *anypb.Any
	calls  atomic.Int32
}

func (s *gatewayStatusServer) CreateRun(_ context.Context, req *apiv2.CreateRunRequest) (*apiv2.Run, error) {
	s.calls.Add(1)
	run := proto.CloneOf(req.GetRun())
	status := &statuspb.Status{Code: 3, Message: "example", Details: []*anypb.Any{s.detail}}
	run.Error = status
	run.StateHistory = []*apiv2.RuntimeStatus{{Error: status}}
	run.Tasks = []*apiv2.PipelineTask{{StateHistory: []*apiv2.PipelineTask_TaskStatus{{Error: status}}}}
	return run, nil
}

func (s *gatewayStatusServer) CreateTask(_ context.Context, req *apiv2.CreateTaskRequest) (*apiv2.PipelineTask, error) {
	return req.GetTask(), nil
}

func (s *gatewayStatusServer) UpdateTask(_ context.Context, req *apiv2.UpdateTaskRequest) (*apiv2.PipelineTask, error) {
	return req.GetTask(), nil
}

func (s *gatewayStatusServer) UpdateTasksBulk(_ context.Context, req *apiv2.UpdateTasksBulkRequest) (*apiv2.UpdateTasksBulkResponse, error) {
	return &apiv2.UpdateTasksBulkResponse{Tasks: req.GetTasks()}, nil
}

func newGatewayStatusRouter(t *testing.T) (*gatewayStatusServer, http.Handler) {
	t.Helper()
	detail, err := anypb.New(&errdetails.ErrorInfo{Reason: "EXAMPLE"})
	require.NoError(t, err)
	srv := &gatewayStatusServer{detail: detail}
	mux := newGatewayMux(runtime.DefaultHeaderMatcher, common.CustomMarshaler())
	require.NoError(t, apiv2.RegisterRunServiceHandlerServer(t.Context(), mux, srv))
	return srv, buildHTTPRouter(newNoOpHTTPRouterDeps(), mux, "database")
}

func TestGatewayStatusDetailsAreResponseOnly(t *testing.T) {
	srv, router := newGatewayStatusRouter(t)
	for _, prefix := range []string{canonicalAPIPath, legacyAPIPath} {
		t.Run(strings.TrimPrefix(prefix, "/apis/"), func(t *testing.T) {
			create := func(body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, prefix+"/runs", strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				return w
			}
			// An @type key in the untyped pipeline spec is ordinary user data.
			w := create(`{"display_name":"demo","pipeline_spec":{"@type":"label"},"error":{"code":3,"message":"example"}}`)
			require.Equal(t, http.StatusOK, w.Code)
			var run apiv2.Run
			require.NoError(t, protojson.Unmarshal(w.Body.Bytes(), &run))
			require.Equal(t, "demo", run.GetDisplayName())
			require.Equal(t, "label", run.GetPipelineSpec().GetFields()["@type"].GetStringValue())
			require.Len(t, run.GetError().GetDetails(), 1)
			require.True(t, proto.Equal(srv.detail, run.GetError().GetDetails()[0]))

			calls := srv.calls.Load()
			require.Equal(t, http.StatusBadRequest, create(w.Body.String()).Code)
			require.Equal(t, calls, srv.calls.Load())
			require.Error(t, common.CustomMarshaler().Unmarshal(w.Body.Bytes(), new(apiv2.Run)))
		})
	}
}

// Exercise the generated OpenAPI client's JSON encoding, including nullable
// lists, and the documented migration for clients that copy an existing run.
func TestGatewayGeneratedClientCopiesRunInputs(t *testing.T) {
	srv, router := newGatewayStatusRouter(t)
	server := httptest.NewServer(router)
	defer server.Close()
	cfg := runclient.DefaultTransportConfig().
		WithHost(strings.TrimPrefix(server.URL, "http://")).
		WithSchemes([]string{"http"})
	client := runclient.NewHTTPClientWithConfig(nil, cfg)

	for _, prefix := range []string{canonicalAPIPath, legacyAPIPath} {
		t.Run(strings.TrimPrefix(prefix, "/apis/"), func(t *testing.T) {
			create := func(run *runmodel.V2Run) (*runservice.RunServiceCreateRunOK, error) {
				params := runservice.NewRunServiceCreateRunParams().WithRun(run).WithHTTPClient(server.Client())
				return client.RunService.RunServiceCreateRunContext(t.Context(), params, nil, func(op *openapi.ClientOperation) {
					// The generated client defaults to v2. Exercise the legacy alias with the same codec.
					if prefix == legacyAPIPath {
						op.PathPattern = legacyAPIPath + "/runs"
					}
				})
			}
			input := &runmodel.V2Run{
				DisplayName:   "original",
				PipelineSpec:  map[string]any{"@type": "label"},
				RuntimeConfig: &runmodel.V2RuntimeConfig{Parameters: map[string]any{"config": map[string]any{"@type": "user data"}}},
				PluginsInput: map[string]any{
					"mlflow":  map[string]any{"disabled": true},
					"example": map[string]any{"@type": "plugin data"},
				},
			}
			result, err := create(input)
			require.NoError(t, err)
			run := result.Payload
			require.NotNil(t, run.Error)
			require.Len(t, run.Error.Details, 1)
			require.Equal(t, srv.detail.GetTypeUrl(), run.Error.Details[0].AtType)
			require.Len(t, run.StateHistory, 1)
			require.Len(t, run.Tasks, 1)
			calls := srv.calls.Load()
			for name, replay := range map[string]*runmodel.V2Run{
				"error":        {Error: run.Error},
				"run history":  {StateHistory: run.StateHistory},
				"task history": {Tasks: run.Tasks},
			} {
				t.Run(name, func(t *testing.T) {
					replay.DisplayName = input.DisplayName
					replay.PipelineSpec = input.PipelineSpec
					_, err := create(replay)
					var rejected *runservice.RunServiceCreateRunDefault
					require.ErrorAs(t, err, &rejected)
					require.Equal(t, http.StatusBadRequest, rejected.Code())
				})
			}
			require.Equal(t, calls, srv.calls.Load())

			run.DisplayName = "copy"
			run.Error, run.StateHistory, run.Tasks = nil, nil, nil
			copied, err := create(run)
			require.NoError(t, err)
			require.Equal(t, "copy", copied.Payload.DisplayName)
			require.Equal(t, input.PipelineSpec, copied.Payload.PipelineSpec)
			require.Equal(t, input.RuntimeConfig, copied.Payload.RuntimeConfig)
			require.Equal(t, input.PluginsInput, copied.Payload.PluginsInput)
			require.Equal(t, calls+1, srv.calls.Load())
		})
	}
}

// Task writers can retain state history, including error codes and messages,
// by omitting the typed details within each status.
func TestGatewayTaskWritesPreservePlainStatus(t *testing.T) {
	_, router := newGatewayStatusRouter(t)
	const plain = `{"code":3,"message":"example"}`
	const typed = `{"code":3,"message":"example","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"EXAMPLE"}]}`
	const task = `{"state_history":[{"state":"FAILED","error":` + plain + `}]}`
	for _, prefix := range []string{canonicalAPIPath, legacyAPIPath} {
		for _, tc := range []struct{ method, path, body string }{
			{http.MethodPost, "/runs/r/tasks", task},
			{http.MethodPatch, "/runs/r/tasks/t", task},
			{http.MethodPost, "/runs/r/tasks:batchUpdate", `{"tasks":{"t":` + task + `}}`},
		} {
			t.Run(tc.method+" "+prefix+tc.path, func(t *testing.T) {
				send := func(body string) *httptest.ResponseRecorder {
					req := httptest.NewRequest(tc.method, prefix+tc.path, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					router.ServeHTTP(w, req)
					return w
				}
				w := send(tc.body)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.JSONEq(t, tc.body, w.Body.String())
				require.Equal(t, http.StatusBadRequest, send(strings.Replace(tc.body, plain, typed, 1)).Code)
			})
		}
	}
}
