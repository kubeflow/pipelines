// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package expression_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/expression"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

const costLimitMessage = "exceeded the evaluation cost limit"

func jsonIntList(t *testing.T, n int) string {
	t.Helper()
	items := make([]int, n)
	for i := range items {
		items[i] = i
	}
	b, err := json.Marshal(items)
	require.NoError(t, err)
	return string(b)
}

func conditionInput(params map[string]string) *pipelinespec.ExecutorInput {
	values := make(map[string]*structpb.Value, len(params))
	for k, v := range params {
		values[k] = structpb.NewStringValue(v)
	}
	return &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{ParameterValues: values},
	}
}

// TestCompilerGeneratedExpressions checks that the forms of trigger condition
// and parameter selector the KFP SDK generates keep evaluating as before.
// The expressions are taken from the compiled pipelines under test_data.
func TestCompilerGeneratedExpressions(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)

	input := conditionInput(map[string]string{
		"pipelinechannel--flip-coin-Output":            "heads",
		"pipelinechannel--flip-three-sided-die-Output": "tails",
		"pipelinechannel--int-0-to-9999-Output":        "7000",
		"pipelinechannel--loop-item-param-1":           "3",
		"pipelinechannel--threshold":                   "2",
	})
	input.Inputs.ParameterValues["pipelinechannel--pick_a"] = structpb.NewBoolValue(true)

	conditions := []struct {
		condition string
		want      bool
	}{
		{`inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads'`, true},
		{`!(inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads')`, false},
		{`inputs.parameter_values['pipelinechannel--pick_a'] == true`, true},
		{`!(inputs.parameter_values['pipelinechannel--flip-three-sided-die-Output'] == 'heads') && inputs.parameter_values['pipelinechannel--flip-three-sided-die-Output'] == 'tails'`, true},
		{`!(int(inputs.parameter_values['pipelinechannel--int-0-to-9999-Output']) < 5000) && int(inputs.parameter_values['pipelinechannel--int-0-to-9999-Output']) > 5000`, true},
		{`int(inputs.parameter_values['pipelinechannel--loop-item-param-1']) >= int(inputs.parameter_values['pipelinechannel--threshold'])`, true},
	}
	for _, tc := range conditions {
		t.Run(tc.condition, func(t *testing.T) {
			got, err := expr.Condition(input, tc.condition)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	item := structpb.NewStringValue(`{"A_a": "heads", "B_b": 2}`)
	selectors := []struct {
		selector string
		want     *structpb.Value
	}{
		{`parseJson(string_value)["A_a"]`, structpb.NewStringValue("heads")},
		{`parseJson(string_value)["B_b"]`, structpb.NewNumberValue(2)},
	}
	for _, tc := range selectors {
		t.Run(tc.selector, func(t *testing.T) {
			got, err := expr.Select(item, tc.selector)
			require.NoError(t, err)
			require.Equal(t, tc.want.AsInterface(), got.AsInterface())
		})
	}
}

func TestLegitimateCustomExpressionsWithinBudget(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)

	list := structpb.NewStringValue(jsonIntList(t, 10000))
	for _, selector := range []string{
		`parseJson(string_value).map(x, x * 2.0).size()`,
		`parseJson(string_value).filter(x, x > 5000.0).size()`,
		`size(parseJson(string_value))`,
	} {
		t.Run(selector, func(t *testing.T) {
			_, err := expr.Select(list, selector)
			require.NoError(t, err)
		})
	}

	input := conditionInput(map[string]string{"items": jsonIntList(t, 10000)})
	got, err := expr.Condition(input, `parseJson(inputs.parameter_values['items']).exists(x, x == 9999.0)`)
	require.NoError(t, err)
	require.True(t, got)
}

func TestSelectRejectsExpensiveExpression(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)

	selector := `parseJson(string_value).map(x, parseJson(string_value).map(y, y)).size()`
	_, err = expr.Select(structpb.NewStringValue(jsonIntList(t, 1000)), selector)
	require.Error(t, err)
	require.Contains(t, err.Error(), costLimitMessage)
	// The driver's resolver names the selector, so Select does not repeat it.
	require.NotContains(t, err.Error(), selector)
}

