// Copyright 2018 The Kubeflow Authors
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
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/template"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"sigs.k8s.io/yaml"
)

func loadYaml(t *testing.T, path string) string {
	res, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
	}
	return string(res)
}

func TestInlineManifestLegacyYAMLReader(t *testing.T) {
	spec, err := YamlStringToPipelineSpecStruct(loadYaml(t, "test/pipeline_with_volume.yaml"))
	require.NoError(t, err)
	info := spec.Fields["pipeline_spec"].GetStructValue().Fields["pipelineInfo"].GetStructValue()
	descriptions := []string{"a \u2028 b", "a \u2029 b", "a\ufffdb", "a\ufffeb", "a\uffffb", "雪\u00a0☃", "literal\\u0085"}
	for r := rune(0x7f); r <= 0x9f; r++ {
		descriptions = append(descriptions, "a"+string(r)+"b")
	}
	for _, description := range descriptions {
		info.Fields["description"] = structpb.NewStringValue(description)
		manifest, err := pipelineSpecStructToManifest(spec)
		require.NoError(t, err)
		for _, override := range []*bool{nil, new(true), new(false)} {
			got, err := template.ApplyCachingOverride([]byte(manifest), override)
			require.NoError(t, err)
			// Earlier servers read each stored document through YAML, even for JSON.
			pipeline, _, _ := strings.Cut(string(got), "\n---\n")
			data, err := yaml.YAMLToJSON([]byte(pipeline))
			if !assert.NoError(t, err, "description %q", description) {
				continue
			}
			var legacy structpb.Struct
			require.NoError(t, protojson.Unmarshal(data, &legacy))
			assert.Equal(t, description, legacy.Fields["pipelineInfo"].GetStructValue().Fields["description"].GetStringValue())
		}
	}
}

func TestInlineManifestMatchesProtobufJSON(t *testing.T) {
	var spec structpb.Struct
	require.NoError(t, protojson.Unmarshal([]byte(`{
		"cachingOptions": {}, "empty": [],
		"values": [null, true, false, 0, -0, 1.25, 1e-9, 1e21, "<>&", "a\n---\nb", "\u2028\u0085"],
		"nested": [{"name": "train"}]
	}`), &spec))
	want, err := json.Marshal(&spec)
	require.NoError(t, err)
	got, err := pipelineSpecStructToManifest(&spec)
	require.NoError(t, err)
	assert.Equal(t, strings.ReplaceAll(string(want), "\u0085", `\u0085`), got)

	for _, invalid := range []*structpb.Value{
		nil, {}, structpb.NewNumberValue(math.NaN()), structpb.NewNumberValue(math.Inf(1)),
		structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{nil}}),
		structpb.NewStringValue("\xff"),
	} {
		spec.Fields["invalid"] = invalid
		_, err = pipelineSpecStructToManifest(&spec)
		assert.Error(t, err)
	}
}

func TestPipelineSpecStructToManifest_DirectSpec(t *testing.T) {
	template := loadYaml(t, "test/pipeline_with_volume.yaml")

	var pipeline structpb.Struct

	splitTemplate := strings.Split(template, "\n---\n")
	pipelineSpecJson, _ := yaml.YAMLToJSON([]byte(splitTemplate[0]))
	err := protojson.Unmarshal(pipelineSpecJson, &pipeline)
	assert.Nil(t, err)

	actualTemplate, err := pipelineSpecStructToManifest(&pipeline)
	assert.Nil(t, err)

	actualPipeline, err := YamlStringToPipelineSpecStruct(actualTemplate)
	assert.Nil(t, err)

	// Compare the marshaled JSON due to flakiness of structpb values
	// See https://github.com/stretchr/testify/issues/758
	j1, _ := pipeline.MarshalJSON()
	j2, _ := actualPipeline.MarshalJSON()
	assert.Equal(t, j1, j2)
}

func TestPipelineSpecStructToManifest_WithPlatform(t *testing.T) {
	template := loadYaml(t, "test/pipeline_with_volume.yaml")

	var pipelineSpec structpb.Struct
	var platformSpec structpb.Struct

	splitTemplate := strings.Split(template, "\n---\n")
	pipelineSpecJson, _ := yaml.YAMLToJSON([]byte(splitTemplate[0]))

	err := protojson.Unmarshal(pipelineSpecJson, &pipelineSpec)
	assert.Nil(t, err)

	platformSpecJson, _ := yaml.YAMLToJSON([]byte(splitTemplate[1]))
	err = protojson.Unmarshal(platformSpecJson, &platformSpec)
	assert.Nil(t, err)

	pipelineSpecValue := structpb.NewStructValue(&pipelineSpec)
	platformSpecValue := structpb.NewStructValue(&platformSpec)

	pipeline := structpb.Struct{
		Fields: map[string]*structpb.Value{
			"pipeline_spec": pipelineSpecValue,
			"platform_spec": platformSpecValue,
		},
	}
	actualTemplate, err := pipelineSpecStructToManifest(&pipeline)
	assert.Nil(t, err)

	actualPipeline, err := YamlStringToPipelineSpecStruct(actualTemplate)
	assert.Nil(t, err)

	// Compare the marshaled JSON due to flakiness of structpb values
	// See https://github.com/stretchr/testify/issues/758
	j1, _ := pipeline.MarshalJSON()
	j2, _ := actualPipeline.MarshalJSON()
	assert.Equal(t, j1, j2)
}

