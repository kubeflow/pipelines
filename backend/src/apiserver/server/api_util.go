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
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
	"strings"

	"github.com/kubeflow/pipelines/backend/src/apiserver/template"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"sigs.k8s.io/yaml"
)

// Write Struct values directly into the JSON encoder. Calling MarshalJSON
// on the entire protobuf builds a second document that json.Marshal then
// scans and compacts. Keep maps and lists as their original Go containers.
var inlineValues = jsonv2.MarshalToFunc(func(enc *jsontext.Encoder, v *structpb.Value) error {
	switch x := v.GetKind().(type) {
	case *structpb.Value_StructValue:
		// JSON skips custom marshalers for nil pointers. Protobuf requires
		// an explicit NullValue for a null in either container.
		fields := x.StructValue.GetFields()
		for _, field := range fields {
			if field == nil {
				return errors.New("nil field in pipeline spec")
			}
		}
		return jsonv2.MarshalEncode(enc, fields)
	case *structpb.Value_ListValue:
		values := x.ListValue.GetValues()
		if slices.Contains(values, nil) {
			return errors.New("nil list element in pipeline spec")
		}
		return jsonv2.MarshalEncode(enc, values)
	case *structpb.Value_StringValue:
		return enc.WriteToken(jsontext.String(x.StringValue))
	case *structpb.Value_BoolValue:
		return enc.WriteToken(jsontext.Bool(x.BoolValue))
	case *structpb.Value_NullValue:
		return enc.WriteToken(jsontext.Null)
	case *structpb.Value_NumberValue:
		// Like protobuf JSON, reject NaN and infinities.
		return jsonv2.MarshalEncode(enc, x.NumberValue)
	default:
		return errors.New("unset protobuf value in pipeline spec")
	}
})

func marshalInlineDocument(v *structpb.Value) ([]byte, error) {
	return jsonv2.Marshal(v, jsonv2.WithMarshalers(inlineValues), jsonv2.Deterministic(true),
		jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
}

// Inline specs can be bare or wrapped with an optional platform spec.
// Compact JSON is valid YAML, so each document can stay in JSON without
// rendering block YAML just to parse it again.
func pipelineSpecStructToManifest(s *structpb.Struct) (string, error) {
	pipeline, wrapped := s.GetFields()["pipeline_spec"]
	if !wrapped && s != nil {
		pipeline = structpb.NewStructValue(s)
	}
	manifest, err := marshalInlineDocument(pipeline)
	if err != nil {
		return "", util.Wrap(err, "Failed to encode pipeline spec as JSON")
	}
	if platform, ok := s.GetFields()["platform_spec"]; wrapped && ok {
		data, err := marshalInlineDocument(platform)
		if err != nil {
			return "", util.Wrap(err, "Failed to encode platform spec as JSON")
		}
		manifest = append(manifest, "\n---\n"...)
		manifest = append(manifest, data...)
	}
	return string(manifest), nil
}

// YamlStringToPipelineSpecStruct reads compact JSON and existing YAML
// manifests, wrapping the pipeline only when a platform document is present.
func YamlStringToPipelineSpecStruct(s string) (*structpb.Struct, error) {
	if s == "" {
		return nil, nil
	}
	var pipelineSpec structpb.Struct
	var platformSpec structpb.Struct
	hasPipelineSpec := false
	hasPlatformSpec := false

	for document := range strings.SplitSeq(s, "\n---\n") {
		jsonBytes := []byte(document)
		if !json.Valid(jsonBytes) {
			var err error
			jsonBytes, err = yaml.YAMLToJSON(jsonBytes)
			if err != nil {
				return nil, util.Wrap(err, "Failed to convert pipelineSpec yaml string into a protobuf struct")
			}
		}
		// Empty and null documents are also skipped at upload time.
		if bytes.Equal(bytes.TrimSpace(jsonBytes), []byte("null")) {
			continue
		}
		if template.IsPlatformSpecWithKubernetesConfig(jsonBytes) {
			hasPlatformSpec = true
			if err := protojson.Unmarshal(jsonBytes, &platformSpec); err != nil {
				return nil, util.Wrap(err, "Failed to convert platformSpec yaml string into a protobuf struct")
			}
		} else {
			hasPipelineSpec = true
			if err := protojson.Unmarshal(jsonBytes, &pipelineSpec); err != nil {
				return nil, util.Wrap(err, "Failed to convert pipelineSpec yaml string into a protobuf struct")
			}
		}
	}
	if !hasPipelineSpec {
		return nil, util.NewInvalidInputError("No pipeline spec provided in yaml doc")
	} else if !hasPlatformSpec {
		return &pipelineSpec, nil
	} else {
		pipeline := &structpb.Struct{
			Fields: map[string]*structpb.Value{
				"pipeline_spec": structpb.NewStructValue(&pipelineSpec),
				"platform_spec": structpb.NewStructValue(&platformSpec),
			},
		}
		return pipeline, nil
	}
}
