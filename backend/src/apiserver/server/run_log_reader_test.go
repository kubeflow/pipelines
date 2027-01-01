// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Output must reach the client while the task still runs.
func TestReadRunLog_StreamsFromAReader(t *testing.T) {
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	logs := NewRunLogServer(resource.NewLogResourceManager(clients, nil, nil, nil))
	release := make(chan struct{})
	logs.ReadFrom(func(_ context.Context, runID, taskID string, follow bool, destination io.Writer) error {
		if taskID != "running" {
			return fmt.Errorf("%w: not running", resource.ErrLogSourceUnavailable)
		}
		fmt.Fprintf(destination, "%s follow=%t\n", runID, follow)
		<-release
		_, err := io.WriteString(destination, "last\n")
		return err
	})
	router := mux.NewRouter()
	router.HandleFunc("/runs/{run_id}/nodes/{node_id}/log", logs.ReadRunLog)
	server := httptest.NewServer(router)
	defer server.Close()

	response, err := server.Client().Get(server.URL + "/runs/" + run.UUID + "/nodes/running/log?follow=true")
	require.NoError(t, err)
	defer response.Body.Close()
	lines := bufio.NewScanner(response.Body)
	require.True(t, lines.Scan())
	assert.Equal(t, run.UUID+" follow=true", lines.Text())
	close(release)
	require.True(t, lines.Scan())
	assert.Equal(t, "last", lines.Text())

	for _, query := range []string{"finished/log?follow=true", "running/log?archive_context=true"} {
		response, err := server.Client().Get(server.URL + "/runs/" + run.UUID + "/nodes/" + query)
		require.NoError(t, err)
		response.Body.Close()
		assert.Equal(t, http.StatusNotFound, response.StatusCode, query)
		assert.Equal(t, "unavailable", response.Header.Get("X-KFP-Log-Source"), query)
	}
}
