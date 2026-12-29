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

// Package mlmd supports migration from ML Metadata to native Kubeflow Pipelines storage.
package mlmd

import (
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/cacheutils"
)

// VerifyCacheFingerprint checks the captured 2.18 hash before deriving a native key.
// legacy and native carry the respective resolved artifact identities.
func VerifyCacheFingerprint(
	captured, pipelineName string,
	legacy, native *pipelinespec.ExecutorInput,
	outputs *pipelinespec.ComponentOutputsSpec,
	container *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec,
	legacyPVCs, nativePVCs []string,
) (nativeFingerprint string, matched bool, err error) {
	legacyFingerprint, err := cacheutils.AutomaticFingerprint(legacy, outputs, container, legacyPVCs, nil)
	if err != nil || legacyFingerprint != captured {
		return "", false, err
	}
	nativeFingerprint, err = cacheutils.AutomaticFingerprint(native, outputs, container, nativePVCs, &pipelineName)
	return nativeFingerprint, true, err
}
