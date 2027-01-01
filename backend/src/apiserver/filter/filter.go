// Copyright 2018 The Kubeflow Authors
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

// Package filter contains types and methods for parsing and applying filters to
// resources being queried by a ListXXX request.
package filter

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/Masterminds/squirrel"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/crd/kubernetes/v2beta1"
)

const filterMessage = "Filter %v is not implemented for Kubernetes pipeline store. Supported filters are eq, neq, in, and substring."

// Internal representation of a predicate.
type Predicate struct {
	operation string
	key       string
	value     interface{}
}

// Filter represents a filter that can be applied when querying an arbitrary API
// resource.
type Filter struct {
	// Previous servers compare token predicates with the original request by
	// structural equality. Keep their wire representation only when it differs.
	original *Filter

	eq  map[string][]interface{}
	neq map[string][]interface{}
	gt  map[string][]interface{}
	gte map[string][]interface{}
	lt  map[string][]interface{}
	lte map[string][]interface{}

	in map[string][]interface{}

	substring map[string][]interface{}

	// caseInsensitiveKeys holds the set of qualified column names (e.g.
	// "pipelines.Name") for which EQ/NEQ/IN comparisons should use
	// case-insensitive semantics (LOWER() in SQL, EqualFold in-memory).
	// Fields not in this set use exact comparison.
	// SUBSTRING always uses case-insensitive semantics regardless.
	caseInsensitiveKeys map[string]struct{}
}

// HasPredicates reports whether f carries at least one predicate. A filter
// parsed from an empty filter spec carries none, which lets callers tell a
// request that filtered on nothing from one that filtered on something.
func (f *Filter) HasPredicates() bool {
	if f == nil {
		return false
	}
	for _, m := range []map[string][]interface{}{
		f.eq, f.neq, f.gt, f.gte, f.lt, f.lte, f.in, f.substring,
	} {
		if len(m) > 0 {
			return true
		}
	}
	return false
}

func (f *Filter) isCaseInsensitive(key string) bool {
	if f.caseInsensitiveKeys == nil {
		return false
	}
	_, ok := f.caseInsensitiveKeys[key]
	return ok
}

// filterForMarshaling is a helper struct for marshaling Filter into JSON. This
// is needed as we don't want to export the fields in Filter.
type filterForMarshaling struct {
	EQ  map[string][]interface{}
	NEQ map[string][]interface{}
	GT  map[string][]interface{}
	GTE map[string][]interface{}
	LT  map[string][]interface{}
	LTE map[string][]interface{}

	IN map[string][]interface{}

	SUBSTRING map[string][]interface{}

	CaseInsensitiveKeys map[string]struct{} `json:",omitempty"`
}

// MarshalJSON implements JSON Marshaler for Filter.
func (f *Filter) MarshalJSON() ([]byte, error) {
	if f.original != nil {
		return f.original.MarshalJSON()
	}
	return json.Marshal(&filterForMarshaling{
		EQ:                  f.eq,
		NEQ:                 f.neq,
		GT:                  f.gt,
		GTE:                 f.gte,
		LT:                  f.lt,
		LTE:                 f.lte,
		IN:                  f.in,
		SUBSTRING:           f.substring,
		CaseInsensitiveKeys: f.caseInsensitiveKeys,
	})
}

// Read strings directly from page tokens and keep numbers exact until
// restoreNumbers has distinguished integers from floating-point values.
// Use the existing input slice without buffering a second copy.
var filterScalars = jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, value *any) error {
	switch d.PeekKind() {
	case jsontext.KindString:
		tok, err := d.ReadToken()
		if err != nil {
			return err
		}
		*value = tok.String()
	case jsontext.KindNumber:
		raw, err := d.ReadValue()
		if err != nil {
			return err
		}
		*value = json.Number(raw)
	default:
		return errors.ErrUnsupported
	}
	return nil
})

