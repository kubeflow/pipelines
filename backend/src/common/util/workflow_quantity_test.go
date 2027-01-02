// Copyright 2027 The Kubeflow Authors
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

package util

import (
	"encoding/json"
	"testing"

	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

func workflowWithCPURequest(cpu string) []byte {
	return []byte(`{"spec":{"templates":[{"container":{"resources":{"requests":{"cpu":"` + cpu + `"}}}}]}}`)
}

func TestWorkflowQuantityScale(t *testing.T) {
	// Both requests round up to one nano. Decoding should cost about the
	// same regardless of how many decimal places the exponent represents.
	allocs := func(cpu string) float64 {
		input := workflowWithCPURequest(cpu)
		wf, err := NewWorkflowFromBytesJSON(input)
		require.NoError(t, err)
		got := wf.Spec.Templates[0].Container.Resources.Requests.Cpu()
		require.True(t, got.Equal(resource.MustParse("1n")), "got %s", got)
		return testing.AllocsPerRun(50, func() {
			if _, err := NewWorkflowFromBytesJSON(input); err != nil {
				t.Fatal(err)
			}
		})
	}

	near := allocs("1e-12")
	far := allocs("1e-4096")
	require.LessOrEqual(t, far, near+2, "allocations grew with the exponent (%.0f to %.0f)", near, far)
}

func TestWorkflowQuantityRoundTrip(t *testing.T) {
	const spec = `{
		"entrypoint":"train",
		"templates":[{"name":"train","container":{
			"image":"example","args":["1e-12"],
			"resources":{
				"requests":{"cpu":"1e-12","memory":"1.5Gi"},
				"limits":{"cpu":"1250m","memory":"2Gi"}
			}
		}}],
		"volumeClaimTemplates":[{"spec":{"resources":{"requests":{"storage":"2e9"}}}}]
	}`
	const manifest = `{"kind":"Workflow","spec":` + spec + `}`
	var legacySpec map[string]any
	require.NoError(t, json.Unmarshal([]byte(spec), &legacySpec))
	document, err := yaml.JSONToYAML([]byte(manifest))
	require.NoError(t, err)

	check := func(t *testing.T, execution ExecutionSpec) {
		t.Helper()
		restored, err := NewWorkflowFromBytesJSON([]byte(execution.ToStringForStore()))
		require.NoError(t, err)
		container := restored.Spec.Templates[0].Container
		require.Equal(t, []string{"1e-12"}, container.Args)
		require.True(t, container.Resources.Requests.Cpu().Equal(resource.MustParse("1n")))
		require.True(t, container.Resources.Requests.Memory().Equal(resource.MustParse("1536Mi")))
		require.True(t, container.Resources.Limits.Cpu().Equal(resource.MustParse("1.25")))
		require.True(t, container.Resources.Limits.Memory().Equal(resource.MustParse("2Gi")))
		storage := restored.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage()
		require.True(t, storage.Equal(resource.MustParse("2G")))
	}
	t.Run("YAML", func(t *testing.T) {
		wf, err := NewWorkflowFromBytes(document)
		require.NoError(t, err)
		check(t, wf)
	})
	for name, input := range map[string]any{"workflow": manifest, "spec": spec, "legacy object": legacySpec} {
		t.Run(name, func(t *testing.T) {
			wf, err := ScheduleSpecToExecutionSpec(ArgoWorkflow, &swfapi.WorkflowResource{Spec: input})
			require.NoError(t, err)
			check(t, wf)
		})
	}
}

func BenchmarkWorkflowQuantity(b *testing.B) {
	for _, cpu := range []string{"250m", "1e-12", "1e-4096"} {
		b.Run(cpu, func(b *testing.B) {
			input := workflowWithCPURequest(cpu)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := NewWorkflowFromBytesJSON(input); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
