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
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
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
	calls  int
}

func (s *gatewayStatusServer) CreateRun(_ context.Context, req *apiv2.CreateRunRequest) (*apiv2.Run, error) {
	s.calls++
	return &apiv2.Run{
		DisplayName:    req.GetRun().GetDisplayName(),
		PipelineSource: req.GetRun().GetPipelineSource(),
		Error:          &statuspb.Status{Code: 3, Message: "example", Details: []*anypb.Any{s.detail}},
	}, nil
}

func TestGatewayStatusDetailsAreResponseOnly(t *testing.T) {
	detail, err := anypb.New(&errdetails.ErrorInfo{Reason: "EXAMPLE"})
	require.NoError(t, err)
	srv := &gatewayStatusServer{detail: detail}
	marshaler := common.CustomMarshaler()
	mux := newGatewayMux(runtime.DefaultHeaderMatcher, marshaler)
	require.NoError(t, apiv2.RegisterRunServiceHandlerServer(t.Context(), mux, srv))
	router := buildHTTPRouter(newNoOpHTTPRouterDeps(), mux, "database")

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
			require.True(t, proto.Equal(detail, run.GetError().GetDetails()[0]))

			calls := srv.calls
			require.Equal(t, http.StatusBadRequest, create(w.Body.String()).Code)
			require.Equal(t, calls, srv.calls)
			require.Error(t, marshaler.Unmarshal(w.Body.Bytes(), new(apiv2.Run)))
		})
	}
}