// UnmarshalJSON implements JSON Unmarshaler for Filter.
func (f *Filter) UnmarshalJSON(b []byte) error {
	ffm := filterForMarshaling{}
	err := jsonv2.Unmarshal(b, &ffm, json.DefaultOptionsV1(), jsonv2.WithUnmarshalers(filterScalars))
	if err != nil {
		return err
	}

	f.original = nil
	f.eq = ffm.EQ
	f.neq = ffm.NEQ
	f.gt = ffm.GT
	f.gte = ffm.GTE
	f.lt = ffm.LT
	f.lte = ffm.LTE
	f.in = ffm.IN
	f.substring = ffm.SUBSTRING
	f.caseInsensitiveKeys = ffm.CaseInsensitiveKeys

	// Keep integer precision before deduplication, including adjacent int64s
	// beyond the exact range of float64.
	for _, m := range []map[string][]any{f.eq, f.neq, f.gt, f.gte, f.lt, f.lte, f.substring} {
		for _, values := range m {
			if err := restoreNumbers(values); err != nil {
				return err
			}
		}
	}

	// Restore string lists so AddToSelect can apply LOWER() consistently.
	// Mixed and numeric lists are validated by normalizeComparisons.
	for k, vs := range f.in {
		for i, v := range vs {
			iface, ok := v.([]interface{})
			if !ok {
				if v == nil {
					// An empty repeated field may be encoded as null.
					f.in[k][i] = []string{}
					continue
				}
				return util.NewInvalidInputError("IN requires a list of scalar values")
			}
			if err := restoreNumbers(iface); err != nil {
				return err
			}
			if len(iface) > 0 {
				if _, ok := iface[0].(string); !ok {
					continue
				}
			}
			strs := make([]string, len(iface))
			allStrings := true
			for j, elem := range iface {
				s, isStr := elem.(string)
				if !isStr {
					allStrings = false
					break
				}
				strs[j] = s
			}
			if allStrings {
				f.in[k][i] = strs
			}
		}
	}

	return f.normalizeComparisons()
}

// ErrIntegerOutOfRange identifies integer filters that cannot be restored
// exactly, including int64 limits rounded by older page token encoders.
var ErrIntegerOutOfRange = errors.New("filter integer out of range")

func restoreNumbers(values []any) error {
	for i, v := range values {
		n, ok := v.(json.Number)
		if !ok {
			continue
		}
		if strings.ContainsAny(n.String(), ".eE") {
			value, err := n.Float64()
			if err != nil {
				return util.NewInvalidInputError("filter number out of range")
			}
			values[i] = value
			continue
		}
		value, err := n.Int64()
		if err != nil {
			return ErrIntegerOutOfRange
		}
		values[i] = value
	}
	return nil
}

// New creates a new Filter from parsing the API filter protocol buffer.
func New(filterProto *apiv2.Filter) (*Filter, error) {
	predicates, err := toPredicates(filterProto)
	if err != nil {
		return nil, err
	}
	return NewFromPredicate(predicates)
}

// NewWithKeyMap is like New, but takes an additional map and model name for mapping key names
// in the protocol buffer to an appropriate name for use when querying the
// model. For example, if the API name of a field is "name", the model name is "pipelines", and
// the equivalent column name is "Name", then filterProto with predicates against key "name"
// will be parsed as if the key value was "pipelines.Name".
func NewWithKeyMap(filterProto *apiv2.Filter, keyMap map[string]string, modelName string) (*Filter, error) {
	// Fully qualify column name to avoid "ambiguous column name" error.
	var modelNamePrefix string
	if modelName != "" {
		modelNamePrefix = modelName + "."
	}

	predicates, err := toPredicates(filterProto)
	if err != nil {
		return nil, err
	}

	for _, pred := range predicates {
		k, ok := keyMap[pred.key]
		if !ok {
			return nil, util.NewInvalidInputError("no support for filtering on unrecognized field %q", pred.key)
		}
		pred.key = modelNamePrefix + k
	}
	return NewFromPredicate(predicates)
}

// New creates a new Filter from parsed predicates.
func NewFromPredicate(predicates []*Predicate) (*Filter, error) {
	if len(predicates) == 0 {
		return nil, nil
	}

	f := &Filter{
		eq:        make(map[string][]interface{}, 0),
		neq:       make(map[string][]interface{}, 0),
		gt:        make(map[string][]interface{}, 0),
		gte:       make(map[string][]interface{}, 0),
		lt:        make(map[string][]interface{}, 0),
		lte:       make(map[string][]interface{}, 0),
		in:        make(map[string][]interface{}, 0),
		substring: make(map[string][]interface{}, 0),
	}

	if err := f.parsePredicates(predicates); err != nil {
		return nil, err
	}
	if err := f.normalizeComparisons(); err != nil {
		return nil, err
	}
	return f, nil
}

