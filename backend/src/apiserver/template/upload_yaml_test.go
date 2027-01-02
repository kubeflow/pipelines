// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package template

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"gopkg.in/yaml.v3"
)

func sharedExecutorYAML(references int) []byte {
	var doc strings.Builder
	doc.WriteString(uploadHeader + "deploymentSpec:\n  executors:\n    train: &task\n      container:\n        image: example/image\n        args: [\"")
	doc.WriteString(strings.Repeat("a", 4096))
	doc.WriteString("\"]\n")
	for i := range references {
		doc.WriteString("    step-" + strconv.Itoa(i) + ": *task\n")
	}
	return []byte(doc.String())
}

func pipelineThroughJSON(doc []byte) *pipelinespec.PipelineSpec {
	var fields map[string]any
	if yaml.Unmarshal(doc, &fields) != nil {
		return nil
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return pipelineSpecFromJSON(data)
}

func TestUploadYAMLAllocations(t *testing.T) {
	doc := sharedExecutorYAML(32)
	old := testing.AllocsPerRun(5, func() {
		if pipelineThroughJSON(doc) == nil {
			t.Fatal("invalid baseline fixture")
		}
	})
	got := testing.AllocsPerRun(5, func() {
		if _, err := New(doc, TemplateOptions{}); err != nil {
			t.Fatal(err)
		}
	})
	require.Less(t, got, old, "upload validation should avoid re-encoding the expanded deployment as JSON")
}

func TestUploadYAMLDeploymentCompatibility(t *testing.T) {
	for _, tc := range []struct{ name, deployment string }{
		{"alias", "deploymentSpec: {first: &c {args: [hello, 2.5, true, null]}, second: *c}"},
		{"proto field name", "deployment_spec: {a: &value text, b: *value}"},
		{"merge", "deploymentSpec: {a: &ref {key: text}, b: {<<: *ref, key: override}}"},
		{"numeric values", "deploymentSpec: {a: &ref [9007199254740993, 18446744073709551615, -1, 0.25, -0.0], b: *ref}"},
		{"time", "deploymentSpec: {a: &ref 2020-03-11, b: *ref}"},
		{"non-string key", "deploymentSpec: {a: &ref {1: first, false: second}, b: *ref}"},
		{"tagged key", taggedKeyDeployment},
		{"tagged key inside list", taggedKeyListDeployment},
		{"not finite", "deploymentSpec: {a: &ref .inf, b: *ref}"},
		{"nan", "deploymentSpec: {a: &ref .nan, b: *ref}"},
		{"duplicate names", "deploymentSpec: &ref {a: text}\ndeployment_spec: *ref"},
		{"invalid shape", "deploymentSpec: &ref [hello, *ref]"},
		{"unknown typed field", "deploymentSpec: {a: &x text, b: *x}\nunknown: true"},
		{"null", "deploymentSpec: null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := []byte(uploadHeader + tc.deployment + "\n")
			want := pipelineThroughJSON(doc)
			got, err := NewV2SpecTemplate(doc, TemplateOptions{})
			if want == nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.True(t, proto.Equal(want, got.PipelineSpec()), "typed upload must match the JSON reader")
		})
	}
}

func TestUploadYAMLIndependentExecutors(t *testing.T) {
	doc := sharedExecutorYAML(1)
	const platform = "platforms:\n  kubernetes:\n    deploymentSpec:\n      executors: {}\n"
	for _, manifest := range []string{string(doc) + "---\n" + platform, platform + "---\n" + string(doc)} {
		got, err := NewV2SpecTemplate([]byte(manifest), TemplateOptions{})
		require.NoError(t, err)
		require.NotNil(t, got.PlatformSpec())
		require.True(t, proto.Equal(pipelineThroughJSON(doc), got.PipelineSpec()))
		execs := got.PipelineSpec().GetDeploymentSpec().GetFields()["executors"].GetStructValue()
		getArgs := func(name string) []*structpb.Value {
			return execs.GetFields()[name].GetStructValue().GetFields()["container"].GetStructValue().GetFields()["args"].GetListValue().GetValues()
		}
		getArgs("train")[0] = structpb.NewStringValue("changed")
		require.Equal(t, strings.Repeat("a", 4096), getArgs("step-0")[0].GetStringValue())
	}
}

func BenchmarkUploadYAML(b *testing.B) {
	for _, tc := range []struct {
		name string
		doc  []byte
	}{
		{"plain", []byte(uploadHeader + "deploymentSpec: {executors: {}}\n")},
		{"shared", sharedExecutorYAML(32)},
		{"platform", append(sharedExecutorYAML(32), []byte("---\nplatforms:\n  kubernetes: {}\n")...)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := New(tc.doc, TemplateOptions{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
