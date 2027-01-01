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
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/expression"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func conditionInput(params map[string]string) *pipelinespec.ExecutorInput {
	values := make(map[string]*structpb.Value, len(params))
	for k, v := range params {
		values[k] = structpb.NewStringValue(v)
	}
	return &pipelinespec.ExecutorInput{
		Inputs: &pipelinespec.ExecutorInput_Inputs{ParameterValues: values},
	}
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
	t.Run("non-bool condition names the CEL type", func(t *testing.T) {
		_, err := expr.Condition(conditionInput(nil), "[1, 2]")
		require.ErrorContains(t, err, "return type is not bool, got list")
	})
	t.Run("evaluation error does not repeat a large value", func(t *testing.T) {
		big := strings.Repeat("a", 1<<20)
		_, err := expr.Condition(conditionInput(map[string]string{"p": big}), "{'a': 1}[inputs.parameter_values['p']] == 1")
		require.ErrorContains(t, err, "evaluation error: no such key: aaaa")
		require.Less(t, len(err.Error()), 500)

		_, err = expr.Select(structpb.NewStringValue(big), "{'a': 1}[string_value]")
		require.ErrorContains(t, err, "evaluation error: no such key: aaaa")
		require.Less(t, len(err.Error()), 500)
	})
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{name: "short text is unchanged", text: "a == b", want: "a == b"},
		{name: "200 bytes is unchanged", text: strings.Repeat("a", 200), want: strings.Repeat("a", 200)},
		{name: "201 bytes is cut to 200", text: strings.Repeat("a", 201), want: strings.Repeat("a", 200) + "..."},
		{name: "the cut moves back to a character boundary", text: strings.Repeat("日", 67), want: strings.Repeat("日", 66) + "..."},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, expression.Truncate(test.text))
		})
	}
}
