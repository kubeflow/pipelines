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
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
)

type trackedPipelineResponseBody struct {
	io.Reader
	closed bool
}

func (body *trackedPipelineResponseBody) Close() error {
	body.closed = true
	return nil
}

type pipelineResponseTransport struct {
	body *trackedPipelineResponseBody
}

func (transport pipelineResponseTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusNotFound,
		Status:     "404 Not Found",
		Body:       transport.body,
		Header:     make(http.Header),
		Request:    request,
	}, nil
}

func TestPipelineSpecResponseBodyClosedOnError(t *testing.T) {
	const specURL = "https://example.com/pipeline.yaml"
	for _, test := range []struct {
		name  string
		fetch func(*BasePipelineServer) error
	}{
		{
			name: "create pipeline and version",
			fetch: func(server *BasePipelineServer) error {
				_, _, err := server.createPipelineAndPipelineVersion(context.Background(), &model.Pipeline{Name: "test"}, specURL, nil)
				return err
			},
		},
		{
			name: "create version",
			fetch: func(server *BasePipelineServer) error {
				_, err := server.createPipelineVersion(context.Background(), &model.PipelineVersion{
					Name: "test", PipelineId: "pipeline-id", PipelineSpecURI: model.LargeText(specURL),
				})
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := &trackedPipelineResponseBody{Reader: strings.NewReader("not found")}
			server := &BasePipelineServer{
				resourceManager: new(resource.ResourceManager),
				httpClient:      &http.Client{Transport: pipelineResponseTransport{body: body}},
			}
			if err := test.fetch(server); err == nil {
				t.Fatal("expected an error for a 404 response")
			}
			if !body.closed {
				t.Error("response body was not closed")
			}
		})
	}
}
