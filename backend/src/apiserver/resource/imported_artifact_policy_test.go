// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resource

import (
	"errors"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/stretchr/testify/require"
)

func TestImportedArtifactKeyPolicy(t *testing.T) {
	run := &model.Run{Namespace: "tenant-a"}
	grants := `{"tenant-a":[{"bucket":"mlpipeline","prefix":"legacy-a/"}],"tenant-b":[{"bucket":"mlpipeline","prefix":"legacy-b/"}]}`
	for _, tc := range []struct {
		name, key, bucket, grants string
		allowed                   bool
	}{
		{"canonical key", "private-artifacts/tenant-a/run/pod/output", "mlpipeline", "", true},
		{"foreign canonical key", "private-artifacts/tenant-b/run/pod/output", "mlpipeline", "", false},
		{"foreign prefix with matching start", "private-artifacts/tenant-a-other/output", "mlpipeline", "", false},
		{"flat custom root", "legacy-a/run/output", "mlpipeline", grants, true},
		{"nested roots for one namespace", "legacy-a/run/output", "mlpipeline", `{"tenant-a":[{"bucket":"mlpipeline","prefix":"legacy-a/"},{"bucket":"mlpipeline","prefix":"legacy-a/run/"}]}`, true},
		{"foreign custom root", "legacy-b/run/output", "mlpipeline", grants, false},
		{"wrong bucket", "legacy-a/run/output", "other-bucket", grants, false},
		{"overlapping roots", "legacy-a/run/output", "mlpipeline", `{"tenant-a":[{"bucket":"mlpipeline","prefix":"legacy-a/"}],"tenant-b":[{"bucket":"mlpipeline","prefix":"legacy-a/run/"}]}`, false},
		{"foreign canonical grant", "private-artifacts/tenant-b/run/output", "mlpipeline", `{"tenant-a":[{"bucket":"mlpipeline","prefix":"private-artifacts/tenant-b/"}]}`, false},
		{"broad canonical grant", "private-artifacts/tenant-b/run/output", "mlpipeline", `{"tenant-a":[{"bucket":"mlpipeline","prefix":"private-artifacts/"}]}`, false},
		{"traversal", "legacy-a/../tenant-b/output", "mlpipeline", grants, false},
		{"encoded separator", "legacy-a/%2e%2e/tenant-b/output", "mlpipeline", grants, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := importedArtifactKeyPolicy(run, tc.key, tc.bucket, tc.grants)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrImportedArtifactKeyUnauthorized)
				require.True(t, errors.Is(err, ErrImportedArtifactKeyUnauthorized))
			}
		})
	}
}
