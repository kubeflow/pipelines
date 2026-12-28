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

// sizeCostEstimator prices +, in on lists and maps, comparisons and equality
// involving strings, size() of strings and conversions from strings by operand
// size.
// CEL picks runtime costs by overload ID, which is empty when operand types are
// unknown (parameter values, parseJson results, struct fields), so these calls
// would cost 1 at any size and doubling a value with + would go unbudgeted.
// CEL never prices double(), int(), uint(), duration(), timestamp() or bool()
// parsing, so those are charged for typed strings too.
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
			return costOf(1 + size(args[1]) + comparedBytes(args[0], args[1])/stringCostDivisor)
		}
		// A map lookup hashes the key.
		if len(args) == 2 && args[1].Type() == types.MapType && isText(args[0]) {
			return costOf(1 + size(args[0])/stringCostDivisor)
		}
	case operators.Equals, operators.NotEquals,
		operators.Less, operators.LessEquals, operators.Greater, operators.GreaterEquals:
		// CEL's own estimate counts the runes of any string operand but charges
		// only the shorter one, so price these whenever a string or bytes value
		// is involved, typed or not.
		if len(args) == 2 && (isText(args[0]) || isText(args[1])) {
			return costOf(1 + min(size(args[0]), size(args[1]))/stringCostDivisor)
		}
	case overloads.TypeConvertBytes, overloads.TypeConvertString:
		// Converting copies the value. CEL prices these itself when the type is known.
		if overloadID == "" && len(args) == 1 {
			return costOf(1 + size(args[0])/stringCostDivisor)
		}
	case overloads.TypeConvertDouble, overloads.TypeConvertInt, overloads.TypeConvertUint,
		overloads.TypeConvertDuration, overloads.TypeConvertTimestamp, overloads.TypeConvertBool:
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

// maxComparedBytes is where comparedBytes stops scanning: past it the charge
// already exceeds the whole budget.
const maxComparedBytes = MaxEvaluationCost * stringCostDivisor

// comparedBytes is how much string data an in check on a list can scan: for
// each element of the same type and length as v, the leading bytes they share.
// Go compares lengths first, so elements of other lengths are not scanned.
func comparedBytes(v, list ref.Val) uint64 {
	l, ok := list.(traits.Lister)
	if !ok || !isText(v) {
		return 0
	}
	var total uint64
	for it := l.Iterator(); it.HasNext() == types.True && total < maxComparedBytes; {
		var n, length uint64
		switch e := it.Next().(type) {
		case types.String:
			if s, ok := v.(types.String); ok && len(s) == len(e) {
				n, length = sharedPrefix(s, e, maxComparedBytes-total), uint64(len(s))
			}
		case types.Bytes:
			if b, ok := v.(types.Bytes); ok && len(b) == len(e) {
				n, length = sharedPrefix(b, e, maxComparedBytes-total), uint64(len(b))
			}
		}
		total += n
		if length > 0 && n == length {
			// in stops at the first match.
			break
		}
	}
	return total
}

// sharedPrefix counts the leading bytes a and b share, up to limit.
func sharedPrefix[T ~string | ~[]byte](a, b T, limit uint64) uint64 {
	var n uint64
	for n < uint64(len(a)) && n < limit && a[n] == b[n] {
		n++
	}
	return n
}

func isText(v ref.Val) bool {
	return v.Type() == types.StringType || v.Type() == types.BytesType
}

func costOf(c uint64) *uint64 {
	return &c
}
