// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package util

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// TaskParameterMergeKey identifies the parameter replaced by a task update.
// The task store and the mock runtime client must agree on iterator identity.
func TaskParameterMergeKey(p *apiv2.PipelineTask_InputOutputs_IOParameter) (string, error) {
	key := fmt.Sprintf("%v-%s", p.Type, p.ParameterKey)
	if p.Producer != nil {
		key = fmt.Sprintf("%s-%s", key, p.Producer.TaskName)
		if p.Producer.Iteration != nil {
			key = fmt.Sprintf("%s-%d", key, *p.Producer.Iteration)
		}
	}
	// Include the value hash only for collected/iterator cases that lack
	// iteration identity. Ordinary parameters use type+key+producer(+iteration)
	// so a later update with a different value replaces the earlier entry.
	if parameterMergeKeyNeedsValueHash(p) {
		valueHash, err := hashProtoValue(p.GetValue())
		if err != nil {
			return "", err
		}
		key = fmt.Sprintf("%s-%s", key, valueHash)
	}
	return key, nil
}

// parameterMergeKeyNeedsValueHash reports whether a parameter's merge identity
// must include the value hash. Collected/iterator payloads sometimes propagate
// without an iteration index; hashing the value keeps those entries distinct.
// Ordinary parameters intentionally omit the value so later updates replace earlier ones.
func parameterMergeKeyNeedsValueHash(p *apiv2.PipelineTask_InputOutputs_IOParameter) bool {
	if p == nil {
		return false
	}
	switch p.Type {
	case apiv2.IOType_COLLECTED_INPUTS,
		apiv2.IOType_ITERATOR_INPUT,
		apiv2.IOType_ITERATOR_INPUT_RAW,
		apiv2.IOType_ITERATOR_OUTPUT:
		return p.Producer == nil || p.Producer.Iteration == nil
	default:
		return false
	}
}

func hashProtoValue(v *structpb.Value) (string, error) {
	// Deterministic binary marshal
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
