// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strings"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	kjson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/yaml"
)

// Retain encoding/json's matching, merge and duplicate key semantics, but stop
// at the first error. The caller discards partial results on failure.
var workflowJSONOptions = jsonv2.JoinOptions(
	json.DefaultOptionsV1(),
	json.ReportErrorsWithLegacySemantics(false),
	jsonv2.WithUnmarshalers(jsonv2.JoinUnmarshalers(
		jsonv2.UnmarshalFunc(decodeParallelSteps),
		jsonv2.UnmarshalFromFunc(decodeWorkflowParameter),
	)),
)

var inlineStepOptions = jsonv2.JoinOptions(
	json.DefaultOptionsV1(),
	json.ReportErrorsWithLegacySemantics(false),
	jsonv2.WithUnmarshalers(jsonv2.JoinUnmarshalers(
		jsonv2.UnmarshalFromFunc(decodeInlineSteps),
		jsonv2.UnmarshalFromFunc(decodeWorkflowStep),
		jsonv2.UnmarshalFromFunc(decodeWorkflowParameter),
	)),
)

// UnmarshalWorkflowJSON decodes a workflow, embedded spec or schedule using
// the case-insensitive field matching of encoding/json.
func UnmarshalWorkflowJSON(data []byte, into any) error {
	return jsonv2.Unmarshal(data, into, workflowJSONOptions)
}

// The Kubernetes client matches field names exactly. Argo's own JSON methods
// use encoding/json even within a Kubernetes response.
func unmarshalKubernetesWorkflow(data []byte, into any) error {
	// Preserve Kubernetes diagnostics for missing or non-object input.
	if value := bytes.TrimSpace(data); len(value) == 0 || value[0] != '{' {
		return kjson.Unmarshal(data, into)
	}
	return jsonv2.Unmarshal(data, into, workflowJSONOptions, jsonv2.MatchCaseInsensitiveNames(false))
}

func unmarshalInformerObject(data []byte, obj runtime.Object) error {
	if wf, ok := obj.(*workflowapi.Workflow); ok {
		return unmarshalKubernetesWorkflow(data, wf)
	}
	// ScheduledWorkflow contains untyped data. Preserve Kubernetes int64 values.
	return kjson.Unmarshal(data, obj)
}

// Argo first unmarshals each group into generic maps. This also rejects
// numbers outside float64 range, including those in opaque items. Keep that
// check once per outer group without building a second copy of the tree.
func decodeParallelSteps(data []byte, group *workflowapi.ParallelSteps) error {
	if err := consumeArgoValue(jsontext.NewDecoder(bytes.NewBuffer(data), json.DefaultOptionsV1())); err != nil {
		return err
	}
	return jsonv2.Unmarshal(data, &group.Steps, inlineStepOptions)
}

// Reuse the enclosing decoder for every nested group. Otherwise each inline
// template reparses all of its descendants.
func decodeInlineSteps(dec *jsontext.Decoder, group *workflowapi.ParallelSteps) error {
	return jsonv2.UnmarshalDecode(dec, &group.Steps)
}

var workflowStepFields = func() map[string]int {
	fields := make(map[string]int)
	for field := range reflect.TypeFor[workflowapi.WorkflowStep]().Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "" || name == "-" {
			continue
		}
		fields[name] = field.Index[0]
	}
	return fields
}()

// Only WorkflowStep's immediate keys are strict and case-sensitive. Options
// rejecting unknown members recursively would also reject valid extensions
// in fields such as inline templates.
func decodeWorkflowStep(dec *jsontext.Decoder, step *workflowapi.WorkflowStep) error {
	token, err := dec.ReadToken()
	if err != nil {
		return err
	}
	switch token.Kind() {
	case 'n':
		return nil
	case '{':
	default:
		return errors.New("expected a workflow step object")
	}
	value := reflect.ValueOf(step).Elem()
	for dec.PeekKind() != '}' {
		key, err := dec.ReadToken()
		if err != nil {
			return err
		}
		idx, ok := workflowStepFields[key.String()]
		if !ok {
			return fmt.Errorf("json: unknown field %q", key.String())
		}
		if err := jsonv2.UnmarshalDecode(dec, value.Field(idx).Addr().Interface()); err != nil {
			return err
		}
	}
	_, err = dec.ReadToken()
	return err
}

// Argo ignores non-scalar parameter values after decoding them into any.
// Preserve this behavior while stopping at the first invalid number.
func decodeWorkflowParameter(dec *jsontext.Decoder, _ *workflowapi.AnyString) error {
	switch dec.PeekKind() {
	case '[', '{':
		return consumeArgoValue(dec)
	default:
		return errors.ErrUnsupported
	}
}

// consumeArgoValue checks the numeric conversions of an encoding/json
// interface value without allocating maps, lists, or ignored strings.
func consumeArgoValue(dec *jsontext.Decoder) error {
	depth := dec.StackDepth()
	for {
		token, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if token.Kind() == '0' {
			if _, err := token.Float(); err != nil {
				return err
			}
		}
		if dec.StackDepth() == depth {
			return nil
		}
	}
}

// sigs.k8s.io/yaml uses the target type to coerce scalars, for example
// numeric label values to strings. Let it inspect the real Workflow during
// conversion and install the custom JSON method only for the decode phase.
func unmarshalWorkflowYAML(data []byte, wf *workflowapi.Workflow) error {
	var target any = wf
	return yaml.Unmarshal(data, &target, func(d *json.Decoder) *json.Decoder {
		target = (*workflowYAMLTarget)(wf)
		return d
	})
}

type workflowYAMLTarget workflowapi.Workflow

func (w *workflowYAMLTarget) UnmarshalJSON(data []byte) error {
	workflow := (*workflowapi.Workflow)(w)
	if len(data) > 0 && data[0] != '{' {
		// Retain the original YAML error for non-object input.
		return json.Unmarshal(data, workflow)
	}
	return UnmarshalWorkflowJSON(data, workflow)
}
