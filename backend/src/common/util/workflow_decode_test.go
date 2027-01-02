// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"encoding/json"
	"fmt"
	"testing"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	kjson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/yaml"
)

func workflowDecodeFixture(tb testing.TB, depth, width int) []byte {
	tb.Helper()
	leaf := workflowapi.Template{Container: &corev1.Container{Image: "busybox", Command: []string{"echo"}, Args: []string{"hello"}}}
	for i := 0; i < depth; i++ {
		child := leaf
		count := 1
		if i == depth-1 {
			count = width
		}
		steps := make([]workflowapi.WorkflowStep, count)
		for j := range steps {
			steps[j] = workflowapi.WorkflowStep{Name: fmt.Sprintf("process-%d", j), Inline: &child}
		}
		leaf = workflowapi.Template{Steps: []workflowapi.ParallelSteps{{Steps: steps}}}
	}
	leaf.Name = "main"
	wf := &workflowapi.Workflow{Spec: workflowapi.WorkflowSpec{Entrypoint: "main", Templates: []workflowapi.Template{leaf}}}
	wf.Name = "hello"
	wf.APIVersion = workflowapi.SchemeGroupVersion.String()
	wf.Kind = "Workflow"
	wf.Namespace = "training"
	data, err := json.Marshal(wf)
	require.NoError(tb, err)
	return data
}

func TestWorkflowDecodeInlineStepAllocations(t *testing.T) {
	// Each level adds one template and a single step. A decoder that also
	// rebuilds the entire subtree for every enclosing step grows quadratically.
	allocs := func(depth int) float64 {
		raw := workflowDecodeFixture(t, depth, 1)
		wf, err := NewWorkflowFromBytesJSON(raw)
		require.NoError(t, err)
		current := &wf.Spec.Templates[0]
		for range depth {
			current = current.Steps[0].Steps[0].Inline
		}
		require.Equal(t, []string{"hello"}, current.Container.Args)
		return testing.AllocsPerRun(10, func() {
			if _, err := NewWorkflowFromBytesJSON(raw); err != nil {
				t.Fatal(err)
			}
		})
	}
	small, large := allocs(6), allocs(24)
	require.LessOrEqual(t, large, 6*small, "four times the steps took %.0f vs %.0f allocations", large, small)
}

func TestWorkflowDecodeCompatibility(t *testing.T) {
	samples := map[string][]byte{
		"container": workflowDecodeFixture(t, 0, 1),
		"inline":    workflowDecodeFixture(t, 12, 1),
		"parallel":  workflowDecodeFixture(t, 1, 128),
		"step fields": []byte(`{"metadata":{"name":"demo","annotations":{"note":"steps"}},"spec":{"templates":[{"steps":[[{
            "name":"train","template":"worker","when":"true","withItems":[1,{"a":true,"b":"ok"}],
            "arguments":{"parameters":[{"name":"alpha","value":0.125},{"name":"enabled","value":true}]},
            "hooks":{"exit":{"template":"cleanup"}},"continueOn":{"failed":true}
        }]]}]}}`),
		"case and unknown members": []byte(`{"Metadata":{"name":"ignored"},"spec":{"templates":[{"steps":[[{"name":"x","inline":{"Container":{"Image":"example","additional":true}}}]]}]}}`),
		"duplicates and nulls":     []byte(`{"spec":{"templates":[{"steps":[null,[],[null,{"name":"a","name":"b","name":null,"template":"task"}]]}]}}`),
		"opaque fields":            []byte(`{"metadata":{"managedFields":[{"fieldsType":"FieldsV1","fieldsV1":{"f:spec":{}}}]},"spec":{"templates":[{"steps":[[{"name":"raw","withItems":[{"steps":{"custom":9007199254740993}}],"inline":{"plugin":{"custom":{"steps":"not template data"}}}}]]}]}}`),
		"parameter types":          []byte(`{"spec":{"arguments":{"parameters":[{"name":"n","value":23},{"name":"t","value":true},{"name":"a","value":[4,5]},{"name":"o","value":{"a":"ok"}},{"name":"x","value":null}]}}}`),
		"stored template":          []byte(`{"status":{"storedTemplates":{"cached":{"steps":[[{"name":"only","template":"run"}]]}}}}`),
	}
	for name, raw := range samples {
		t.Run(name, func(t *testing.T) {
			var want workflowapi.Workflow
			require.NoError(t, kjson.Unmarshal(raw, &want))
			got, err := NewWorkflowFromBytesJSON(raw)
			require.NoError(t, err)
			require.Equal(t, &want, got.Workflow)
		})
	}
}

