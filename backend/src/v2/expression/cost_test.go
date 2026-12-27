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

package expression

import (
	"strings"
	"testing"

	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/overloads"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/stretchr/testify/require"
)

func TestSizeUsesByteLength(t *testing.T) {
	// Two runes, six bytes: rune counting would return 2.
	require.Equal(t, uint64(6), size(types.String("日本")))
	require.Equal(t, uint64(1), size(types.String("")))
	require.Equal(t, uint64(3), size(types.Bytes("abc")))
}

func TestStringComparisonsArePricedByEstimator(t *testing.T) {
	big := types.String(strings.Repeat("a", 1<<20))
	small := types.String("z")
	for _, c := range []struct{ function, overloadID string }{
		{operators.Less, ""},
		{operators.Less, overloads.LessString},
		{operators.LessEquals, overloads.LessEqualsString},
		{operators.Greater, overloads.GreaterString},
		{operators.GreaterEquals, overloads.GreaterEqualsString},
		{operators.Equals, overloads.Equals},
		{operators.NotEquals, overloads.NotEquals},
	} {
		cost := sizeCostEstimator{}.CallCost(c.function, c.overloadID, []ref.Val{big, small}, nil)
		require.NotNil(t, cost, "%s (%q)", c.function, c.overloadID)
		require.Equal(t, uint64(1), *cost, "%s (%q) is charged by the shorter operand", c.function, c.overloadID)
	}

	for _, other := range []ref.Val{types.Int(1), types.Bytes("x")} {
		for _, args := range [][]ref.Val{{big, other}, {other, big}} {
			cost := sizeCostEstimator{}.CallCost(operators.NotEquals, overloads.NotEquals, args, nil)
			require.NotNil(t, cost, "string compared with %s", other.Type())
			require.Equal(t, uint64(1), *cost)
		}
	}

	// Other operands keep CEL's default costs.
	require.Nil(t, sizeCostEstimator{}.CallCost(operators.Equals, overloads.Equals, []ref.Val{types.Int(1), types.Int(1)}, nil))
}
