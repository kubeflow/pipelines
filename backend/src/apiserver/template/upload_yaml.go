// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package template

import (
	"encoding/json"
	"maps"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

func parsePipelineSpec(value map[string]interface{}, mayHaveAliases bool) *pipelinespec.PipelineSpec {
	if value["root"] == nil {
		return nil
	}
	var deployment *structpb.Struct
	if mayHaveAliases {
		value, deployment = splitYAMLDeployment(value)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	spec := pipelineSpecFromJSON(data)
	if spec != nil && deployment != nil {
		spec.DeploymentSpec = deployment
	}
	return spec
}

// An executor may occur many times through YAML aliases. Convert the untyped
// deployment directly, while protojson still validates all typed fields. Leave
// duplicate spellings and unsupported YAML values to the original decoder.
func splitYAMLDeployment(value map[string]any) (map[string]any, *structpb.Struct) {
	key := "deploymentSpec"
	if _, ok := value[key]; !ok {
		key = "deployment_spec"
	} else if _, duplicate := value["deployment_spec"]; duplicate {
		return value, nil
	}
	fields, ok := value[key].(map[string]any)
	if !ok {
		return value, nil
	}
	deployment := YAMLMapToStruct(fields)
	if deployment == nil {
		return value, nil
	}
	typed := maps.Clone(value)
	delete(typed, key)
	return typed, deployment
}

func pipelineSpecFromJSON(data []byte) *pipelinespec.PipelineSpec {
	var spec pipelinespec.PipelineSpec
	if protojson.Unmarshal(data, &spec) != nil || spec.GetPipelineInfo().GetName() == "" || spec.GetRoot() == nil {
		return nil
	}
	return &spec
}