func TestConditionRejectsExpensiveExpression(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)

	input := conditionInput(map[string]string{"items": jsonIntList(t, 1000)})
	condition := `parseJson(inputs.parameter_values['items']).exists(x, parseJson(inputs.parameter_values['items']).exists(y, y == -1.0))`
	_, err = expr.Condition(input, condition)
	require.Error(t, err)
	require.Contains(t, err.Error(), costLimitMessage)
	require.Contains(t, err.Error(), "trigger condition")
	require.Contains(t, err.Error(), condition, "error should identify the condition")
}

// TestParseJsonIsChargedByInputSize checks that repeated parses of a large
// string count against the budget. Without per-byte charging, CEL counts each
// parseJson call as cost 1 and this expression costs only a few thousand.
func TestParseJsonIsChargedByInputSize(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)

	input := conditionInput(map[string]string{
		"items": jsonIntList(t, 1000),
		"blob":  `"` + strings.Repeat("a", 200000) + `"`,
	})
	_, err = expr.Condition(input, `parseJson(inputs.parameter_values['items']).all(x, size(parseJson(inputs.parameter_values['blob'])) > 0)`)
	require.Error(t, err)
	require.Contains(t, err.Error(), costLimitMessage)
}

func TestParseJsonInputSizeLimit(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)
	jsonOfSize := func(n int) *structpb.Value {
		return structpb.NewStringValue(`{"key": 1, "pad": "` + strings.Repeat("a", n) + `"}`)
	}

	got, err := expr.Select(jsonOfSize(9<<20), `parseJson(string_value)["key"]`)
	require.NoError(t, err)
	require.Equal(t, float64(1), got.GetNumberValue())

	_, err = expr.Select(jsonOfSize(11<<20), `parseJson(string_value)["key"]`)
	require.ErrorContains(t, err, "over the limit of 10000000 bytes")
	require.NotContains(t, err.Error(), costLimitMessage)
}

func TestExpressionLengthLimit(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)

	long := "1" + strings.Repeat(" + 1", expression.MaxExpressionLength/4)
	require.Greater(t, len(long), expression.MaxExpressionLength)

	_, err = expr.Select(structpb.NewStringValue(""), long)
	require.Error(t, err)
	require.Contains(t, err.Error(), "size exceeds limit")

	_, err = expr.Condition(conditionInput(nil), long+" > 0")
	require.Error(t, err)
	require.Contains(t, err.Error(), "trigger condition")
	require.Contains(t, err.Error(), "size exceeds limit")
}