func TestWorkflowDecodeRejectsMalformedSteps(t *testing.T) {
	for _, steps := range []string{
		`[{}]`, `[[true]]`, `[[{"Name":"not-a-field"}]]`, `[[{"unknown":null}]]`,
		`[[{"withItems":[1e309]}]]`, `[[{"name":42}]]`, `[[{"inline":{"steps":[[{"unknown":1}]]}}]]`,
	} {
		raw := []byte(`{"spec":{"templates":[{"steps":` + steps + `}]}}`)
		var old workflowapi.Workflow
		require.Error(t, kjson.Unmarshal(raw, &old))
		wf, err := NewWorkflowFromBytesJSON(raw)
		require.Error(t, err, steps)
		require.Nil(t, wf)
	}
}

func TestWorkflowDecodeParameterErrors(t *testing.T) {
	// A composite parameter is ignored by Argo, but it must still decode as JSON.
	raw := []byte(`{"spec":{"arguments":{"parameters":[{"name":"scale","value":{"ratio":1e309}}]}}}`)
	var old workflowapi.Workflow
	require.Error(t, kjson.Unmarshal(raw, &old))
	_, err := NewWorkflowFromBytesJSON(raw)
	require.Error(t, err)
}

func TestWorkflowDecodeSchedules(t *testing.T) {
	raw := workflowDecodeFixture(t, 8, 1)
	var want workflowapi.Workflow
	require.NoError(t, kjson.Unmarshal(raw, &want))
	spec, err := json.Marshal(want.Spec)
	require.NoError(t, err)
	var obj map[string]any
	require.NoError(t, json.Unmarshal(spec, &obj))
	for name, input := range map[string]any{"manifest": string(raw), "spec": string(spec), "object": obj} {
		t.Run(name, func(t *testing.T) {
			got, err := ScheduleSpecToExecutionSpec(ArgoWorkflow, &swfapi.WorkflowResource{Spec: input})
			require.NoError(t, err)
			require.Equal(t, want.Spec, got.(*Workflow).Spec)
		})
	}
}

func TestWorkflowDecodeYAML(t *testing.T) {
	raw := []byte(`kind: Workflow
metadata:
  labels:
    active: true
    count: 5
spec:
  entrypoint: hello
  templates:
  - name: hello
    steps:
    - - name: task
        inline:
          container:
            image: busybox
            command: [echo]
            args: ["hello"]
`)
	var want workflowapi.Workflow
	require.NoError(t, yaml.Unmarshal(raw, &want))
	wf, err := NewWorkflowFromBytes(raw)
	require.NoError(t, err)
	require.Equal(t, &want, wf.Workflow)
	require.Equal(t, "true", wf.Labels["active"])
	require.Equal(t, "5", wf.Labels["count"])
}

func BenchmarkWorkflowDecodeSteps(b *testing.B) {
	for _, tc := range []struct {
		name         string
		depth, width int
	}{
		{"container", 0, 1},
		{"parallel-128", 1, 128},
		{"inline-6", 6, 1},
		{"inline-24", 24, 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			input := workflowDecodeFixture(b, tc.depth, tc.width)
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := NewWorkflowFromBytesJSON(input); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