// Repeating an AND predicate adds no information. Remove exact duplicates
// before generating SQL or applying a filter to each Kubernetes object.
// Preserve order and let the database decide collation and numeric equality.
func (f *Filter) normalizeComparisons() error {
	for _, m := range []map[string][]any{f.eq, f.neq, f.gt, f.gte, f.lt, f.lte, f.substring} {
		for key, values := range m {
			for _, value := range values {
				if !isScalar(value) {
					return util.NewInvalidInputError("filter comparisons require scalar values")
				}
			}
			if unique := distinctValues(values, 0); unique != nil {
				f.preserveCriteria()
				m[key] = unique
			}
		}
	}
	// IN predicates for one key are intersected. Compact each list separately,
	// retaining both the original element order and the database's collation.
	for key, lists := range f.in {
		var compact []any
		for i, list := range lists {
			var values any
			switch v := list.(type) {
			case []string:
				values = distinctMembers(v)
			case []int32:
				values = distinctMembers(v)
			case []int64:
				values = distinctMembers(v)
			case []any:
				for _, item := range v {
					if !isScalar(item) {
						return util.NewInvalidInputError("filter lists must contain only scalar values")
					}
				}
				values = distinctMembers(v)
			default:
				continue
			}
			if values != nil {
				if compact == nil {
					f.preserveCriteria()
					compact = slices.Clone(lists)
				}
				compact[i] = values
			}
		}
		if compact != nil {
			f.in[key] = compact
		}
	}
	return nil
}

// Keep the full request for matching and reissuing legacy page tokens.
func (f *Filter) preserveCriteria() {
	if f.original != nil {
		return
	}
	f.original = &Filter{
		eq: maps.Clone(f.eq), neq: maps.Clone(f.neq),
		gt: maps.Clone(f.gt), gte: maps.Clone(f.gte),
		lt: maps.Clone(f.lt), lte: maps.Clone(f.lte),
		substring: maps.Clone(f.substring), in: maps.Clone(f.in),
		caseInsensitiveKeys: f.caseInsensitiveKeys,
	}
}

// Return an untyped nil for unchanged slices, including empty IN lists.
func distinctMembers[T comparable](values []T) any {
	if unique := distinctValues(values, len(values)); unique != nil {
		return unique
	}
	return nil
}

// Allocate a separate result only after finding a duplicate. Inputs can
// belong to the caller or be shared with the original page token.
func distinctValues[T comparable](values []T, capacity int) []T {
	if len(values) < 2 {
		return nil
	}
	seen := make(map[T]struct{}, capacity)
	var unique []T
	for i, v := range values {
		if _, ok := seen[v]; ok {
			if unique == nil {
				unique = slices.Clone(values[:i])
			}
			continue
		}
		seen[v] = struct{}{}
		if unique != nil {
			unique = append(unique, v)
		}
	}
	return unique
}

func isScalar(value any) bool {
	switch value.(type) {
	case nil, string, bool, float64, int32, int64:
		return true
	}
	return false
}

// ValidateKeys checks all filter keys using the provided validator function.
// Keys may be qualified identifiers like "table.Column"; each segment is validated separately.
func (f *Filter) ValidateKeys(validator func(segment string) error) error {
	for _, m := range []map[string][]interface{}{f.eq, f.neq, f.gt, f.gte, f.lt, f.lte, f.in, f.substring} {
		for k := range m {
			for segment := range strings.SplitSeq(k, ".") {
				if segment == "" {
					return util.NewInvalidInputError("filter keys must have nonempty identifiers")
				}
				if err := validator(segment); err != nil {
					return fmt.Errorf("invalid filter key %q: %w", k, err)
				}
			}
		}
	}
	return nil
}

// ReplaceKeys replaces API field names with qualified column names and builds
// the case-insensitive key set. caseInsensitiveAPIFields contains the API-level
// field names (e.g. "name", "display_name") that should use case-insensitive
// comparison; it may be nil when no fields need this treatment.
func (f *Filter) ReplaceKeys(keyMap map[string]string, prefix string, caseInsensitiveAPIFields map[string]struct{}) error {
	_, err := f.QualifyForPagination(keyMap, prefix, caseInsensitiveAPIFields)
	return err
}

