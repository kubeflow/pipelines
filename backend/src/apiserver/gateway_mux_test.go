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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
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
