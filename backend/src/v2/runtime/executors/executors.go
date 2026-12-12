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

// Package executors lists the workload executors built into the KFP runtime.
package executors

import (
	"fmt"
	"strings"

	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/docker"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/subprocess"
)

// capabilities are what each built-in executor supports, by its type.
var capabilities = map[string]func() runtime.ExecutorCapabilities{
	docker.ExecutorType:     docker.Capabilities,
	subprocess.ExecutorType: subprocess.Capabilities,
}

// Types returns the types of the built-in executors.
func Types() []string {
	return []string{docker.ExecutorType, subprocess.ExecutorType}
}

// Capabilities returns what the executor of the given type supports, without
// creating one. A pipeline is checked against them when a run is submitted,
// which is before any executor is involved.
func Capabilities(executorType string) (runtime.ExecutorCapabilities, error) {
	declare, ok := capabilities[executorType]
	if !ok {
		return runtime.ExecutorCapabilities{}, fmt.Errorf("%q is not a supported executor; use one of: %s", executorType, strings.Join(Types(), ", "))
	}
	return declare(), nil
}