func TestErrorsIdentifyExpression(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)

	t.Run("compile error", func(t *testing.T) {
		_, err := expr.Condition(conditionInput(nil), "inputs.parameter_values[")
		require.Error(t, err)
		require.Contains(t, err.Error(), `trigger condition "inputs.parameter_values["`)
	})
	t.Run("compile error of a long expression keeps only the position and message", func(t *testing.T) {
		long := "inputs.parameter_values['" + strings.Repeat("x", 300) + "'] == undeclared"
		_, err := expr.Condition(conditionInput(nil), long)
		require.Error(t, err)
		require.Contains(t, err.Error(), "ERROR: 1:")
		require.Contains(t, err.Error(), "undeclared reference to 'undeclared'")
		require.NotContains(t, err.Error(), long)
		require.Less(t, len(err.Error()), 500)

		_, err = expr.Select(structpb.NewStringValue(""), long)
		require.Error(t, err)
		require.Contains(t, err.Error(), "undeclared reference to 'undeclared'")
		require.Less(t, len(err.Error()), 250)
	})
	t.Run("invalid JSON", func(t *testing.T) {
		condition := "parseJson(inputs.parameter_values['p']) == 1"
		_, err := expr.Condition(conditionInput(map[string]string{"p": "not json"}), condition)
		require.Error(t, err)
		require.Contains(t, err.Error(), `trigger condition "`+condition+`"`)
		require.Contains(t, err.Error(), "failed to unmarshal JSON")
	})
	t.Run("long expression is truncated", func(t *testing.T) {
		long := "inputs.parameter_values['" + strings.Repeat("x", 500) + "'] == 'y'"
		_, err := expr.Condition(conditionInput(nil), long)
		require.Error(t, err)
		require.NotContains(t, err.Error(), long)
		require.Contains(t, err.Error(), "...")
	})
	t.Run("truncation keeps multi-byte characters whole", func(t *testing.T) {
		// Byte 200 falls inside the first three-byte character.
		prefix := "inputs.parameter_values['" + strings.Repeat("a", 174)
		require.Len(t, prefix, 199)
		_, err := expr.Condition(conditionInput(nil), prefix+strings.Repeat("日", 20)+"'] == 'y'")
		require.Error(t, err)
		require.Contains(t, err.Error(), `aaaa..."`)
		require.NotContains(t, err.Error(), `\x`, "a character was cut in half")
	})
	t.Run("result conversion", func(t *testing.T) {
		_, err := expr.Select(structpb.NewStringValue(""), "duration('1s')")
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to convert result to protobuf.Value")
	})
	t.Run("non-bool condition", func(t *testing.T) {
		condition := "inputs.parameter_values['p']"
		_, err := expr.Condition(conditionInput(map[string]string{"p": "yes"}), condition)
		require.Error(t, err)
		require.Contains(t, err.Error(), `trigger condition "`+condition+`"`)
		require.Contains(t, err.Error(), "return type is not bool")
	})
	t.Run("non-bool condition does not repeat a large value", func(t *testing.T) {
		big := strings.Repeat("a", 1<<20)
		_, err := expr.Condition(conditionInput(map[string]string{"p": big}), "inputs.parameter_values['p']")
		require.ErrorContains(t, err, "return type is not bool, got string")
		require.Less(t, len(err.Error()), 500)
	})
}

// doubled wraps e in depth one-element map() calls, each doubling its value
// with +.
func doubled(e string, depth int) string {
	for i := 0; i < depth; i++ {
		e = "[" + e + "].map(a, a + a)[0]"
	}
	return e
}