// An older reader must both bind the exact number and write it unchanged
// into another page token. For example, 1<<60 is exactly representable but
// encoding/json emits 1152921504606847000 after conversion to float64.
func needsExactInteger(n int64) bool {
	if n >= -(1<<53) && n <= 1<<53 {
		return false
	}
	f := float64(n)
	if f >= 1<<63 || int64(f) != n {
		return true
	}
	encoded, err := json.Marshal(f)
	return err != nil || string(encoded) != strconv.FormatInt(n, 10)
}

func needsExactNumbers(values []any) bool {
	for _, value := range values {
		switch v := value.(type) {
		case int64:
			if needsExactInteger(v) {
				return true
			}
		case []int64:
			if slices.ContainsFunc(v, needsExactInteger) {
				return true
			}
		}
	}
	return false
}

// QualifyForPagination also reports whether a previous server would lose
// criteria by overwriting aliases or rounding large integers during decoding.
func (f *Filter) QualifyForPagination(keyMap map[string]string, prefix string, caseInsensitiveAPIFields map[string]struct{}) (bool, error) {
	protected := false
	// Qualify the full wire criteria once, then derive the SQL and Kubernetes
	// comparisons from them. Two aliases can map to the same column.
	normalize := f.original != nil
	if normalize {
		*f = *f.original
	}
	f.SetCaseInsensitiveFields(keyMap, prefix, caseInsensitiveAPIFields)
	if prefix != "" {
		prefix += "."
	}
	for _, field := range []*map[string][]any{&f.eq, &f.neq, &f.gt, &f.gte, &f.lt, &f.lte, &f.in, &f.substring} {
		values := *field
		if len(values) == 0 {
			continue
		}
		qualified := make(map[string][]any, len(values))
		// Stable alias order keeps resubmitted criteria identical to the token.
		for _, key := range slices.Sorted(maps.Keys(values)) {
			column, ok := keyMap[key]
			if !ok {
				return false, util.NewInvalidInputError("no support for filtering on unrecognized field %q", key)
			}
			protected = protected || needsExactNumbers(values[key])
			name := prefix + column
			if previous, ok := qualified[name]; ok {
				// When both aliases supply identical criteria, the previous
				// reader keeps one of the lists, regardless of iteration order.
				if reflect.DeepEqual(previous, values[key]) {
					continue
				}
				qualified[name] = append(previous, values[key]...)
				normalize = true
				protected = true
			} else {
				qualified[name] = values[key]
			}
		}
		*field = qualified
	}
	if normalize {
		return protected, f.normalizeComparisons()
	}
	return protected, nil
}

// SetCaseInsensitiveFields rebuilds derived comparison metadata from the server's
// model definition. Call this when restoring a page-token filter: older tokens
// omit this metadata, and client-supplied metadata must not choose semantics.
// Predicate keys are already qualified and are left unchanged.
func (f *Filter) SetCaseInsensitiveFields(keyMap map[string]string, prefix string, caseInsensitiveAPIFields map[string]struct{}) {
	if prefix != "" {
		prefix += "."
	}
	f.caseInsensitiveKeys = nil
	// Build the case-insensitive key set using qualified column names.
	if len(caseInsensitiveAPIFields) > 0 {
		f.caseInsensitiveKeys = make(map[string]struct{})
		for apiField := range caseInsensitiveAPIFields {
			if colName, ok := keyMap[apiField]; ok {
				f.caseInsensitiveKeys[prefix+colName] = struct{}{}
			}
		}
	}
	if f.original != nil {
		f.original.caseInsensitiveKeys = f.caseInsensitiveKeys
	}
}

func (f *Filter) FilterK8sPipelines(pipeline v2beta1.Pipeline) (bool, error) {
	return f.matchesFilter(func(k string) interface{} { return pipeline.GetField(k) })
}

func (f *Filter) FilterK8sPipelineVersions(pipelineVersion v2beta1.PipelineVersion) (bool, error) {
	return f.matchesFilter(func(k string) interface{} { return pipelineVersion.GetField(k) })
}

