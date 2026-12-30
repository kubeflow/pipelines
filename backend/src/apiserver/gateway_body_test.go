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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
)

func requestMarshaler() runtime.Marshaler {
	mux := newGatewayMux(runtime.DefaultHeaderMatcher, common.CustomMarshaler())
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("Content-Type", "application/json")
	inbound, _ := runtime.MarshalerForRequest(mux, req)
	return inbound
}

func runRequestBody(size int) string {
	return `{"display_name":"demo","pipeline_spec":{"pipelineInfo":{"name":"test"},"root":{"dag":{"tasks":{}}},"description":"` + strings.Repeat("p", size) + `"},"runtime_config":{"parameters":{"count":12}}}`
}

// Generated handlers pass a message directly or the address of a message
// field, such as CreateRunRequest.Run, which may still be nil.
var gatewayRunTargets = []struct {
	name      string
	newTarget func() any
}{
	{"direct", func() any { return new(apiv2.Run) }},
	{"field", func() any { return new(*apiv2.Run) }},
}

func TestGatewayBodyAllocations(t *testing.T) {
	// AllocsPerRun rounds down to whole allocations. Measure a batch so
	// variation in decoder pool reuse cannot mask one saved copy per request.
	const batch = 32
	body := runRequestBody(1024)
	for _, target := range gatewayRunTargets {
		t.Run(target.name, func(t *testing.T) {
			allocs := func(m runtime.Marshaler) float64 {
				return testing.AllocsPerRun(32, func() {
					for range batch {
						if err := m.NewDecoder(strings.NewReader(body)).Decode(target.newTarget()); err != nil {
							t.Fatal(err)
						}
					}
				})
			}
			old, got := allocs(common.CustomMarshaler()), allocs(requestMarshaler())
			require.GreaterOrEqual(t, old-got, float64(batch)/2, "expected to avoid a second JSON allocation per request")
		})
	}
}

type gatewayBodyServer struct {
	apiv2.UnimplementedRunServiceServer
	apiv2.UnimplementedRecurringRunServiceServer
	size   int
	called int
}

func (s *gatewayBodyServer) CreateRun(_ context.Context, req *apiv2.CreateRunRequest) (*apiv2.Run, error) {
	s.size = len(req.GetRun().GetPipelineSpec().GetFields()["description"].GetStringValue())
	s.called++
	return &apiv2.Run{RunId: "run"}, nil
}

func (s *gatewayBodyServer) CreateRecurringRun(_ context.Context, req *apiv2.CreateRecurringRunRequest) (*apiv2.RecurringRun, error) {
	s.size = len(req.GetRecurringRun().GetPipelineSpec().GetFields()["description"].GetStringValue())
	s.called++
	return &apiv2.RecurringRun{RecurringRunId: "job"}, nil
}

func TestGatewayBodyCreateRoutes(t *testing.T) {
	mux := newGatewayMux(runtime.DefaultHeaderMatcher, common.CustomMarshaler())
	srv := new(gatewayBodyServer)
	require.NoError(t, apiv2.RegisterRunServiceHandlerServer(t.Context(), mux, srv))
	require.NoError(t, apiv2.RegisterRecurringRunServiceHandlerServer(t.Context(), mux, srv))
	router := buildHTTPRouter(newNoOpHTTPRouterDeps(), mux, "database")
	const size = 1 << 20
	for _, route := range []string{"/apis/v2/runs", "/apis/v2/recurringruns", "/apis/v2beta1/runs", "/apis/v2beta1/recurringruns"} {
		for _, tc := range []struct {
			body   string
			status int
		}{
			{runRequestBody(size), http.StatusOK},
			{runRequestBody(16) + " {}", http.StatusBadRequest},
			{`{"unexpected":true}`, http.StatusBadRequest},
			{`{"displayName":"x","display_name":"y"}`, http.StatusBadRequest},
			{`{"pipeline_spec":`, http.StatusBadRequest},
		} {
			before := srv.called
			req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = -1
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, "%s: %s", route, w.Body.String())
			if tc.status == http.StatusOK {
				require.Equal(t, before+1, srv.called)
				require.Equal(t, size, srv.size)
			} else {
				require.Equal(t, before, srv.called)
			}
		}
	}
}

func TestGatewayBodyDecoderParity(t *testing.T) {
	for _, input := range []string{"", "null", "  ", `{"displayName":"test"}`, `{"display_name":"a","display_name":"b"}`, `{"unknown":1}`, `{"run_id":`} {
		var want, got *apiv2.Run
		expected := common.CustomMarshaler().NewDecoder(strings.NewReader(input)).Decode(&want)
		err := requestMarshaler().NewDecoder(strings.NewReader(input)).Decode(&got)
		if expected != nil {
			require.EqualError(t, err, expected.Error())
		} else {
			require.NoError(t, err)
		}
		require.True(t, proto.Equal(want, got))
	}
}

func TestGatewayBodyDecoderBufferReuse(t *testing.T) {
	// Keep the remaining values out of the first read so decoding them
	// refills the buffer that held the first message.
	const tail = ` 32 {"display_name":"second"}`
	rest := strings.NewReader(tail)
	stream := requestMarshaler().NewDecoder(io.MultiReader(
		strings.NewReader(`{"display_name":"first"}`), rest,
	))
	var first, second apiv2.Run
	var count int
	require.NoError(t, stream.Decode(&first))
	require.Equal(t, "first", first.GetDisplayName())
	require.Equal(t, len(tail), rest.Len())
	require.NoError(t, stream.Decode(&count))
	require.NoError(t, stream.Decode(&second))
	require.Equal(t, "first", first.GetDisplayName())
	require.Equal(t, 32, count)
	require.Equal(t, "second", second.GetDisplayName())
	checker, ok := stream.(interface{ Token() (json.Token, error) })
	require.True(t, ok)
	_, err := checker.Token()
	require.ErrorIs(t, err, io.EOF)
}

func TestGatewayBodyUnmarshalOptions(t *testing.T) {
	custom := common.CustomMarshaler()
	custom.DiscardUnknown = true
	mux := newGatewayMux(runtime.DefaultHeaderMatcher, custom)
	m, _ := runtime.MarshalerForRequest(mux, httptest.NewRequest("POST", "/", nil))
	var value apiv2.Run
	run := &value
	decoder := m.NewDecoder(strings.NewReader(`{"displayName":"updated","unused":true}`))
	require.NoError(t, decoder.Decode(&run))
	require.Same(t, &value, run)
	require.Equal(t, "updated", run.GetDisplayName())
}

func TestGatewayBodyCustomMarshaler(t *testing.T) {
	custom := new(runtime.JSONBuiltin)
	mux := newGatewayMux(runtime.DefaultHeaderMatcher, custom)
	inbound, outbound := runtime.MarshalerForRequest(mux, httptest.NewRequest(http.MethodPost, "/", nil))
	require.Same(t, custom, inbound)
	require.Same(t, custom, outbound)
}

func BenchmarkGatewayBody(b *testing.B) {
	for _, tc := range []struct {
		label string
		size  int
	}{{"small", 128}, {"inline_1MiB", 1 << 20}} {
		data := runRequestBody(tc.size)
		m := requestMarshaler()
		for _, target := range gatewayRunTargets {
			b.Run(tc.label+"/"+target.name, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(data)))
				for b.Loop() {
					if err := m.NewDecoder(strings.NewReader(data)).Decode(target.newTarget()); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