func TestDoublingIsChargedBySize(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)
	stringInput := conditionInput(map[string]string{"s": strings.Repeat("x", 10)})
	listInput := conditionInput(map[string]string{"l": "[1, 2, 3, 4]"})

	t.Run("string concatenation in a condition", func(t *testing.T) {
		_, err := expr.Condition(stringInput, "size("+doubled("inputs.parameter_values['s']", 23)+") > 0")
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("list concatenation in a selector", func(t *testing.T) {
		_, err := expr.Select(structpb.NewStringValue("[1, 2, 3, 4]"), doubled("parseJson(string_value)", 20))
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("in on a concatenated list", func(t *testing.T) {
		_, err := expr.Condition(listInput, "-1.0 in "+doubled("parseJson(inputs.parameter_values['l'])", 24))
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("ordering comparison on large strings", func(t *testing.T) {
		big := strings.Repeat("a", 1<<20)
		input := conditionInput(map[string]string{"l": jsonIntList(t, 1000), "a": big, "b": big[:len(big)-1] + "b"})
		_, err := expr.Condition(input, "parseJson(inputs.parameter_values['l']).all(x, inputs.parameter_values['a'] < inputs.parameter_values['b'])")
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("small doubling is allowed", func(t *testing.T) {
		got, err := expr.Condition(stringInput, "size("+doubled("inputs.parameter_values['s']", 10)+") > 0")
		require.NoError(t, err)
		require.True(t, got)
	})
}

func TestConversionsAndSizeAreChargedBySize(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)
	big := strings.Repeat("a", 1<<20)
	input := conditionInput(map[string]string{"l": jsonIntList(t, 1000), "big": big, "num": "7"})
	input.Inputs.ParameterValues["n"] = structpb.NewNumberValue(7)
	loop := "parseJson(inputs.parameter_values['l'])"

	t.Run("bytes() copies kept by map()", func(t *testing.T) {
		_, err := expr.Condition(input, "size("+loop+".map(x, bytes(inputs.parameter_values['big']))) > 0")
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("string() in a loop", func(t *testing.T) {
		_, err := expr.Condition(input, loop+".all(x, string(inputs.parameter_values['big']) != '')")
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("size() of a large string in a loop", func(t *testing.T) {
		_, err := expr.Condition(input, loop+".all(x, size(inputs.parameter_values['big']) > 0)")
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("string() of a small parameter is allowed", func(t *testing.T) {
		// The SDK may wrap numeric channels in string() in conditions.
		got, err := expr.Condition(input, "string(inputs.parameter_values['n']) == '7'")
		require.NoError(t, err)
		require.True(t, got)
	})
	t.Run("bool() of a large string in a loop", func(t *testing.T) {
		// The conversion fails, and || absorbs the error, so the loop runs on.
		_, err := expr.Condition(input, loop+".all(x, bool(inputs.parameter_values['big']) || true)")
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("in on a map with a large key in a loop", func(t *testing.T) {
		_, err := expr.Condition(input, loop+".all(x, !(inputs.parameter_values['big'] in {'a': 1}))")
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("in on a list holding a large string in a loop", func(t *testing.T) {
		// Same length and a long shared prefix, so every check scans both strings.
		input := conditionInput(map[string]string{"l": jsonIntList(t, 1000), "big": big, "other": big[1:] + "b"})
		_, err := expr.Condition(input, loop+".all(x, !(inputs.parameter_values['big'] in [inputs.parameter_values['other']]))")
		require.ErrorContains(t, err, costLimitMessage)
	})
	t.Run("in on a list of short strings in a loop is allowed", func(t *testing.T) {
		input := conditionInput(map[string]string{"l": jsonIntList(t, 1000), "region": "us-central1"})
		got, err := expr.Condition(input, loop+".all(x, inputs.parameter_values['region'] in ['us-central1', 'us-east1', 'europe-west1'])")
		require.NoError(t, err)
		require.True(t, got)
	})
	t.Run("comparing a large string with another type keeps its result", func(t *testing.T) {
		got, err := expr.Condition(input, "inputs.parameter_values['big'] != 1 && !(inputs.parameter_values['big'] == b'x')")
		require.NoError(t, err)
		require.True(t, got)
	})
	t.Run("size() of a list is allowed", func(t *testing.T) {
		got, err := expr.Condition(input, "size("+loop+") == 1000")
		require.NoError(t, err)
		require.True(t, got)
	})

	// Leading zeros keep each value valid, so every call parses the whole string.
	zeros := strings.Repeat("0", 1<<20)
	parsed := conditionInput(map[string]string{
		"l":         jsonIntList(t, 1000),
		"number":    zeros + "1",
		"duration":  zeros + "1s",
		"timestamp": "2020-01-01T00:00:00." + zeros + "Z",
	})
	for _, c := range []struct{ conv, param, check string }{
		{"double", "number", "> 0.0"},
		{"int", "number", "> 0"},
		{"uint", "number", "> 0u"},
		{"duration", "duration", "> duration('0s')"},
		{"timestamp", "timestamp", "> timestamp('2000-01-01T00:00:00Z')"},
	} {
		param := "inputs.parameter_values['" + c.param + "']"
		t.Run(c.conv+"() of a large string in a loop", func(t *testing.T) {
			_, err := expr.Condition(parsed, loop+".all(x, "+c.conv+"("+param+") "+c.check+")")
			require.ErrorContains(t, err, costLimitMessage)
		})
		t.Run(c.conv+"() of a large typed string in a loop", func(t *testing.T) {
			// string() gives s a known type, so CEL resolves the conversion's overload.
			condition := "[string(" + param + ")].exists(s, " + loop + ".all(x, " + c.conv + "(s) " + c.check + "))"
			_, err := expr.Condition(parsed, condition)
			require.ErrorContains(t, err, costLimitMessage)
		})
	}
	t.Run("numeric conversions of small parameters are allowed", func(t *testing.T) {
		got, err := expr.Condition(input, "double(inputs.parameter_values['num']) == 7.0 && int(inputs.parameter_values['n']) == 7")
		require.NoError(t, err)
		require.True(t, got)
	})
}
