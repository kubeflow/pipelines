// Copyright 2026 The Kubeflow Authors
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

package server

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"sigs.k8s.io/yaml"
)

func storedPipelineYAML(references int) string {
	var doc strings.Builder
	doc.WriteString("schemaVersion: 2.1.0\npipelineInfo:\n  name: demo\nroot: {}\ndeploymentSpec:\n  executors:\n    prepare: &task\n      container:\n        image: example/image\n        args: [\"")
	doc.WriteString(strings.Repeat("a", 4096))
	doc.WriteString("\"]\n    finish: *task\n")
	for i := range references {
		doc.WriteString("    step-" + strconv.Itoa(i) + ": *task\n")
	}
	return doc.String()
}

func legacyYAMLStruct(t testing.TB, doc string) *structpb.Struct {
	t.Helper()
	data, err := yaml.YAMLToJSON([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	out := new(structpb.Struct)
	if err := protojson.Unmarshal(data, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStoredPipelineYAMLAllocations(t *testing.T) {
	doc := storedPipelineYAML(16)
	for _, suffix := range []string{"", "\n---\nplatforms:\n  kubernetes: {}\n"} {
		old := testing.AllocsPerRun(5, func() { legacyYAMLStruct(t, doc) })
		s := doc + suffix
		got := testing.AllocsPerRun(5, func() {
			if _, err := YamlStringToPipelineSpecStruct(s); err != nil {
				t.Fatal(err)
			}
		})
		require.Less(t, got, old, "readback should not materialize and decode expanded JSON")
	}
}

func TestStoredPipelineYAMLTaggedKey(t *testing.T) {
	const doc = "deploymentSpec: {a: &x [{!!binary a2V5: value}], b: *x}\n"
	got, err := anchoredPipelineSpec(doc)
	require.NoError(t, err)
	require.NotNil(t, got, "stored YAML should still convert interface-keyed maps directly")
	require.True(t, proto.Equal(legacyYAMLStruct(t, doc), got))
}

func TestStoredPipelineYAMLCompatibility(t *testing.T) {
	for _, doc := range []string{
		storedPipelineYAML(3),
		"pipelineInfo: &info {name: demo}\nroot: {<<: *info, name: overridden}\n",
		"pipelineInfo: {name: block}\nroot: &root {enabled: yes, missing: null, count: 9007199254740993, values: [true, false, 1.25, 2020-03-11]}\nother: *root\n",
		"pipelineInfo: {name: keys}\nroot: &root {1: first, false: second}\nother: *root\n",
		"pipelineInfo: {name: quoted}\nroot: &root {value: 'true'}\nother: *root\n",
		"pipelineInfo: {name: text}\nroot: {value: 'echo & *'}\n",
		`{"pipelineInfo":{"name":"json"},"root":{"value":"& *"}}`,
	} {
		got, err := YamlStringToPipelineSpecStruct(doc)
		require.NoError(t, err)
		require.True(t, proto.Equal(legacyYAMLStruct(t, doc), got))
	}
	doc := storedPipelineYAML(1)
	spec, err := YamlStringToPipelineSpecStruct(doc)
	require.NoError(t, err)
	fields := spec.GetFields()["deploymentSpec"].GetStructValue().GetFields()["executors"].GetStructValue().GetFields()
	delete(fields["prepare"].GetStructValue().Fields, "container")
	require.Contains(t, fields["finish"].GetStructValue().Fields, "container", "alias maps must be independently mutable")
	platform := "platforms:\n  kubernetes: {}\n"
	for _, manifest := range []string{doc + "\n---\n" + platform, platform + "\n---\n" + doc} {
		got, err := YamlStringToPipelineSpecStruct(manifest)
		require.NoError(t, err)
		require.True(t, proto.Equal(legacyYAMLStruct(t, doc), got.GetFields()["pipeline_spec"].GetStructValue()))
		require.True(t, proto.Equal(legacyYAMLStruct(t, platform), got.GetFields()["platform_spec"].GetStructValue()))
	}
	for _, bad := range []string{"root: *missing\n", "root: &item [*item]\n", "root: &item .inf\nother: *item\n"} {
		_, err := YamlStringToPipelineSpecStruct(bad)
		require.Error(t, err)
	}
}

func TestStoredPipelineYAMLVolume(t *testing.T) {
	data, err := os.ReadFile("test/pipeline_with_volume.yaml")
	require.NoError(t, err)
	doc := string(data)
	want, err := YamlStringToPipelineSpecStruct(doc)
	require.NoError(t, err)
	require.Contains(t, want.GetFields(), "platform_spec")
	const field = "parameterType: STRING"
	require.Greater(t, strings.Count(doc, field), 1)
	doc = strings.Replace(doc, field, "parameterType: &stringType STRING", 1)
	doc = strings.ReplaceAll(doc, field, "parameterType: *stringType")
	got, err := YamlStringToPipelineSpecStruct(doc)
	require.NoError(t, err)
	require.True(t, proto.Equal(want, got))
}

func BenchmarkStoredPipelineYAML(b *testing.B) {
	for _, c := range []struct{ name, doc string }{
		{"plain", "pipelineInfo: {name: demo}\nroot: {}\n"},
		{"shared", storedPipelineYAML(32)},
		{"shared_platform", storedPipelineYAML(32) + "\n---\nplatforms:\n  kubernetes: {}\n"},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := YamlStringToPipelineSpecStruct(c.doc); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