// matchesFilter applies client-side filtering with AND semantics across predicate groups.
// The getField function should return the value of the given key on the object being filtered.
func (f *Filter) matchesFilter(getField func(string) interface{}) (bool, error) {
	// EQ: all specified equals must hold.
	for k := range f.eq {
		fieldVal := fmt.Sprint(getField(k))
		for _, v := range f.eq[k] {
			if f.isCaseInsensitive(k) {
				if !strings.EqualFold(fieldVal, fmt.Sprint(v)) {
					return false, nil
				}
			} else {
				if fieldVal != fmt.Sprint(v) {
					return false, nil
				}
			}
		}
	}

	// NEQ: none of the specified values may match (NOT IN semantics).
	for k := range f.neq {
		fieldVal := fmt.Sprint(getField(k))
		for _, v := range f.neq[k] {
			if f.isCaseInsensitive(k) {
				if strings.EqualFold(fieldVal, fmt.Sprint(v)) {
					return false, nil
				}
			} else {
				if fieldVal == fmt.Sprint(v) {
					return false, nil
				}
			}
		}
	}

	if len(f.gt) > 0 {
		return false, util.NewInvalidInputError("%s", fmt.Sprintf(filterMessage, "gt"))
	}

	if len(f.gte) > 0 {
		return false, util.NewInvalidInputError("%s", fmt.Sprintf(filterMessage, "gte"))
	}

	if len(f.lt) > 0 {
		return false, util.NewInvalidInputError("%s", fmt.Sprintf(filterMessage, "lt"))
	}

	if len(f.lte) > 0 {
		return false, util.NewInvalidInputError("%s", fmt.Sprintf(filterMessage, "lte"))
	}

	// IN: field must be a member of all provided IN lists for the same key (AND semantics across lists)
	for k := range f.in {
		fieldVal := fmt.Sprint(getField(k))
		caseInsensitive := f.isCaseInsensitive(k)
		for _, list := range f.in[k] {
			inOne := false
			rv := reflect.ValueOf(list)
			if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
				return false, nil
			}
			for i := 0; i < rv.Len(); i++ {
				elemVal := fmt.Sprint(rv.Index(i).Interface())
				if caseInsensitive {
					if strings.EqualFold(fieldVal, elemVal) {
						inOne = true
						break
					}
				} else {
					if fieldVal == elemVal {
						inOne = true
						break
					}
				}
			}
			if !inOne {
				return false, nil
			}
		}
	}

	// SUBSTRING: all specified substrings must be present.
	for k := range f.substring {
		lowerFieldVal := strings.ToLower(fmt.Sprint(getField(k)))
		for _, v := range f.substring[k] {
			if !strings.Contains(lowerFieldVal, strings.ToLower(fmt.Sprint(v))) {
				return false, nil
			}
		}
	}

	// If no checks failed, the item matches the filter.
	return true, nil
}

// QualifyIdentifier quotes identifiers correctly when they are qualified with dots,
// e.g. "experiments.Name" -> `"experiments"."Name"` (or the dialect's quote style).
// If there is no dot, it simply quotes the key.
func QualifyIdentifier(q dialect.QuoteFunction, key string) string {
	if q == nil {
		panic("quote function must not be nil: caller must provide a dialect-aware identifier quoter")
	}
	if strings.Contains(key, ".") {
		parts := strings.Split(key, ".")
		for i := range parts {
			parts[i] = q(parts[i])
		}
		return strings.Join(parts, ".")
	}
	return q(key)
}

