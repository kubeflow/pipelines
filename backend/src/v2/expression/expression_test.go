package expression_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/expression"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestSelect(t *testing.T) {
	arr := []interface{}{
		1.1, 1.2, 1.3,
	}
	map1 := map[string]interface{}{
		"a": "A",
		"b": "B",
	}
	map2 := map[string]interface{}{
		"nested": map1,
		"bool":   true,
		"double": 1.3,
		"int":    10,
		"str":    "abcdefg",
		"list":   arr,
	}
	struct1, _ := structpb.NewStruct(map1)
	struct2, _ := structpb.NewStruct(map2)
	list1, _ := structpb.NewList(arr)
	tt := []struct {
		name       string
		input      *structpb.Value
		expression string
		output     *structpb.Value
		err        string
	}{{
		input:      structpb.NewStringValue("Hello,World!"),
		expression: "string_value",
		output:     structpb.NewStringValue("Hello,World!"),
	}, {
		input:      structpb.NewStringValue("[1.1,1.2,1.3]"),
		expression: "parseJson(string_value)[0]",
		output:     structpb.NewNumberValue(1.1),
	}, {
		input:      structpb.NewStringValue("invalidjson"),
		expression: "parseJson(string_value)",
		err:        "failed to unmarshal JSON",
	}, {
		input:      structpb.NewNullValue(),
		expression: "string_value",
		output:     structpb.NewStringValue(""),
	}, {
		input:      structpb.NewStringValue("Hello"),
		expression: "struct_value",
		err:        "no such attribute",
	}, {
		input:      structpb.NewStructValue(struct1),
		expression: "struct_value.a",
		output:     structpb.NewStringValue("A"),
	}, {
		input:      structpb.NewStructValue(struct1),
		expression: "struct_value.c",
		err:        "no such key: c",
	}, {
		name:       "select_list_field_from_struct",
		input:      structpb.NewStructValue(struct2),
		expression: "struct_value.list",
		output:     structpb.NewListValue(list1),
	}, {
		name:       "select_nested_struct",
		input:      structpb.NewStructValue(struct2),
		expression: "struct_value.nested",
		output:     structpb.NewStructValue(struct1),
	}, {
		name:       "select_nested_field",
		input:      structpb.NewStructValue(struct2),
		expression: "struct_value.nested.b",
		output:     structpb.NewStringValue("B"),
	}, {
		name:       "select_map_result",
		input:      structpb.NewStringValue("[1, 2, 3]"),
		expression: "parseJson(string_value).map(x, x * 2.0)",
		output:     mustValue(t, []interface{}{2.0, 4.0, 6.0}),
	}, {
		name:       "select_filter_result",
		input:      structpb.NewStringValue("[1, 2, 3]"),
		expression: "parseJson(string_value).filter(x, x > 1.0)",
		output:     mustValue(t, []interface{}{2.0, 3.0}),
	}, {
		name:       "select_list_literal",
		input:      structpb.NewStringValue(""),
		expression: "[1, 'a', true]",
		output:     mustValue(t, []interface{}{1.0, "a", true}),
	}, {
		name:       "select_map_literal_with_nested_list",
		input:      structpb.NewStringValue("[1, 2]"),
		expression: "{'items': parseJson(string_value).map(x, {'v': x})}",
		output: mustValue(t, map[string]interface{}{
			"items": []interface{}{
				map[string]interface{}{"v": 1.0},
				map[string]interface{}{"v": 2.0},
			},
		}),
	}, {
		name:       "select_map_with_non_string_keys",
		input:      structpb.NewStringValue(""),
		expression: "{1: 'a'}",
		err:        "failed to convert result to protobuf.Value",
	}, {
		// Shared sublists are copied on conversion, so each level doubles the result.
		name:       "select_chained_map_with_shared_sublists",
		input:      structpb.NewStringValue(""),
		expression: "[0].map(a, [a, a]).map(a, [a, a])",
		output:     mustValue(t, []interface{}{[]interface{}{[]interface{}{0.0, 0.0}, []interface{}{0.0, 0.0}}}),
	}, {
		name:       "select_concatenated_list_keeps_number_encoding",
		input:      structpb.NewStringValue("[1]"),
		expression: "parseJson(string_value) + [9007199254740993]",
		output:     mustValue(t, []interface{}{1.0, 9007199254740992.0}),
	}, {
		name:       "select_large_int_scalar_is_a_number",
		input:      structpb.NewStringValue(""),
		expression: "9007199254740993",
		output:     structpb.NewNumberValue(9007199254740992),
	}, {
		// CEL's JSON conversion keeps integers above 2^53 exact, as strings.
		name:       "select_large_int_in_cel_list_is_a_string",
		input:      structpb.NewStringValue(""),
		expression: "[1, 9007199254740993]",
		output:     mustValue(t, []interface{}{1.0, "9007199254740993"}),
	}, {
		name:       "select_bytes_in_cel_list_are_base64",
		input:      structpb.NewStringValue(""),
		expression: "[b'ab']",
		output:     mustValue(t, []interface{}{"YWI="}),
	}}
	for _, test := range tt {
		name := test.name
		if name == "" {
			name = fmt.Sprintf("expr.Select(value={%+v},expression=%q)", test.input, test.expression)
		}
		t.Run(name, func(t *testing.T) {
			expr, err := expression.New()
			if err != nil {
				t.Fatal(err)
			}
			got, err := expr.Select(test.input, test.expression)
			if test.err != "" {
				if err == nil {
					t.Fatalf("got {%+v}, but expected to fail with %q, but ", got, test.err)
				}
				if !strings.Contains(err.Error(), test.err) {
					t.Fatalf("failed with %q, but does not contain %q", err.Error(), test.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(test.output, got) {
				t.Errorf("got:{%+v}\ndiff: %s", got, cmp.Diff(test.output, got, protocmp.Transform()))
			}
		})
	}
}

func TestCondition(t *testing.T) {
	input := &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{
			Artifacts: map[string]*pipelinespec.ArtifactList{"model": {
				Artifacts: []*pipelinespec.RuntimeArtifact{{
					Name: "model",
					Type: &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{
						SchemaTitle: "system.Model",
					}},
					Uri: "gs://pipeline-root/abcdefgh",
					Metadata: &structpb.Struct{
						Fields: map[string]*structpb.Value{
							"accuracy": structpb.NewNumberValue(0.95),
						},
					},
				}},
			}},
			ParameterValues: map[string]*structpb.Value{"type": structpb.NewStringValue("foo"), "num": structpb.NewNumberValue(1)},
		},
	}
	tt := []struct {
		name      string
		input     *pipelinespec.ExecutorInput
		condition string
		output    bool
		err       string
	}{{
		input:     &pipelinespec.ExecutorInput{},
		condition: "inputs.parameter_values['type']=='foo'",
		err:       "no such key", // TODO(Bobgy): should this be false instead?
	}, {
		input:     input,
		condition: "inputs.parameter_values['type']=='foo'",
		output:    true,
	}, {
		input:     input,
		condition: "inputs.parameter_values['type']=='foo2'",
		output:    false,
	}, {
		name:      "errorOnTypeMismatch",
		input:     input,
		condition: "inputs.parameter_values['num'] == 1",
		// https://github.com/google/cel-spec/blob/master/doc/langdef.md#numbers
		// overload double and integer is now supported, so the result is true
		output: true,
	}, {
		input:     input,
		condition: "inputs.parameter_values['type']=='foo' && inputs.parameter_values['num'] == 1.0",
		output:    true,
	}, {
		input:     input,
		condition: "inputs.artifacts['model'].artifacts[0].metadata['accuracy']*100.0 > 90.0",
		output:    true,
	}, {
		input:     input,
		condition: "inputs.artifacts['model'].artifacts[0].metadata['accuracy']*100.0 <= 90.0",
		output:    false,
	}}
	for _, test := range tt {
		name := test.name
		if name == "" {
			name = fmt.Sprintf("expr.Condition(condition=%q, {%+v})", test.condition, test.input)
		}
		t.Run(name, func(t *testing.T) {
			expr, err := expression.New()
			if err != nil {
				t.Fatal(err)
			}
			got, err := expr.Condition(test.input, test.condition)
			if test.err != "" {
				if err == nil {
					t.Fatalf("got {%+v}, but expected to fail with %q, but ", got, test.err)
				}
				if !strings.Contains(err.Error(), test.err) {
					t.Fatalf("failed with %q, but does not contain %q", err.Error(), test.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if test.output != got {
				t.Errorf("expected %v, but got %v", test.output, got)
			}
		})
	}
}

func mustValue(t *testing.T, v interface{}) *structpb.Value {
	t.Helper()
	value, err := structpb.NewValue(v)
	if err != nil {
		t.Fatal(err)
	}
	return value
}
