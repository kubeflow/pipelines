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
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/kubeflow/pipelines/backend/src/apiserver/template"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"go.yaml.in/yaml/v2"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/structpb"
)

// YAML aliases can share a large string. Serializing the expanded document
// to JSON would copy that string once per reference and again on readback.
// Use the same YAML decoder as sigs.k8s.io/yaml, including its alias checks.
// Leave other formats and uncommon YAML conversions to the existing reader.
func anchoredPipelineSpec(s string) (*structpb.Struct, error) {
	if !strings.Contains(s, "&") || !strings.Contains(s, "*") {
		return nil, nil
	}
	var pipeline, platform *structpb.Struct
	for document := range strings.SplitSeq(s, "\n---\n") {
		data := []byte(document)
		if json.Valid(data) {
			return nil, nil
		}
		var value any
		if err := yaml.Unmarshal(data, &value); err != nil {
			return nil, util.Wrap(err, "Failed to convert pipelineSpec yaml string into a protobuf struct")
		}
		if value == nil {
			continue
		}
		fields, ok := value.(map[any]any)
		if !ok || len(fields) == 0 {
			return nil, nil
		}
		doc := pipelineYAMLMap(fields, protowire.DefaultRecursionLimit)
		if doc == nil {
			return nil, nil
		}
		if _, isPlatform := fields["platforms"]; isPlatform {
			if platform != nil || !template.IsPlatformSpecWithKubernetesConfig(data) {
				return nil, nil
			}
			platform = doc
		} else {
			if pipeline != nil {
				return nil, nil
			}
			pipeline = doc
		}
	}
	if pipeline == nil || platform == nil {
		return pipeline, nil
	}
	return &structpb.Struct{Fields: map[string]*structpb.Value{
		"pipeline_spec": structpb.NewStructValue(pipeline),
		"platform_spec": structpb.NewStructValue(platform),
	}}, nil
}

// Maps and lists must be independently mutable even when their input was
// an alias. Only immutable scalar values can be shared.
func pipelineYAMLMap(fields map[any]any, depth int) *structpb.Struct {
	if depth <= 0 {
		return nil
	}
	result := &structpb.Struct{Fields: make(map[string]*structpb.Value, len(fields))}
	for k, v := range fields {
		key, ok := k.(string)
		if !ok || !utf8.ValidString(key) {
			return nil
		}
		field := pipelineYAMLValue(v, depth-1)
		if field == nil {
			return nil
		}
		result.Fields[key] = field
	}
	return result
}

func pipelineYAMLValue(value any, depth int) *structpb.Value {
	if depth <= 0 {
		return nil
	}
	switch v := value.(type) {
	case map[any]any:
		fields := pipelineYAMLMap(v, depth-1)
		if fields == nil {
			return nil
		}
		return structpb.NewStructValue(fields)
	case []any:
		if depth <= 1 {
			return nil
		}
		values := make([]*structpb.Value, len(v))
		for i, elem := range v {
			values[i] = pipelineYAMLValue(elem, depth-2)
			if values[i] == nil {
				return nil
			}
		}
		return structpb.NewListValue(&structpb.ListValue{Values: values})
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return nil
		}
	}
	result, err := structpb.NewValue(value)
	if err != nil {
		return nil
	}
	return result
}
