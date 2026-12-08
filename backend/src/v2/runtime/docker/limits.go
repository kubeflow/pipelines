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

package docker

import (
	"fmt"
	"strconv"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/resolver"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Limits caps what a container may use. A zero field is no limit.
type Limits struct {
	// CPUs is the number of CPUs, as Docker's --cpus takes it: "0.5", "2".
	CPUs string
	// MemoryBytes is the memory limit in bytes.
	MemoryBytes int64
}

// limitsOf returns the limits a task asks for, in the units Docker uses.
//
// A task states them as Kubernetes quantities, such as "500m" CPUs or "1Gi"
// of memory, possibly through a parameter. Only limits are applied: a request
// reserves capacity on a cluster and has no meaning for a single container on
// one machine.
func limitsOf(executorInput *pipelinespec.ExecutorInput, resources *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec) (Limits, error) {
	var limits Limits
	// Pipelines compiled by older SDKs carry the deprecated number fields.
	cpu, err := quantity(executorInput, resources.GetResourceCpuLimit(), resources.GetCpuLimit(), "%v") //nolint:staticcheck
	if err != nil {
		return limits, fmt.Errorf("invalid CPU limit: %w", err)
	}
	if cpu != nil && cpu.MilliValue() > 0 {
		limits.CPUs = strconv.FormatFloat(float64(cpu.MilliValue())/1000, 'f', -1, 64)
	}
	memory, err := quantity(executorInput, resources.GetResourceMemoryLimit(), resources.GetMemoryLimit(), "%vG") //nolint:staticcheck
	if err != nil {
		return limits, fmt.Errorf("invalid memory limit: %w", err)
	}
	if memory != nil {
		limits.MemoryBytes = memory.Value()
	}
	return limits, nil
}

// quantity resolves a resource value given either as a string, which may
// refer to a parameter, or as the older number.
func quantity(executorInput *pipelinespec.ExecutorInput, text string, number float64, numberFormat string) (*resource.Quantity, error) {
	var resolved string
	switch {
	case text != "":
		var err error
		resolved, err = resolver.ResolveParameterOrPipelineChannel(text, executorInput)
		if err != nil {
			return nil, err
		}
	case number != 0:
		resolved = fmt.Sprintf(numberFormat, number)
	default:
		return nil, nil
	}
	parsed, err := resource.ParseQuantity(resolved)
	if err != nil {
		return nil, fmt.Errorf("%q is not a quantity such as 500m or 1Gi: %w", resolved, err)
	}
	return &parsed, nil
}
