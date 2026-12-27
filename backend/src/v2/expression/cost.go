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

// sizeCostEstimator prices +, in, string comparisons and equality, size() of
// strings and conversions from strings by operand size.
// CEL picks runtime costs by overload ID, which is empty when operand types are
// unknown (parameter values, parseJson results, struct fields), so these calls
// would cost 1 at any size and doubling a value with + would go unbudgeted.
// CEL never prices double(), int(), uint(), duration() or timestamp() parsing,
// so those are charged for typed strings too.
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
	case operators.Equals, operators.NotEquals,
		operators.Less, operators.LessEquals, operators.Greater, operators.GreaterEquals:
		// CEL's own estimate counts the runes of both strings but charges only the
		// shorter one, so price typed strings here too.
		if len(args) == 2 && sameTextType(args[0], args[1]) {
			return costOf(1 + min(size(args[0]), size(args[1]))/stringCostDivisor)
		}
	case overloads.TypeConvertBytes, overloads.TypeConvertString:
		// Converting copies the value. CEL prices these itself when the type is known.
		if overloadID == "" && len(args) == 1 {
			return costOf(1 + size(args[0])/stringCostDivisor)
		}
	case overloads.TypeConvertDouble, overloads.TypeConvertInt, overloads.TypeConvertUint,
		overloads.TypeConvertDuration, overloads.TypeConvertTimestamp:
		// Parsing a string scans it. CEL prices none of these, typed or not.
		if len(args) == 1 && args[0].Type() == types.StringType {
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

// size uses byte length for strings: their Size() counts runes, which scans
// the whole string.
func size(v ref.Val) uint64 {
	switch v := v.(type) {
	case types.String:
		return max(uint64(len(v)), 1)
	case types.Bytes:
		return max(uint64(len(v)), 1)
	}
	if s, ok := v.(traits.Sizer); ok {
		if n, ok := s.Size().(types.Int); ok && n > 0 {
			return uint64(n)
		}
	}
	return 1
}

func sameTextType(a, b ref.Val) bool {
	return a.Type() == b.Type() && (a.Type() == types.StringType || a.Type() == types.BytesType)
}

func costOf(c uint64) *uint64 {
	return &c
}
