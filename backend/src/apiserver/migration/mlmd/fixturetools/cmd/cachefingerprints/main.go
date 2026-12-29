// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Command cachefingerprints verifies captured fingerprints for fixture generation.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type request struct {
	Captured     string
	PipelineName string
	Legacy       json.RawMessage
	Native       json.RawMessage
	Outputs      json.RawMessage
	Container    json.RawMessage
}

func (r request) fingerprint() (string, error) {
	var legacy, native pipelinespec.ExecutorInput
	var outputs pipelinespec.ComponentOutputsSpec
	var container pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
	for _, input := range []struct {
		raw    json.RawMessage
		target proto.Message
	}{
		{r.Legacy, &legacy}, {r.Native, &native}, {r.Outputs, &outputs}, {r.Container, &container},
	} {
		if err := protojson.Unmarshal(input.raw, input.target); err != nil {
			return "", err
		}
	}
	fingerprint, _, err := mlmd.VerifyCacheFingerprint(
		r.Captured, r.PipelineName, &legacy, &native, &outputs, &container, nil, nil,
	)
	return fingerprint, err
}

func run() error {
	var requests []request
	if err := json.NewDecoder(os.Stdin).Decode(&requests); err != nil {
		return err
	}
	fingerprints := make([]string, 0, len(requests))
	for index, request := range requests {
		fingerprint, err := request.fingerprint()
		if err != nil {
			return fmt.Errorf("cache fingerprint request %d: %w", index, err)
		}
		fingerprints = append(fingerprints, fingerprint)
	}
	return json.NewEncoder(os.Stdout).Encode(fingerprints)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
