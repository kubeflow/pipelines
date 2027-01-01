// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package plugins

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTaskInfoHasDriverRetryGeneration(t *testing.T) {
	assert.False(t, (*TaskInfo)(nil).HasDriverRetryGeneration(), "a nil TaskInfo reports no generation")

	// nil means the driver has no live generation to report. It must not be
	// confused with generation 0, which is a real first-attempt generation.
	assert.False(t, (&TaskInfo{}).HasDriverRetryGeneration())

	zero := int64(0)
	assert.True(t, (&TaskInfo{DriverRetryGeneration: &zero}).HasDriverRetryGeneration())

	generation := int64(3)
	assert.True(t, (&TaskInfo{DriverRetryGeneration: &generation}).HasDriverRetryGeneration())
}