// AddToSelect builds a WHERE clause from the Filter f, adds it to the supplied
// SelectBuilder object and returns it for use in SQL queries.
func (f *Filter) AddToSelect(sb squirrel.SelectBuilder, quote dialect.QuoteFunction) squirrel.SelectBuilder {
	if quote == nil {
		panic("quote function must not be nil: caller must provide a dialect-aware identifier quoter")
	}

	var andExprs []squirrel.Sqlizer

	for k, vs := range f.eq {
		col := QualifyIdentifier(quote, k)
		for _, v := range vs {
			if s, ok := v.(string); ok && f.isCaseInsensitive(k) {
				andExprs = append(andExprs, squirrel.Expr(
					fmt.Sprintf("LOWER(%s) = LOWER(?)", col), s,
				))
			} else {
				andExprs = append(andExprs, squirrel.Eq{col: v})
			}
		}
	}

	for k, vs := range f.neq {
		col := QualifyIdentifier(quote, k)
		for _, v := range vs {
			if s, ok := v.(string); ok && f.isCaseInsensitive(k) {
				andExprs = append(andExprs, squirrel.Expr(
					fmt.Sprintf("LOWER(%s) <> LOWER(?)", col), s,
				))
			} else {
				andExprs = append(andExprs, squirrel.NotEq{col: v})
			}
		}
	}

	for k, vs := range f.gt {
		col := QualifyIdentifier(quote, k)
		for _, v := range vs {
			andExprs = append(andExprs, squirrel.Gt{col: v})
		}
	}

	for k, vs := range f.gte {
		col := QualifyIdentifier(quote, k)
		for _, v := range vs {
			andExprs = append(andExprs, squirrel.GtOrEq{col: v})
		}
	}

	for k, vs := range f.lt {
		col := QualifyIdentifier(quote, k)
		for _, v := range vs {
			andExprs = append(andExprs, squirrel.Lt{col: v})
		}
	}

	for k, vs := range f.lte {
		col := QualifyIdentifier(quote, k)
		for _, v := range vs {
			andExprs = append(andExprs, squirrel.LtOrEq{col: v})
		}
	}

	for k, vs := range f.in {
		col := QualifyIdentifier(quote, k)
		for _, v := range vs {
			switch ss := v.(type) {
			case []string:
				// An empty list must not produce "IN ()", which is invalid SQL
				// in both MySQL and PostgreSQL. Emit a match-nothing predicate
				// instead, matching squirrel.Eq's behavior for empty slices.
				if len(ss) == 0 {
					andExprs = append(andExprs, squirrel.Expr("1 = 0"))
					continue
				}
				args := make([]any, len(ss))
				for i, value := range ss {
					args[i] = value
				}
				if f.isCaseInsensitive(k) {
					placeholders := strings.Repeat("LOWER(?), ", len(ss)-1) + "LOWER(?)"
					andExprs = append(andExprs, squirrel.Expr(fmt.Sprintf("LOWER(%s) IN (%s)", col, placeholders), args...))
				} else {
					andExprs = append(andExprs, squirrel.Expr(fmt.Sprintf("%s IN (%s)", col, squirrel.Placeholders(len(ss))), args...))
				}
			default:
				// squirrel.Eq renders an empty slice as a match-nothing
				// predicate ("(1=0)"), so empty int lists are handled here.
				andExprs = append(andExprs, squirrel.Eq{col: v})
			}
		}
	}

	for k, vs := range f.substring {
		col := QualifyIdentifier(quote, k)
		for _, v := range vs {
			andExprs = append(andExprs, squirrel.Expr(
				fmt.Sprintf("LOWER(%s) LIKE LOWER(?)", col),
				fmt.Sprintf("%%%s%%", v),
			))
		}
	}

	if len(andExprs) > 0 {
		return sb.Where(squirrel.And(andExprs))
	}

	return sb
}

func checkPredicate(p *Predicate) error {
	switch p.operation {
	case apiv2.Predicate_IN.String():
		// An empty list is intentionally allowed. It produces a match-nothing
		// predicate in AddToSelect (see the IN handling there), preserving the
		// historical behavior of returning an empty result page rather than an
		// error for clients that build filters from an empty selection.
		switch t := p.value.(type) {
		case int32, int64, string:
			return util.NewInvalidInputError("cannot use IN operator with scalar type %T", t)
		}
	case apiv2.Predicate_EQUALS.String(), apiv2.Predicate_NOT_EQUALS.String(), apiv2.Predicate_GREATER_THAN.String(), apiv2.Predicate_GREATER_THAN_EQUALS.String(), apiv2.Predicate_LESS_THAN.String(), apiv2.Predicate_LESS_THAN_EQUALS.String():
		switch t := p.value.(type) {
		case []int32, []int64, []string:
			return util.NewInvalidInputError("cannot use scalar operator %v on array type %T", p.operation, t)
		}
	case apiv2.Predicate_IS_SUBSTRING.String():
		switch t := p.value.(type) {
		case string:
			return nil
		default:
			return util.NewInvalidInputError("cannot use non string value type %T with operator %v", p.operation, t)
		}
	default:
		return util.NewInvalidInputError("invalid predicate operation: %v", p.operation)
	}

	return nil
}

