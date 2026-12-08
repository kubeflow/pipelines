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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequireLoopbackListener(t *testing.T) {
	for _, address := range []string{"127.0.0.1:8888", "localhost:8888", "[::1]:8888", "127.0.0.2:0"} {
		require.NoError(t, requireLoopbackListener("httpPortFlag", address), address)
	}
	for _, address := range []string{":8888", "0.0.0.0:8888", "[::]:8888", "192.168.1.10:8888", "example.com:8888"} {
		require.ErrorContains(t, requireLoopbackListener("httpPortFlag", address), "beyond this host", address)
	}
	require.ErrorContains(t, requireLoopbackListener("httpPortFlag", "8888"), "is not a listen address")
}

func TestLoopbackRequestsOnly(t *testing.T) {
	served := 0
	guarded := loopbackRequestsOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { served++ }))
	send := func(host, origin string) int {
		request := httptest.NewRequest(http.MethodPost, "/apis/v2/runs", nil)
		request.Host = host
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		recorder := httptest.NewRecorder()
		guarded.ServeHTTP(recorder, request)
		return recorder.Code
	}

	// The SDK sends no Origin; the UI's pages are served on localhost.
	for _, allowed := range [][2]string{
		{"127.0.0.1:8888", ""},
		{"localhost:8888", ""},
		{"LOCALHOST:8888", ""},
		{"[::1]:8888", ""},
		{"localhost", ""},
		{"localhost:8888", "http://localhost:3000"},
		{"127.0.0.1:8888", "http://127.0.0.1:3000"},
	} {
		assert.Equal(t, http.StatusOK, send(allowed[0], allowed[1]), "%v", allowed)
	}
	assert.Equal(t, 7, served)

	for name, rejected := range map[string][2]string{
		"DNS rebinding":                {"attacker.example:8888", ""},
		"address of another interface": {"192.168.1.10:8888", ""},
		"lookalike host":               {"localhost.attacker.example:8888", ""},
		"page on another site":         {"localhost:8888", "https://attacker.example"},
		"lookalike origin":             {"localhost:8888", "http://localhost.attacker.example"},
		"opaque origin":                {"localhost:8888", "null"},
	} {
		assert.Equal(t, http.StatusForbidden, send(rejected[0], rejected[1]), name)
	}
	assert.Equal(t, 7, served, "a rejected request never reaches the API")
}
