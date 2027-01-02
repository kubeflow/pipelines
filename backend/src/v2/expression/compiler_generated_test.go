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
	"testing"

	"github.com/kubeflow/pipelines/backend/src/v2/expression"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestCompilerGeneratedExpressions checks that the forms of trigger condition
// and parameter selector the KFP SDK generates keep evaluating as before.
// The expressions are taken from the compiled pipelines under test_data.
func TestCompilerGeneratedExpressions(t *testing.T) {
	expr, err := expression.New()
	require.NoError(t, err)

	input := conditionInput(map[string]string{
		"pipelinechannel--flip-coin-Output":            "heads",
		"pipelinechannel--flip-three-sided-die-Output": "tails",
	})
	// These are NUMBER_INTEGER and BOOLEAN parameters in those pipelines.
	input.Inputs.ParameterValues["pipelinechannel--int-0-to-9999-Output"] = structpb.NewNumberValue(7000)
	input.Inputs.ParameterValues["pipelinechannel--loop-item-param-1"] = structpb.NewNumberValue(3)
	input.Inputs.ParameterValues["pipelinechannel--threshold"] = structpb.NewNumberValue(2)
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