// In this case although the received pipeline spec is nested, because platform spec is empty,
// we return the pipeline spec directly.
func TestPipelineSpecStructToManifest_NestedPipelineSpec(t *testing.T) {
	template := loadYaml(t, "test/pipeline_with_volume.yaml")

	var pipelineSpec structpb.Struct

	splitTemplate := strings.Split(template, "\n---\n")
	pipelineSpecJson, _ := yaml.YAMLToJSON([]byte(splitTemplate[0]))
	err := protojson.Unmarshal(pipelineSpecJson, &pipelineSpec)
	assert.Nil(t, err)

	pipelineSpecValue := structpb.NewStructValue(&pipelineSpec)

	pipeline := structpb.Struct{
		Fields: map[string]*structpb.Value{
			"pipeline_spec": pipelineSpecValue,
		},
	}
	actualTemplate, err := pipelineSpecStructToManifest(&pipeline)
	assert.Nil(t, err)

	actualPipeline, err := YamlStringToPipelineSpecStruct(actualTemplate)
	assert.Nil(t, err)

	// Compare the marshaled JSON due to flakiness of structpb values
	// See https://github.com/stretchr/testify/issues/758
	j1, _ := pipelineSpec.MarshalJSON()
	j2, _ := actualPipeline.MarshalJSON()
	assert.Equal(t, j1, j2)
}

// Deep values must not repeat indentation for every word.
func TestPipelineSpecStructToManifest_DeeplyNestedValue(t *testing.T) {
	value := structpb.NewStringValue(strings.Repeat("a ", 2048))
	for i := 0; i < 90; i++ {
		value = structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{"a": value}})
	}
	spec := &structpb.Struct{Fields: map[string]*structpb.Value{"components": value}}
	wrapped := &structpb.Struct{Fields: map[string]*structpb.Value{
		"pipeline_spec": structpb.NewStructValue(spec),
		"platform_spec": structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{"platforms": value}}),
	}}

	for _, s := range []*structpb.Struct{spec, wrapped} {
		rendered, err := pipelineSpecStructToManifest(s)
		require.NoError(t, err)
		for document := range strings.SplitSeq(rendered, "\n---\n") {
			var parsed structpb.Struct
			require.NoError(t, protojson.Unmarshal([]byte(document), &parsed))
			expected, err := json.Marshal(&parsed)
			require.NoError(t, err)
			assert.Equal(t, string(expected), document)
		}
	}
}

// A null platform spec is stored as a null yaml document, which template.NewV2SpecTemplate
// skips when validating the manifest, so reading the manifest back has to skip it as well.
func TestPipelineSpecStructToManifest_NullPlatformSpec(t *testing.T) {
	template := loadYaml(t, "test/pipeline_with_volume.yaml")

	var pipelineSpec structpb.Struct

	splitTemplate := strings.Split(template, "\n---\n")
	pipelineSpecJSON, _ := yaml.YAMLToJSON([]byte(splitTemplate[0]))
	err := protojson.Unmarshal(pipelineSpecJSON, &pipelineSpec)
	assert.Nil(t, err)

	pipeline := structpb.Struct{
		Fields: map[string]*structpb.Value{
			"pipeline_spec": structpb.NewStructValue(&pipelineSpec),
			"platform_spec": structpb.NewNullValue(),
		},
	}
	actualTemplate, err := pipelineSpecStructToManifest(&pipeline)
	assert.Nil(t, err)

	actualPipeline, err := YamlStringToPipelineSpecStruct(actualTemplate)
	assert.Nil(t, err)

	// Compare the marshaled JSON due to flakiness of structpb values
	// See https://github.com/stretchr/testify/issues/758
	j1, _ := pipelineSpec.MarshalJSON()
	j2, _ := actualPipeline.MarshalJSON()
	assert.Equal(t, j1, j2)
}

func TestYamlStringToPipelineSpecStruct_SkipsEmptyDocuments(t *testing.T) {
	template := loadYaml(t, "test/pipeline_with_volume.yaml")

	expectedPipeline, err := YamlStringToPipelineSpecStruct(template)
	assert.Nil(t, err)

	for _, manifest := range []string{
		"null\n---\n" + template,
		template + "\n---\nnull\n",
		template + "\n---\n",
		"# no content\n---\n" + template,
	} {
		actualPipeline, err := YamlStringToPipelineSpecStruct(manifest)
		assert.Nil(t, err)

		j1, _ := expectedPipeline.MarshalJSON()
		j2, _ := actualPipeline.MarshalJSON()
		assert.Equal(t, j1, j2)
	}

	_, err = YamlStringToPipelineSpecStruct("null\n---\nnull\n")
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "No pipeline spec provided in yaml doc")
}

func TestInlineReadbackIgnoresUnusedPlatform(t *testing.T) {
	const pipeline = `{"pipelineInfo":{"name":"example","description":"first` + "\u0085" + `second"},"schemaVersion":"2.1.0","root":{"dag":{}}}`
	for _, extra := range []string{`{}`, `{"platforms":{}}`, `{"platforms":{"other":{}}}`} {
		got, err := YamlStringToPipelineSpecStruct(pipeline + "\n---\n" + extra)
		assert.NoError(t, err)
		assert.Equal(t, "first\u0085second", got.GetFields()["pipelineInfo"].GetStructValue().GetFields()["description"].GetStringValue())
	}
}
