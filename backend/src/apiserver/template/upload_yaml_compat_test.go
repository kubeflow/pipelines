// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package template

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

const (
	uploadHeader            = "schemaVersion: 2.1.0\npipelineInfo: {name: demo}\nroot: {}\n"
	taggedKeyDeployment     = "deploymentSpec: {a: &x {!!binary a2V5: value}, b: *x}"
	taggedKeyListDeployment = "deployment_spec: {a: &x [{nested: {!!binary a2V5: value}}], b: *x}"
)

func TestUploadYAMLTaggedKeys(t *testing.T) {
	for _, tc := range []struct{ name, deployment string }{
		{"map", taggedKeyDeployment},
		{"list", taggedKeyListDeployment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fields map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(uploadHeader+tc.deployment), &fields))

			// The original JSON path rejects these maps with nojsonv2 and accepts
			// them with jsonv2. The alias optimization must follow the active reader.
			want := parsePipelineSpec(fields, false)
			got := parsePipelineSpec(fields, true)
			require.True(t, proto.Equal(want, got), "alias handling changed the JSON reader's result")

			// Check fallback even when both paths accept the same input.
			typed, deployment := splitYAMLDeployment(fields)
			require.Nil(t, deployment)
			require.Equal(t, fields, typed)
		})
	}
}
