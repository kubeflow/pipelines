// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package filter

import (
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	"github.com/Masterminds/squirrel"
	"github.com/stretchr/testify/require"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
)

func inFilterForTest(values []string) *apiv2.Filter {
	return &apiv2.Filter{Predicates: []*apiv2.Predicate{{
		Key: "name", Operation: apiv2.Predicate_IN,
		Value: &apiv2.Predicate_StringValues_{StringValues: &apiv2.Predicate_StringValues{Values: values}},
	}}}
}

func TestMembershipValuesAcrossPages(t *testing.T) {
	values := []string{"First", "second", "First", "first", "second", "last", "last"}
	original := slices.Clone(values)
	f, err := New(inFilterForTest(values))
	require.NoError(t, err)
	require.NoError(t, f.ReplaceKeys(map[string]string{"name": "Name"}, "pipelines", map[string]struct{}{"name": {}}))
	for range 3 {
		query, args, err := f.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql()
		require.NoError(t, err)
		require.Contains(t, query, "LOWER(")
		require.Equal(t, []any{"First", "second", "first", "last"}, args)
		data, err := json.Marshal(f)
		require.NoError(t, err)
		var legacy struct{ IN map[string][][]string }
		require.NoError(t, json.Unmarshal(data, &legacy))
		require.Equal(t, [][]string{original}, legacy.IN["pipelines.Name"])
		var next Filter
		require.NoError(t, json.Unmarshal(data, &next))
		require.Equal(t, f, &next)
		f = &next
	}
	require.Equal(t, original, values)
}

func TestMembershipPreservesIntersection(t *testing.T) {
	const high = int64(1 << 53)
	f, err := NewFromPredicate([]*Predicate{
		{operation: "IN", key: "name", value: []string{"a", "a", "b"}},
		{operation: "IN", key: "name", value: []string{"b", "c", "b"}},
	})
	require.NoError(t, err)
	for _, value := range []string{"a", "b", "c"} {
		matched, err := f.matchesFilter(func(string) any { return value })
		require.NoError(t, err)
		require.Equal(t, value == "b", matched)
	}
	sql, args, err := f.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql()
	require.NoError(t, err)
	require.Contains(t, sql, " AND ")
	require.Equal(t, []any{"a", "b", "b", "c"}, args)
	for _, tc := range []struct {
		values any
		want   []any
	}{
		{[]int32{2, 2, 0, 2}, []any{int32(2), int32(0)}},
		{[]int64{high + 1, high, high + 1}, []any{high + 1, high}},
	} {
		f, err := NewFromPredicate([]*Predicate{{operation: "IN", key: "id", value: tc.values}})
		require.NoError(t, err)
		_, args, err := f.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql()
		require.NoError(t, err)
		require.Equal(t, tc.want, args)
	}
}

func TestMembershipRestoredScalars(t *testing.T) {
	var f Filter
	require.NoError(t, json.Unmarshal([]byte(`{"IN":{"value":[[9007199254740993,9007199254740992,9007199254740993,1.25,1.25,"1",1,true,true,null,null]]}}`), &f))
	require.Equal(t, []any{int64(9007199254740993), int64(9007199254740992), 1.25, "1", int64(1), true, nil}, f.in["value"][0])
	require.Error(t, json.Unmarshal([]byte(`{"IN":{"value":[["first","first",{}]]}}`), &f))
}

func TestMembershipStringDecoding(t *testing.T) {
	data := []byte(`{"IN":{"name":[["caf\u00e9","café","\ud83c\udf31","a\"b","a\u0022b","a\\b",""]]}}`)
	var f Filter
	require.NoError(t, json.Unmarshal(data, &f))
	clear(data)
	require.Equal(t, []string{"café", "\U0001f331", "a\"b", "a\\b", ""}, f.in["name"][0])
	wire, err := json.Marshal(&f)
	require.NoError(t, err)
	var original struct{ IN map[string][][]string }
	require.NoError(t, json.Unmarshal(wire, &original))
	require.Equal(t, []string{"café", "café", "\U0001f331", "a\"b", "a\"b", "a\\b", ""}, original.IN["name"][0])
}

func BenchmarkMembershipPage(b *testing.B) {
	for _, distinct := range []int{8, 4096} {
		values := make([]string, 4096)
		for i := range values {
			values[i] = strconv.Itoa(i % distinct)
		}
		f, err := New(inFilterForTest(values))
		if err != nil {
			b.Fatal(err)
		}
		data, err := json.Marshal(f)
		if err != nil {
			b.Fatal(err)
		}
		b.Run("distinct_"+strconv.Itoa(distinct), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var next Filter
				if err := json.Unmarshal(data, &next); err != nil {
					b.Fatal(err)
				}
				if _, _, err := next.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
