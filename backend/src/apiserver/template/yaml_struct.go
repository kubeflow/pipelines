// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package template

import (
	"math"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/structpb"
)

// YAMLMapToStruct converts decoded YAML without expanding shared strings into
// JSON. A nil result leaves non-string keys and uncommon values to the original reader.
func YAMLMapToStruct[K comparable](fields map[K]any) *structpb.Struct {
	return pipelineYAMLMap(fields, protowire.DefaultRecursionLimit)
}

// Maps and lists must be independently mutable even when their input was
// an alias. Only immutable scalar values can be shared.
func pipelineYAMLMap[K comparable](fields map[K]any, depth int) *structpb.Struct {
	if depth <= 0 {
		return nil
	}
	result := &structpb.Struct{Fields: make(map[string]*structpb.Value, len(fields))}
	for k, v := range fields {
		key, ok := any(k).(string)
		if !ok || !utf8.ValidString(key) {
			return nil
		}
		field := pipelineYAMLValue[K](v, depth-1)
		if field == nil {
			return nil
		}
		result.Fields[key] = field
	}
	return result
}

func pipelineYAMLValue[K comparable](value any, depth int) *structpb.Value {
	if depth <= 0 {
		return nil
	}
	switch v := value.(type) {
	case map[string]any, map[any]any:
		// Uploads decode into string-keyed maps. A tagged key can produce
		// map[any]any even when the key decodes to a string. Leave those maps
		// to encoding/json. Stored YAML uses map[any]any throughout.
		nested, ok := v.(map[K]any)
		if !ok {
			return nil
		}
		fields := pipelineYAMLMap(nested, depth-1)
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
			values[i] = pipelineYAMLValue[K](elem, depth-2)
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