func (f *Filter) parsePredicates(preds []*Predicate) error {
	for _, pred := range preds {
		if err := checkPredicate(pred); err != nil {
			return err
		}
		switch pred.operation {
		case "EQUALS":
			f.eq[pred.key] = append(f.eq[pred.key], pred.value)
		case "NOT_EQUALS":
			f.neq[pred.key] = append(f.neq[pred.key], pred.value)
		case "GREATER_THAN":
			f.gt[pred.key] = append(f.gt[pred.key], pred.value)
		case "GREATER_THAN_EQUALS":
			f.gte[pred.key] = append(f.gte[pred.key], pred.value)
		case "LESS_THAN":
			f.lt[pred.key] = append(f.lt[pred.key], pred.value)
		case "LESS_THAN_EQUALS":
			f.lte[pred.key] = append(f.lte[pred.key], pred.value)
		case "IN":
			f.in[pred.key] = append(f.in[pred.key], pred.value)
		case "IS_SUBSTRING":
			f.substring[pred.key] = append(f.substring[pred.key], pred.value)
		default:
			return util.NewInvalidInputError("invalid predicate operation: %v", pred.operation)
		}
	}

	return nil
}

func toPredicates(filterProto *apiv2.Filter) ([]*Predicate, error) {
	predicates := make([]*Predicate, 0)
	for _, p := range filterProto.GetPredicates() {
		if pred, err := toPredicate(p); err != nil {
			return nil, err
		} else {
			predicates = append(predicates, pred)
		}
	}
	return predicates, nil
}

func toPredicate(p *apiv2.Predicate) (*Predicate, error) {
	if p == nil {
		return nil, nil
	}
	operation := ""
	key := p.GetKey()
	var value interface{}
	if temp, err := toOperation(p.GetOperation()); err != nil {
		return nil, err
	} else {
		operation = temp
	}
	if temp, err := toValue(p.GetValue()); err != nil {
		return nil, err
	} else {
		value = temp
	}
	if key == "" {
		return nil, util.NewInvalidInputError("Predicate key cannot be empty for operation %v and value %v", operation, value)
	}
	return &Predicate{
		operation: operation,
		key:       key,
		value:     value,
	}, nil
}

func toOperation(o interface{}) (string, error) {
	switch o {
	case apiv2.Predicate_EQUALS:
		return "EQUALS", nil
	case apiv2.Predicate_NOT_EQUALS:
		return "NOT_EQUALS", nil
	case apiv2.Predicate_GREATER_THAN:
		return "GREATER_THAN", nil
	case apiv2.Predicate_GREATER_THAN_EQUALS:
		return "GREATER_THAN_EQUALS", nil
	case apiv2.Predicate_LESS_THAN:
		return "LESS_THAN", nil
	case apiv2.Predicate_LESS_THAN_EQUALS:
		return "LESS_THAN_EQUALS", nil
	case apiv2.Predicate_IN:
		return "IN", nil
	case apiv2.Predicate_IS_SUBSTRING:
		return "IS_SUBSTRING", nil
	default:
		return "", util.NewUnknownApiVersionError("Filter.Predicate.Operation", o)
	}
}

func toValue(v interface{}) (interface{}, error) {
	switch v := v.(type) {
	case *apiv2.Predicate_IntValue:
		return v.IntValue, nil
	case *apiv2.Predicate_LongValue:
		return v.LongValue, nil
	case *apiv2.Predicate_StringValue:
		return v.StringValue, nil
	case *apiv2.Predicate_TimestampValue:
		return v.TimestampValue.AsTime().Unix(), nil
	case *apiv2.Predicate_IntValues_:
		return v.IntValues.GetValues(), nil
	case *apiv2.Predicate_StringValues_:
		return v.StringValues.GetValues(), nil
	case *apiv2.Predicate_LongValues_:
		return v.LongValues.GetValues(), nil

	default:
		return nil, util.NewUnknownApiVersionError("Filter.Predicate.Value", v)
	}
}
