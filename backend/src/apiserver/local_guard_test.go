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
	// The UI is served on port 3000 and proxies the API of port 8888.
	guarded := loopbackRequestsOnly(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { served++ }),
		[]string{"http://127.0.0.1:3000", "http://localhost:3000"},
	)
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

	// The SDK sends no Origin. A page sends its own: the UI's is listed, and
	// one that this server served itself is the server's.
	for _, allowed := range [][2]string{
		{"127.0.0.1:8888", ""},
		{"localhost:8888", ""},
		{"LOCALHOST:8888", ""},
		{"[::1]:8888", ""},
		{"localhost", ""},
		{"localhost:8888", "http://localhost:3000"},
		{"127.0.0.1:8888", "http://127.0.0.1:3000"},
		{"127.0.0.1:8888", "HTTP://LocalHost:3000"},
		{"localhost:8888", "http://localhost:8888"},
		{"[::1]:8888", "http://[::1]:8888"},
	} {
		assert.Equal(t, http.StatusOK, send(allowed[0], allowed[1]), "%v", allowed)
	}
	assert.Equal(t, 10, served)

	for name, rejected := range map[string][2]string{
		"DNS rebinding":                {"attacker.example:8888", ""},
		"address of another interface": {"192.168.1.10:8888", ""},
		"lookalike host":               {"localhost.attacker.example:8888", ""},
		"page on another site":         {"localhost:8888", "https://attacker.example"},
		"lookalike origin":             {"localhost:8888", "http://localhost.attacker.example"},
		"opaque origin":                {"localhost:8888", "null"},
		// Another application of this machine, or a page of one that an
		// attacker got a script into, is not the UI.
		"another local application":             {"localhost:8888", "http://localhost:8889"},
		"the UI's port under a name not listed": {"localhost:8888", "http://[::1]:3000"},
		"the UI's name over another scheme":     {"localhost:8888", "https://localhost:3000"},
	} {
		assert.Equal(t, http.StatusForbidden, send(rejected[0], rejected[1]), name)
	}
	assert.Equal(t, 10, served, "a rejected request never reaches the API")
}

func TestParseAllowedOrigins(t *testing.T) {
	origins, err := parseAllowedOrigins(" http://127.0.0.1:3000, HTTP://LocalHost:3000 ,")
	require.NoError(t, err)
	assert.Equal(t, []string{"http://127.0.0.1:3000", "http://localhost:3000"}, origins)

	origins, err = parseAllowedOrigins("")
	require.NoError(t, err)
	assert.Empty(t, origins)

	// A browser leaves the default port of the scheme out of the origin it
	// sends, so an origin that is listed with it is compared without.
	origins, err = parseAllowedOrigins("http://127.0.0.1:80,http://[::1]:80,https://localhost:443,http://localhost:8080,https://localhost:80")
	require.NoError(t, err)
	assert.Equal(t, []string{"http://127.0.0.1", "http://[::1]", "https://localhost", "http://localhost:8080", "https://localhost:80"}, origins)

	for name, invalid := range map[string]string{
		"a page on another machine": "https://kfp.example.com",
		"no scheme":                 "127.0.0.1:3000",
		"a path":                    "http://127.0.0.1:3000/pipeline",
		"another scheme":            "file://localhost",
	} {
		_, err := parseAllowedOrigins(invalid)
		require.ErrorContains(t, err, runtimeAllowedOrigins, name)
	}
}
