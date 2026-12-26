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
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/overloads"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
)

// sizeCostEstimator prices +, in, ordering comparisons, size() of strings and
// bytes()/string() conversions by operand size.
// CEL picks runtime costs by overload ID, which is empty when operand types are
// unknown (parameter values, parseJson results, struct fields), so these calls
// would cost 1 at any size and doubling a value with + would go unbudgeted.
// CEL's defaults already price the other operations, so it returns nil for them.
type sizeCostEstimator struct{}

// stringCostDivisor matches CEL's cost of 0.1 per byte for string traversal.
const stringCostDivisor = 10

func (sizeCostEstimator) CallCost(function, overloadID string, args []ref.Val, result ref.Val) *uint64 {
	switch function {
	case operators.Add:
		switch result.Type() {
		case types.StringType, types.BytesType:
			return costOf(1 + size(result)/stringCostDivisor)
		case types.ListType:
			// Charge only the appended part: map() and filter() build their
			// result by appending one element per step.
			if len(args) == 2 {
				return costOf(1 + size(args[1]))
			}
		}
	case operators.In:
		if len(args) == 2 && args[1].Type() == types.ListType {
			return costOf(1 + size(args[1]))
		}
	case operators.Less, operators.LessEquals, operators.Greater, operators.GreaterEquals:
		if overloadID == "" && len(args) == 2 {
			return costOf(1 + min(size(args[0]), size(args[1]))/stringCostDivisor)
		}
	case overloads.TypeConvertBytes, overloads.TypeConvertString:
		// Converting copies the value.
		if overloadID == "" && len(args) == 1 {
			return costOf(1 + size(args[0])/stringCostDivisor)
		}
	case overloads.Size:
		// size() of a string counts its characters.
		if len(args) == 1 && args[0].Type() == types.StringType {
			return costOf(1 + size(args[0])/stringCostDivisor)
		}
	}
	return nil
}

func size(v ref.Val) uint64 {
	if s, ok := v.(traits.Sizer); ok {
		if n, ok := s.Size().(types.Int); ok && n > 0 {
			return uint64(n)
		}
	}
	return 1
}

func costOf(c uint64) *uint64 {
	return &c
}
