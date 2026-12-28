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

package executors

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCapabilities(t *testing.T) {
	for _, executorType := range Types() {
		capabilities, err := Capabilities(executorType)
		require.NoError(t, err, executorType)
		require.NoError(t, capabilities.Validate(), executorType)
	}

	docker, err := Capabilities("docker")
	require.NoError(t, err)
	assert.True(t, docker.SupportsContainers)
	assert.True(t, docker.SupportsResourceLimits)

	subprocess, err := Capabilities("subprocess")
	require.NoError(t, err)
	assert.False(t, subprocess.SupportsContainers)
	assert.False(t, subprocess.SupportsResourceLimits)

	_, err = Capabilities("kubernetes")
	require.ErrorContains(t, err, `"kubernetes" is not a supported executor; use one of: docker, subprocess`)
}
