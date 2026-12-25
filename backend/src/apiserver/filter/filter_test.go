// Copyright 2018 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package filter

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/prototext"

	"github.com/Masterminds/squirrel"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	v2beta1crd "github.com/kubeflow/pipelines/backend/src/crd/kubernetes/v2beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

func testQuote(s string) string { return `"` + s + `"` }

func TestValidNewFiltersMigrated(t *testing.T) {
	opts := []cmp.Option{
		cmp.AllowUnexported(Filter{}),
		cmpopts.EquateEmpty(),
	}

	tests := []struct {
		protoStr string
		want     *Filter
	}{
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }`,
			&Filter{eq: map[string][]interface{}{"status": {"Running"}}},
		},
		{
			`predicates { key: "status" operation: NOT_EQUALS string_value: "Running" }`,
			&Filter{neq: map[string][]interface{}{"status": {"Running"}}},
		},
		{
			`predicates { key: "total" operation: GREATER_THAN int_value: 10 }`,
			&Filter{gt: map[string][]interface{}{"total": {int32(10)}}},
		},
		{
			`predicates { key: "total" operation: GREATER_THAN_EQUALS long_value: 10 }`,
			&Filter{gte: map[string][]interface{}{"total": {int64(10)}}},
		},
		{
			`predicates { key: "total" operation: LESS_THAN timestamp_value { seconds: 10 }}`,
			&Filter{lt: map[string][]interface{}{"total": {int64(10)}}},
		},
		{
			`predicates { key: "total" operation: LESS_THAN_EQUALS timestamp_value { seconds: 10 }}`,
			&Filter{lte: map[string][]interface{}{"total": {int64(10)}}},
		},
		{
			`predicates {
				key: "label" operation: IN
				string_values { values: 'label_1' values: 'label_2' } }`,
			&Filter{in: map[string][]interface{}{"label": {[]string{"label_1", "label_2"}}}},
		},
		{
			`predicates {
				key: "intvalues" operation: IN
				int_values { values: 10 values: 20 } }`,
			&Filter{in: map[string][]interface{}{"intvalues": {[]int32{10, 20}}}},
		},
		{
			`predicates {
				key: "longvalues" operation: IN
				long_values { values: 100 values: 200 } }`,
			&Filter{in: map[string][]interface{}{"longvalues": {[]int64{100, 200}}}},
		},
		{
			`predicates {
				key: "label" operation: IS_SUBSTRING string_value: "label_substring" }`,
			&Filter{substring: map[string][]interface{}{"label": {"label_substring"}}},
		},
	}

	for _, test := range tests {
		filterProto := &apiv2.Filter{}
		if err := prototext.Unmarshal([]byte(test.protoStr), filterProto); err != nil {
			t.Errorf("Failed to unmarshal Filter text proto\n%q\nError: %v", test.protoStr, err)
			continue
		}

		got, err := New(filterProto)
		if !cmp.Equal(got, test.want, opts...) || err != nil {
			t.Errorf("New(%+v) = %+v, %v\nWant %+v, nil", filterProto, got, err, test.want)
		}
	}
}

func TestValidNewFilters(t *testing.T) {
	opts := []cmp.Option{
		cmp.AllowUnexported(Filter{}),
		cmpopts.EquateEmpty(),
	}

	tests := []struct {
		protoStr string
		want     *Filter
	}{
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }`,
			&Filter{eq: map[string][]interface{}{"status": {"Running"}}},
		},
		{
			`predicates { key: "status" operation: NOT_EQUALS string_value: "Running" }`,
			&Filter{neq: map[string][]interface{}{"status": {"Running"}}},
		},
		{
			`predicates { key: "total" operation: GREATER_THAN int_value: 10 }`,
			&Filter{gt: map[string][]interface{}{"total": {int32(10)}}},
		},
		{
			`predicates { key: "total" operation: GREATER_THAN_EQUALS long_value: 10 }`,
			&Filter{gte: map[string][]interface{}{"total": {int64(10)}}},
		},
		{
			`predicates { key: "total" operation: LESS_THAN timestamp_value { seconds: 10 }}`,
			&Filter{lt: map[string][]interface{}{"total": {int64(10)}}},
		},
		{
			`predicates { key: "total" operation: LESS_THAN_EQUALS timestamp_value { seconds: 10 }}`,
			&Filter{lte: map[string][]interface{}{"total": {int64(10)}}},
		},
		{
			`predicates {
				key: "label" operation: IN
				string_values { values: 'label_1' values: 'label_2' } }`,
			&Filter{in: map[string][]interface{}{"label": {[]string{"label_1", "label_2"}}}},
		},
		{
			`predicates {
				key: "intvalues" operation: IN
				int_values { values: 10 values: 20 } }`,
			&Filter{in: map[string][]interface{}{"intvalues": {[]int32{10, 20}}}},
		},
		{
			`predicates {
				key: "longvalues" operation: IN
				long_values { values: 100 values: 200 } }`,
			&Filter{in: map[string][]interface{}{"longvalues": {[]int64{100, 200}}}},
		},
		{
			`predicates {
				key: "label" operation: IS_SUBSTRING string_value: "label_substring" }`,
			&Filter{substring: map[string][]interface{}{"label": {"label_substring"}}},
		},
	}

	for _, test := range tests {
		filterProto := &apiv2.Filter{}
		if err := prototext.Unmarshal([]byte(test.protoStr), filterProto); err != nil {
			t.Errorf("Failed to unmarshal Filter text proto\n%q\nError: %v", test.protoStr, err)
			continue
		}

		got, err := New(filterProto)
		if !cmp.Equal(got, test.want, opts...) || err != nil {
			t.Errorf("New(%+v) = %+v, %v\nWant %+v, nil", filterProto, got, err, test.want)
		}
	}
}

func TestValidNewFiltersWithKeyMapMigrated(t *testing.T) {
	opts := []cmp.Option{
		cmp.AllowUnexported(Filter{}),
		cmpopts.EquateEmpty(),
	}

	tests := []struct {
		protoStr string
		want     *Filter
	}{
		{
			`predicates { key: "name" operation: EQUALS string_value: "pipeline" }`,
			&Filter{eq: map[string][]interface{}{"pipelines.Name": {"pipeline"}}},
		},
		{
			`predicates { key: "name" operation: NOT_EQUALS string_value: "pipeline" }`,
			&Filter{neq: map[string][]interface{}{"pipelines.Name": {"pipeline"}}},
		},
		{
			`predicates {
				key: "name" operation: IN
				string_values { values: 'pipeline_1' values: 'pipeline_2' } }`,
			&Filter{in: map[string][]interface{}{"pipelines.Name": {[]string{"pipeline_1", "pipeline_2"}}}},
		},
		{
			`predicates {
				key: "name" operation: IS_SUBSTRING string_value: "pipeline" }`,
			&Filter{substring: map[string][]interface{}{"pipelines.Name": {"pipeline"}}},
		},
	}

	for _, test := range tests {
		filterProto := &apiv2.Filter{}
		if err := prototext.Unmarshal([]byte(test.protoStr), filterProto); err != nil {
			t.Errorf("Failed to unmarshal Filter text proto\n%q\nError: %v", test.protoStr, err)
			continue
		}

		keyMap := map[string]string{
			"id":          "UUID",
			"name":        "Name",
			"created_at":  "CreatedAtInSec",
			"description": "Description",
		}
		modelName := "pipelines"
		got, err := NewWithKeyMap(filterProto, keyMap, modelName)
		if !cmp.Equal(got, test.want, opts...) || err != nil {
			t.Errorf("New(%+v) = %+v, %v\nWant %+v, nil", filterProto, got, err, test.want)
		}
	}
}

func TestValidNewFiltersWithKeyMap(t *testing.T) {
	opts := []cmp.Option{
		cmp.AllowUnexported(Filter{}),
		cmpopts.EquateEmpty(),
	}

	tests := []struct {
		protoStr string
		want     *Filter
	}{
		{
			`predicates { key: "name" operation: EQUALS string_value: "pipeline" }`,
			&Filter{eq: map[string][]interface{}{"pipelines.Name": {"pipeline"}}},
		},
		{
			`predicates { key: "name" operation: NOT_EQUALS string_value: "pipeline" }`,
			&Filter{neq: map[string][]interface{}{"pipelines.Name": {"pipeline"}}},
		},
		{
			`predicates {
				key: "name" operation: IN
				string_values { values: 'pipeline_1' values: 'pipeline_2' } }`,
			&Filter{in: map[string][]interface{}{"pipelines.Name": {[]string{"pipeline_1", "pipeline_2"}}}},
		},
		{
			`predicates {
				key: "name" operation: IS_SUBSTRING string_value: "pipeline" }`,
			&Filter{substring: map[string][]interface{}{"pipelines.Name": {"pipeline"}}},
		},
	}

	for _, test := range tests {
		filterProto := &apiv2.Filter{}
		if err := prototext.Unmarshal([]byte(test.protoStr), filterProto); err != nil {
			t.Errorf("Failed to unmarshal Filter text proto\n%q\nError: %v", test.protoStr, err)
			continue
		}

		keyMap := map[string]string{
			"id":          "UUID",
			"name":        "Name",
			"created_at":  "CreatedAtInSec",
			"description": "Description",
		}
		modelName := "pipelines"
		got, err := NewWithKeyMap(filterProto, keyMap, modelName)
		if !cmp.Equal(got, test.want, opts...) || err != nil {
			t.Errorf("New(%+v) = %+v, %v\nWant %+v, nil", filterProto, got, err, test.want)
		}
	}
}

func TestInvalidFiltersMigrated(t *testing.T) {
	tests := []struct {
		protoStr string
	}{
		{
			`predicates { key: "status" operation: EQUALS
			 string_values { values: "v1" values: "v2" }} `,
		},
		{
			`predicates { key: "status" operation: NOT_EQUALS
			 string_values { values: "v1" values: "v2"} }`,
		},
		{
			`predicates { key: "total" operation: GREATER_THAN
			 int_values { values: 10  values: 20} }`,
		},
		{
			`predicates { key: "total" operation: GREATER_THAN_EQUALS
			 long_values { values: 10 values: 20} }`,
		},
		{
			`predicates { key: "total" operation: LESS_THAN
			 int_values { values: 10  values: 20} }`,
		},
		{
			`predicates { key: "total" operation: LESS_THAN_EQUALS
			 long_values { values: 10 values: 20} }`,
		},
		{
			`predicates { key: "total" operation: IS_SUBSTRING
			 long_values { values: 10 values: 20} }`,
		},
		{
			`predicates { key: "total" operation: IS_SUBSTRING
			 int_values { values: 10  values: 20} }`,
		},

		{
			`predicates { key: "total" operation: IN int_value: 10 }`,
		},
		{
			`predicates { key: "total" operation: IN long_value: 200}`,
		},
		{
			`predicates { key: "total" operation: IN string_value: "value"}`,
		},
		{
			`predicates { key: "total" operation: IN timestamp_value { seconds: 10 }}`,
		},
		// Invalid predicate
		{
			`predicates { key: "total" timestamp_value { seconds: 10 }}`,
		},
		// No value
		{
			`predicates { key: "total" operation: IN }`,
		},
		// Note: empty IN lists (int_values {}, long_values {}, string_values {})
		// are intentionally NOT errors. They produce a match-nothing predicate.
	}

	for _, test := range tests {
		filterProto := &apiv2.Filter{}
		if err := prototext.Unmarshal([]byte(test.protoStr), filterProto); err != nil {
			t.Errorf("Failed to unmarshal Filter text proto\n%q\nError: %v", test.protoStr, err)
			continue
		}

		got, err := New(filterProto)
		if err == nil {
			t.Errorf("New(%+v) = %+v, <nil>\nWant non-nil error ", filterProto, got)
		}
	}
}

func TestInvalidFilters(t *testing.T) {
	tests := []struct {
		protoStr string
	}{
		{
			`predicates { key: "status" operation: EQUALS
			 string_values { values: "v1" values: "v2" }} `,
		},
		{
			`predicates { key: "status" operation: NOT_EQUALS
			 string_values { values: "v1" values: "v2"} }`,
		},
		{
			`predicates { key: "total" operation: GREATER_THAN
			 int_values { values: 10  values: 20} }`,
		},
		{
			`predicates { key: "total" operation: GREATER_THAN_EQUALS
			 long_values { values: 10 values: 20} }`,
		},
		{
			`predicates { key: "total" operation: LESS_THAN
			 int_values { values: 10  values: 20} }`,
		},
		{
			`predicates { key: "total" operation: LESS_THAN_EQUALS
			 long_values { values: 10 values: 20} }`,
		},
		{
			`predicates { key: "total" operation: IS_SUBSTRING
			 long_values { values: 10 values: 20} }`,
		},
		{
			`predicates { key: "total" operation: IS_SUBSTRING
			 int_values { values: 10  values: 20} }`,
		},

		{
			`predicates { key: "total" operation: IN int_value: 10 }`,
		},
		{
			`predicates { key: "total" operation: IN long_value: 200}`,
		},
		{
			`predicates { key: "total" operation: IN string_value: "value"}`,
		},
		{
			`predicates { key: "total" operation: IN timestamp_value { seconds: 10 }}`,
		},
		// Invalid predicate
		{
			`predicates { key: "total" timestamp_value { seconds: 10 }}`,
		},
		// No value
		{
			`predicates { key: "total" operation: IN }`,
		},
		// Note: empty IN lists (int_values {}, long_values {}, string_values {})
		// are intentionally NOT errors. They produce a match-nothing predicate;
		// see the empty-list cases in TestAddToSelect.
	}

	for _, test := range tests {
		filterProto := &apiv2.Filter{}
		if err := prototext.Unmarshal([]byte(test.protoStr), filterProto); err != nil {
			t.Errorf("Failed to unmarshal Filter text proto\n%q\nError: %v", test.protoStr, err)
			continue
		}

		got, err := New(filterProto)
		if err == nil {
			t.Errorf("New(%+v) = %+v, <nil>\nWant non-nil error ", filterProto, got)
		}
	}
}

func TestQualifyIdentifier(t *testing.T) {
	mysqlQuote := func(s string) string { return "`" + s + "`" }
	pgQuote := func(s string) string { return `"` + s + `"` }

	t.Run("Nil quoter panics", func(t *testing.T) {
		assert.Panics(t, func() { QualifyIdentifier(nil, "table.column") })
	})

	testCases := []struct {
		name  string
		key   string
		quote func(string) string
		want  string
	}{
		{
			name:  "Simple identifier with mysql quote",
			key:   "my_column",
			quote: mysqlQuote,
			want:  "`my_column`",
		},
		{
			name:  "Qualified identifier with mysql quote",
			key:   "my_table.my_column",
			quote: mysqlQuote,
			want:  "`my_table`.`my_column`",
		},
		{
			name:  "Simple identifier with pg quote",
			key:   "my_column",
			quote: pgQuote,
			want:  `"my_column"`,
		},
		{
			name:  "Qualified identifier with pg quote",
			key:   "my_table.my_column",
			quote: pgQuote,
			want:  `"my_table"."my_column"`,
		},
		{
			name:  "Empty key",
			key:   "",
			quote: pgQuote,
			want:  `""`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := QualifyIdentifier(tc.quote, tc.key)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAddToSelectMigrated(t *testing.T) {
	tests := []struct {
		protoStr string
		wantSQL  string
		wantArgs []interface{}
	}{
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }`,
			`SELECT mycolumn WHERE ("status" = ?)`,
			[]interface{}{"Running"},
		},
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }
			 predicates { key: "status" operation: EQUALS string_value: "Stopped" }`,
			`SELECT mycolumn WHERE ("status" = ? AND "status" = ?)`,
			[]interface{}{"Running", "Stopped"},
		},
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }`,
			`SELECT mycolumn WHERE ("status" = ?)`,
			[]interface{}{"Running"},
		},
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }
		   predicates { key: "total" operation: GREATER_THAN_EQUALS  long_value: 100 }`,
			`SELECT mycolumn WHERE ("status" = ? AND "total" >= ?)`,
			[]interface{}{"Running", int64(100)},
		},
		{
			`predicates { key: "status" operation: NOT_EQUALS string_value: "Running" }
		   predicates { key: "total" operation: GREATER_THAN  long_value: 100 }`,
			`SELECT mycolumn WHERE ("status" <> ? AND "total" > ?)`,
			[]interface{}{"Running", int64(100)},
		},
		{
			`predicates { key: "date" operation: LESS_THAN timestamp_value { seconds: 10 } }
		   predicates { key: "total" operation: LESS_THAN_EQUALS  int_value: 100 }`,
			`SELECT mycolumn WHERE ("date" < ? AND "total" <= ?)`,
			[]interface{}{int64(10), int32(100)},
		},
		{
			`predicates { key: "total" operation: IN int_values {values: 1 values: 2 values: 3} }`,
			`SELECT mycolumn WHERE ("total" IN (?,?,?))`,
			[]interface{}{int32(1), int32(2), int32(3)},
		},
		{
			`predicates { key: "runs" operation: IN  long_values {values: 100 values: 200}}`,
			`SELECT mycolumn WHERE ("runs" IN (?,?))`,
			[]interface{}{int64(100), int64(200)},
		},
		{
			`predicates { key: "label" operation: IN  string_values {values: "l1" values: "l2"}}`,
			`SELECT mycolumn WHERE ("label" IN (?,?))`,
			[]interface{}{"l1", "l2"},
		},
		{
			`predicates { key: "label" operation: IS_SUBSTRING  string_value: "label_substring" }`,
			`SELECT mycolumn WHERE (LOWER("label") LIKE LOWER(?))`,
			[]interface{}{"%label_substring%"},
		},
		{
			`predicates { key: "label" operation: IS_SUBSTRING  string_value: "label_substring1" }
			 predicates { key: "label" operation: IS_SUBSTRING  string_value: "label_substring2" }`,
			`SELECT mycolumn WHERE (LOWER("label") LIKE LOWER(?) AND LOWER("label") LIKE LOWER(?))`,
			[]interface{}{"%label_substring1%", "%label_substring2%"},
		},
	}

	for _, test := range tests {
		filterProto := &apiv2.Filter{}
		if err := prototext.Unmarshal([]byte(test.protoStr), filterProto); err != nil {
			t.Errorf("Failed to unmarshal Filter text proto\n%q\nError: %v", test.protoStr, err)
			continue
		}

		filter, err := New(filterProto)
		if err != nil {
			t.Errorf("New(%+v) = %+v, %v\nWant nil error", filterProto, filter, err)
			continue
		}

		sb := squirrel.Select("mycolumn")
		gotSQL, gotArgs, err := filter.AddToSelect(sb, testQuote).ToSql()
		if !cmp.Equal(gotSQL, test.wantSQL) || !cmp.Equal(gotArgs, test.wantArgs) || err != nil {
			t.Errorf("Filter.AddToSelect(%+v).ToSql() =\nGot: %+v, %v, %v\nWant: %+v, %+v, <nil>", filter, gotSQL, gotArgs, err, test.wantSQL, test.wantArgs)
		}
	}
}

func TestAddToSelect(t *testing.T) {
	tests := []struct {
		protoStr string
		wantSQL  string
		wantArgs []interface{}
	}{
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }`,
			`SELECT mycolumn WHERE ("status" = ?)`,
			[]interface{}{"Running"},
		},
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }
			 predicates { key: "status" operation: EQUALS string_value: "Stopped" }`,
			`SELECT mycolumn WHERE ("status" = ? AND "status" = ?)`,
			[]interface{}{"Running", "Stopped"},
		},
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }`,
			`SELECT mycolumn WHERE ("status" = ?)`,
			[]interface{}{"Running"},
		},
		{
			`predicates { key: "status" operation: EQUALS string_value: "Running" }
		   predicates { key: "total" operation: GREATER_THAN_EQUALS  long_value: 100 }`,
			`SELECT mycolumn WHERE ("status" = ? AND "total" >= ?)`,
			[]interface{}{"Running", int64(100)},
		},
		{
			`predicates { key: "status" operation: NOT_EQUALS string_value: "Running" }
		   predicates { key: "total" operation: GREATER_THAN  long_value: 100 }`,
			`SELECT mycolumn WHERE ("status" <> ? AND "total" > ?)`,
			[]interface{}{"Running", int64(100)},
		},
		{
			`predicates { key: "date" operation: LESS_THAN timestamp_value { seconds: 10 } }
		   predicates { key: "total" operation: LESS_THAN_EQUALS  int_value: 100 }`,
			`SELECT mycolumn WHERE ("date" < ? AND "total" <= ?)`,
			[]interface{}{int64(10), int32(100)},
		},
		{
			`predicates { key: "total" operation: IN int_values {values: 1 values: 2 values: 3} }`,
			`SELECT mycolumn WHERE ("total" IN (?,?,?))`,
			[]interface{}{int32(1), int32(2), int32(3)},
		},
		{
			`predicates { key: "runs" operation: IN  long_values {values: 100 values: 200}}`,
			`SELECT mycolumn WHERE ("runs" IN (?,?))`,
			[]interface{}{int64(100), int64(200)},
		},
		{
			`predicates { key: "label" operation: IN  string_values {values: "l1" values: "l2"}}`,
			`SELECT mycolumn WHERE ("label" IN (?,?))`,
			[]interface{}{"l1", "l2"},
		},
		// Empty IN lists must produce a match-nothing predicate ("1 = 0"),
		// never invalid SQL such as "IN ()". This preserves the historical
		// behavior of returning an empty result page for empty selections.
		{
			`predicates { key: "label" operation: IN string_values {} }`,
			"SELECT mycolumn WHERE (1 = 0)",
			nil,
		},
		{
			`predicates { key: "total" operation: IN int_values {} }`,
			"SELECT mycolumn WHERE ((1=0))",
			nil,
		},
		{
			`predicates { key: "runs" operation: IN long_values {} }`,
			"SELECT mycolumn WHERE ((1=0))",
			nil,
		},
		{
			`predicates { key: "label" operation: IS_SUBSTRING  string_value: "label_substring" }`,
			`SELECT mycolumn WHERE (LOWER("label") LIKE LOWER(?))`,
			[]interface{}{"%label_substring%"},
		},
		{
			`predicates { key: "label" operation: IS_SUBSTRING  string_value: "label_substring1" }
			 predicates { key: "label" operation: IS_SUBSTRING  string_value: "label_substring2" }`,
			`SELECT mycolumn WHERE (LOWER("label") LIKE LOWER(?) AND LOWER("label") LIKE LOWER(?))`,
			[]interface{}{"%label_substring1%", "%label_substring2%"},
		},
	}

	for _, test := range tests {
		filterProto := &apiv2.Filter{}
		if err := prototext.Unmarshal([]byte(test.protoStr), filterProto); err != nil {
			t.Errorf("Failed to unmarshal Filter text proto\n%q\nError: %v", test.protoStr, err)
			continue
		}

		filter, err := New(filterProto)
		if err != nil {
			t.Errorf("New(%+v) = %+v, %v\nWant nil error", filterProto, filter, err)
			continue
		}

		sb := squirrel.Select("mycolumn")
		gotSQL, gotArgs, err := filter.AddToSelect(sb, testQuote).ToSql()
		if !cmp.Equal(gotSQL, test.wantSQL) || !cmp.Equal(gotArgs, test.wantArgs) || err != nil {
			t.Errorf("Filter.AddToSelect(%+v).ToSql() =\nGot: %+v, %v, %v\nWant: %+v, %+v, <nil>", filter, gotSQL, gotArgs, err, test.wantSQL, test.wantArgs)
		}
	}
}

func TestMarshalJSON(t *testing.T) {
	f := &Filter{
		eq: map[string][]interface{}{"name": {"SomeName"}},
	}

	want := `{"EQ":{"name":["SomeName"]},"NEQ":null,"GT":null,"GTE":null,"LT":null,"LTE":null,"IN":null,"SUBSTRING":null}`

	got, err := json.Marshal(f)
	if err != nil || string(got) != want {
		t.Errorf("json.Marshal(%+v):\n%s, %v\nWant:%s, nil error\n", f, got, err, want)
	}
}

func TestUnmarshalJSON(t *testing.T) {
	in := `{"EQ":{"name":["SomeName"]},"NEQ":null,"GT":null,"GTE":null,"LT":null,"LTE":null,"IN":null,"SUBSTRING":null}`

	want := &Filter{
		eq: map[string][]interface{}{"name": {"SomeName"}},
	}

	got := &Filter{}
	err := json.Unmarshal([]byte(in), got)
	if err != nil || !cmp.Equal(got, want, cmpopts.EquateEmpty(), protocmp.Transform(), cmp.AllowUnexported(Filter{})) {
		t.Errorf("json.Unmarshal(%+v):\nGot: %v, Error: %v\nWant:\n%+v, Error: nil\nDiff:%s\n", in, got, err, want, cmp.Diff(want, got, cmp.AllowUnexported(Filter{})))
	}
}

func TestLargeFilterRoundTrip(t *testing.T) {
	// Keep distinct IN values on both the first and subsequent pages.
	values := make([]string, 6000)
	for i := range values {
		values[i] = strconv.Itoa(i)
	}
	input := &apiv2.Filter{Predicates: []*apiv2.Predicate{{
		Key: "name", Operation: apiv2.Predicate_IN,
		Value: &apiv2.Predicate_StringValues_{StringValues: &apiv2.Predicate_StringValues{Values: values}},
	}}}
	f, err := New(input)
	require.NoError(t, err)
	data, err := json.Marshal(f)
	require.NoError(t, err)
	var next Filter
	require.NoError(t, json.Unmarshal(data, &next))
	for _, match := range []*Filter{f, &next} {
		_, args, err := match.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql()
		require.NoError(t, err)
		require.Len(t, args, len(values))
		require.Equal(t, "5999", args[len(args)-1])
	}
}

func TestRepeatedFilterComparisons(t *testing.T) {
	input := &apiv2.Filter{}
	for i := range 6000 {
		input.Predicates = append(input.Predicates, &apiv2.Predicate{
			Key: "name", Operation: apiv2.Predicate_NOT_EQUALS,
			Value: &apiv2.Predicate_StringValue{StringValue: strconv.Itoa(i % 3)},
		})
	}
	f, err := New(input)
	require.NoError(t, err)
	// A page token from an older server may still contain all the repetitions.
	var next Filter
	require.NoError(t, json.Unmarshal([]byte(`{"NEQ":{"name":[`+strings.Repeat(`"0","1","2",`, 1999)+`"0","1","2"]}}`), &next))
	for _, match := range []*Filter{f, &next} {
		_, args, err := match.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql()
		require.NoError(t, err)
		require.Len(t, args, 3)
		require.Equal(t, []any{"0", "1", "2"}, args)
	}
}

func TestINFilterPageTokenRoundTrip(t *testing.T) {
	// Simulate what happens when a Filter with IN string values is serialized
	// into a page token and then deserialized back. json.Unmarshal decodes
	// []string as []interface{} when the target type is interface{}, which
	// must be normalized back to []string so the correct SQL path is taken.
	original := &Filter{
		in: map[string][]interface{}{
			"label": {[]string{"Foo", "Bar"}},
		},
		caseInsensitiveKeys: map[string]struct{}{"label": {}},
	}

	b, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	roundTripped := &Filter{}
	if err := json.Unmarshal(b, roundTripped); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	// The value must be []string, not []interface{}, after round-trip.
	vals := roundTripped.in["label"]
	if len(vals) != 1 {
		t.Fatalf("expected 1 value in f.in[label], got %d", len(vals))
	}
	if _, ok := vals[0].([]string); !ok {
		t.Errorf("after JSON round-trip, f.in[label][0] type = %T, want []string", vals[0])
	}

	// caseInsensitiveKeys should survive the round-trip
	assert.True(t, roundTripped.isCaseInsensitive("label"))

	// AddToSelect must still emit LOWER() for case-insensitive keys.
	sb := squirrel.Select("mycolumn")
	gotSQL, _, err := roundTripped.AddToSelect(sb, testQuote).ToSql()
	if err != nil {
		t.Fatalf("AddToSelect: %v", err)
	}
	if !strings.Contains(gotSQL, "LOWER") {
		t.Errorf("expected LOWER in SQL after round-trip, got: %s", gotSQL)
	}
}

func TestINFilterPageTokenRoundTrip_NoCaseInsensitive(t *testing.T) {
	// Without caseInsensitiveKeys, string IN should NOT produce LOWER() after round-trip.
	original := &Filter{
		in: map[string][]interface{}{
			"status": {[]string{"Running", "Stopped"}},
		},
	}

	b, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	roundTripped := &Filter{}
	if err := json.Unmarshal(b, roundTripped); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	sb := squirrel.Select("mycolumn")
	gotSQL, _, err := roundTripped.AddToSelect(sb, testQuote).ToSql()
	if err != nil {
		t.Fatalf("AddToSelect: %v", err)
	}
	if strings.Contains(gotSQL, "LOWER") {
		t.Errorf("expected no LOWER in SQL for non-case-insensitive field, got: %s", gotSQL)
	}
}

func TestFilterK8sPipelines_EQ_NEQ(t *testing.T) {
	// Build a simple Kubernetes Pipeline object
	k8sPipeline := v2beta1crd.Pipeline{}
	k8sPipeline.Name = "my-pipeline"
	k8sPipeline.Spec.DisplayName = "Display"
	k8sPipeline.Namespace = "ns1"

	// EQ against pipelines.Name
	eqFilter := &Filter{eq: map[string][]interface{}{"pipelines.Name": {"my-pipeline"}}}
	found, err := eqFilter.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for EQ: %v", err)
	}
	if !found {
		t.Fatalf("expected EQ filter to match")
	}

	// NEQ against pipelines.Name with different value (no NEQ values match actual field)
	neqFilter := &Filter{neq: map[string][]interface{}{"pipelines.Name": {"other"}}}
	found, err = neqFilter.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for NEQ: %v", err)
	}
	if !found {
		t.Fatalf("expected NEQ filter to match when value differs")
	}

	// NEQ should not match when equal (the field equals one of the NEQ values)
	neqNoMatch := &Filter{neq: map[string][]interface{}{"pipelines.Name": {"my-pipeline"}}}
	found, err = neqNoMatch.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for NEQ equal case: %v", err)
	}
	if found {
		t.Fatalf("expected NEQ filter not to match when value equals")
	}

	// EQ should not match when not equal
	eqNoMatch := &Filter{eq: map[string][]interface{}{"pipelines.Name": {"other"}}}
	found, err = eqNoMatch.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for EQ unequal case: %v", err)
	}
	if found {
		t.Fatalf("expected EQ filter not to match when value differs")
	}
	// NEQ with multiple values: should match only if field is not equal to any provided
	neqMulti := &Filter{neq: map[string][]interface{}{"pipelines.Name": {"x", "y"}}}
	found, err = neqMulti.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for NEQ multi: %v", err)
	}
	if !found {
		t.Fatalf("expected NEQ multi to match when none equal")
	}

	// NEQ multi where one equals should not match
	neqMultiNo := &Filter{neq: map[string][]interface{}{"pipelines.Name": {"x", "my-pipeline"}}}
	found, err = neqMultiNo.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for NEQ multi equal case: %v", err)
	}
	if found {
		t.Fatalf("expected NEQ multi not to match when one equals")
	}

	// AND parity across keys: both predicates must hold
	andFilter := &Filter{
		eq:  map[string][]interface{}{"pipelines.Name": {"my-pipeline"}},
		neq: map[string][]interface{}{"pipelines.namespace": {"other-ns"}},
	}
	found, err = andFilter.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for AND filter: %v", err)
	}
	if !found {
		t.Fatalf("expected AND filter to match when both predicates hold")
	}

	andFail := &Filter{
		eq:  map[string][]interface{}{"pipelines.Name": {"my-pipeline"}},
		neq: map[string][]interface{}{"pipelines.namespace": {"ns1"}},
	}
	found, err = andFail.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for AND fail: %v", err)
	}
	if found {
		t.Fatalf("expected AND filter not to match when one predicate fails")
	}

	// EQ case-insensitive: "MY-PIPELINE" should match "my-pipeline" when caseInsensitiveKeys is set
	eqCaseInsensitive := &Filter{
		eq:                  map[string][]interface{}{"pipelines.Name": {"MY-PIPELINE"}},
		caseInsensitiveKeys: map[string]struct{}{"pipelines.Name": {}},
	}
	found, err = eqCaseInsensitive.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for EQ case-insensitive: %v", err)
	}
	if !found {
		t.Fatalf("expected EQ filter to match case-insensitively")
	}

	// NEQ case-insensitive: "MY-PIPELINE" should be considered equal, so NEQ should not match
	neqCaseInsensitive := &Filter{
		neq:                 map[string][]interface{}{"pipelines.Name": {"MY-PIPELINE"}},
		caseInsensitiveKeys: map[string]struct{}{"pipelines.Name": {}},
	}
	found, err = neqCaseInsensitive.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for NEQ case-insensitive: %v", err)
	}
	if found {
		t.Fatalf("expected NEQ filter not to match when value matches case-insensitively")
	}

	// EQ exact: without caseInsensitiveKeys, "MY-PIPELINE" should NOT match "my-pipeline"
	eqExact := &Filter{eq: map[string][]interface{}{"pipelines.Name": {"MY-PIPELINE"}}}
	found, err = eqExact.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for EQ exact: %v", err)
	}
	if found {
		t.Fatalf("expected EQ filter not to match without case-insensitive flag")
	}
}

func TestFilterK8sPipelines_IN(t *testing.T) {
	k8sPipeline := v2beta1crd.Pipeline{}
	k8sPipeline.Name = "my-pipeline"
	k8sPipeline.Namespace = "ns1"

	// IN with string list should match
	inFilter := &Filter{in: map[string][]interface{}{"pipelines.Name": {[]string{"a", "my-pipeline", "b"}}}}
	found, err := inFilter.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for IN: %v", err)
	}
	if !found {
		t.Fatalf("expected IN filter to match when value in list")
	}

	// IN with non-matching list should not match
	inNo := &Filter{in: map[string][]interface{}{"pipelines.Name": {[]string{"x", "y"}}}}
	found, err = inNo.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for IN non-match: %v", err)
	}
	if found {
		t.Fatalf("expected IN filter not to match when value not in list")
	}

	// IN with multiple lists (AND semantics across lists): must be in all lists -> impossible here
	inMulti := &Filter{in: map[string][]interface{}{"pipelines.Name": {[]string{"my-pipeline"}, []string{"x"}}}}
	found, err = inMulti.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for IN multi: %v", err)
	}
	if found {
		t.Fatalf("expected IN multi not to match when not in all lists")
	}

	// IN with multiple lists where value is in all lists should match
	inMultiOK := &Filter{in: map[string][]interface{}{"pipelines.Name": {[]string{"a", "my-pipeline"}, []string{"my-pipeline", "b"}}}}
	found, err = inMultiOK.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for IN multi ok: %v", err)
	}
	if !found {
		t.Fatalf("expected IN multi to match when present in all lists")
	}

	// IN case-insensitive: "MY-PIPELINE" should match "my-pipeline" when caseInsensitiveKeys is set
	inCaseInsensitive := &Filter{
		in:                  map[string][]interface{}{"pipelines.Name": {[]string{"a", "MY-PIPELINE"}}},
		caseInsensitiveKeys: map[string]struct{}{"pipelines.Name": {}},
	}
	found, err = inCaseInsensitive.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for IN case-insensitive: %v", err)
	}
	if !found {
		t.Fatalf("expected IN filter to match case-insensitively")
	}

	// IN exact: without caseInsensitiveKeys, "MY-PIPELINE" should NOT match "my-pipeline"
	inExact := &Filter{in: map[string][]interface{}{"pipelines.Name": {[]string{"a", "MY-PIPELINE"}}}}
	found, err = inExact.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for IN exact: %v", err)
	}
	if found {
		t.Fatalf("expected IN filter not to match without case-insensitive flag")
	}
}

func TestFilterK8sPipelines_SUBSTRING(t *testing.T) {
	k8sPipeline := v2beta1crd.Pipeline{}
	k8sPipeline.Name = "my-pipeline"
	k8sPipeline.Spec.DisplayName = "My Display"

	// All substrings must be present
	subOK := &Filter{substring: map[string][]interface{}{"pipelines.Name": {"my", "pipe"}}}
	found, err := subOK.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for substring ok: %v", err)
	}
	if !found {
		t.Fatalf("expected substring filter to match when all substrings present")
	}

	// One substring missing -> no match
	subNo := &Filter{substring: map[string][]interface{}{"pipelines.Name": {"my", "zzz"}}}
	found, err = subNo.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for substring no: %v", err)
	}
	if found {
		t.Fatalf("expected substring filter not to match when a substring missing")
	}

	// IS_SUBSTRING case-insensitive: "Pipeline" should match "my-pipeline"
	subCaseInsensitive := &Filter{substring: map[string][]interface{}{"pipelines.Name": {"Pipeline"}}}
	found, err = subCaseInsensitive.FilterK8sPipelines(k8sPipeline)
	if err != nil {
		t.Fatalf("unexpected error for substring case-insensitive: %v", err)
	}
	if !found {
		t.Fatalf("expected IS_SUBSTRING filter to match case-insensitively")
	}
}

func TestFilterK8sPipelines_UnsupportedOps(t *testing.T) {
	k8sPipeline := v2beta1crd.Pipeline{}
	k8sPipeline.Name = "p"
	// Using gt should return an error
	f := &Filter{gt: map[string][]interface{}{"pipelines.Name": {"x"}}}
	_, err := f.FilterK8sPipelines(k8sPipeline)
	if err == nil {
		t.Fatalf("expected error for unsupported gt operator in K8s filter")
	}
}

func TestFilterK8sPipelineVersions_EQ_NEQ_IN(t *testing.T) {
	// Build a simple Kubernetes PipelineVersion object
	k8sPv := v2beta1crd.PipelineVersion{}
	k8sPv.Name = "v1"
	k8sPv.Spec.DisplayName = "Version One"
	k8sPv.Namespace = "ns1"

	// EQ on name
	eq := &Filter{eq: map[string][]interface{}{"pipeline_versions.Name": {"v1"}}}
	found, err := eq.FilterK8sPipelineVersions(k8sPv)
	if err != nil {
		t.Fatalf("unexpected error EQ: %v", err)
	}
	if !found {
		t.Fatalf("expected EQ to match for versions")
	}

	// NEQ non-matching
	neq := &Filter{neq: map[string][]interface{}{"pipeline_versions.Name": {"other"}}}
	found, err = neq.FilterK8sPipelineVersions(k8sPv)
	if err != nil {
		t.Fatalf("unexpected error NEQ: %v", err)
	}
	if !found {
		t.Fatalf("expected NEQ to match when not equal for versions")
	}

	// NEQ equal should fail
	neqFail := &Filter{neq: map[string][]interface{}{"pipeline_versions.Name": {"v1"}}}
	found, err = neqFail.FilterK8sPipelineVersions(k8sPv)
	if err != nil {
		t.Fatalf("unexpected error NEQ equal: %v", err)
	}
	if found {
		t.Fatalf("expected NEQ not to match when equal for versions")
	}

	// IN match
	inMatch := &Filter{in: map[string][]interface{}{"pipeline_versions.Name": {[]string{"a", "v1"}}}}
	found, err = inMatch.FilterK8sPipelineVersions(k8sPv)
	if err != nil {
		t.Fatalf("unexpected error IN match: %v", err)
	}
	if !found {
		t.Fatalf("expected IN to match for versions")
	}

	// IN non-match
	inNo := &Filter{in: map[string][]interface{}{"pipeline_versions.Name": {[]string{"x", "y"}}}}
	found, err = inNo.FilterK8sPipelineVersions(k8sPv)
	if err != nil {
		t.Fatalf("unexpected error IN non-match: %v", err)
	}
	if found {
		t.Fatalf("expected IN not to match for versions when not in list")
	}

	// IN with two lists requires membership in both (AND semantics across lists) -> should fail
	inMulti := &Filter{in: map[string][]interface{}{"pipeline_versions.Name": {[]string{"v1"}, []string{"z"}}}}
	found, err = inMulti.FilterK8sPipelineVersions(k8sPv)
	if err != nil {
		t.Fatalf("unexpected error IN multi: %v", err)
	}
	if found {
		t.Fatalf("expected IN multi not to match when not in all lists for versions")
	}

	// IN with two lists where both contain value -> should match
	inMultiOK := &Filter{in: map[string][]interface{}{"pipeline_versions.Name": {[]string{"v1", "x"}, []string{"y", "v1"}}}}
	found, err = inMultiOK.FilterK8sPipelineVersions(k8sPv)
	if err != nil {
		t.Fatalf("unexpected error IN multi ok for versions: %v", err)
	}
	if !found {
		t.Fatalf("expected IN multi ok to match when present in all lists for versions")
	}
}

func TestFilterK8sPipelineVersions_SUBSTRING_AND(t *testing.T) {
	k8sPv := v2beta1crd.PipelineVersion{}
	k8sPv.Name = "v1"
	k8sPv.Spec.DisplayName = "Version One"

	// Substring on display name
	subOK := &Filter{substring: map[string][]interface{}{"pipeline_versions.DisplayName": {"Version", "One"}}}
	found, err := subOK.FilterK8sPipelineVersions(k8sPv)
	if err != nil {
		t.Fatalf("unexpected error substring versions ok: %v", err)
	}
	if !found {
		t.Fatalf("expected substring to match on versions display name")
	}

	// AND across keys: EQ name and substring display name
	andFilter := &Filter{
		eq:        map[string][]interface{}{"pipeline_versions.Name": {"v1"}},
		substring: map[string][]interface{}{"pipeline_versions.DisplayName": {"Version"}},
	}
	found, err = andFilter.FilterK8sPipelineVersions(k8sPv)
	if err != nil {
		t.Fatalf("unexpected error versions AND: %v", err)
	}
	if !found {
		t.Fatalf("expected versions AND filter to match")
	}
}

func TestNewWithKeyMap(t *testing.T) {
	filterProto := &apiv2.Filter{
		Predicates: []*apiv2.Predicate{
			{
				Key:       "finished_at",
				Operation: apiv2.Predicate_GREATER_THAN,
				Value:     &apiv2.Predicate_StringValue{StringValue: "SomeTime"},
			},
		},
	}

	want := &Filter{
		gt: map[string][]interface{}{"runs.FinishedAtInSec": {"SomeTime"}},
	}

	got, err := NewWithKeyMap(filterProto, (&model.Run{}).APIToModelFieldMap(), "runs")

	if err != nil || !cmp.Equal(got, want, cmpopts.EquateEmpty(), protocmp.Transform(), cmp.AllowUnexported(Filter{})) {
		t.Errorf("NewWithKeyMap(%+v):\nGot: %+v, Error: %v\nWant:\n%+v, Error: nil\n", filterProto, got, err, want)
	}
}

func TestFilter_ReplaceKeys(t *testing.T) {
	argEQ := make(map[string][]interface{})
	argEQ["namespace"] = append(argEQ["namespace"], "kubeflow")
	argEQ["created_at"] = append(argEQ["created_at"], int64(100))

	argIN := make(map[string][]interface{})
	argIN["name"] = append(argIN["name"], "MyPipeline")
	argIN["name"] = append(argIN["name"], "Default")

	expectedEQ := make(map[string][]interface{})
	expectedEQ["pipelines.Namespace"] = append(expectedEQ["pipelines.Namespace"], "kubeflow")
	expectedEQ["pipelines.CreatedAtInSec"] = append(expectedEQ["pipelines.CreatedAtInSec"], int64(100))

	expectedIN := make(map[string][]interface{})
	expectedIN["pipelines.Name"] = append(expectedIN["pipelines.Name"], "MyPipeline")
	expectedIN["pipelines.Name"] = append(expectedIN["pipelines.Name"], "Default")

	tests := []struct {
		name       string
		filter     *Filter
		replaceMap map[string]string
		prefix     string
		want       *Filter
	}{
		{
			"valid - pipelines",
			&Filter{
				eq: argEQ,
				in: argIN,
			},
			map[string]string{
				"id":          "UUID",
				"pipeline_id": "UUID",
				"name":        "Name",
				"DisplayName": "DisplayName",
				"created_at":  "CreatedAtInSec",
				"description": "Description",
				"namespace":   "Namespace",
			},
			"pipelines",
			&Filter{
				eq: expectedEQ,
				in: expectedIN,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.filter.ReplaceKeys(tt.replaceMap, tt.prefix, nil)
			assert.Nil(t, err)
			if err != nil || !cmp.Equal(tt.filter, tt.want, cmpopts.EquateEmpty(), protocmp.Transform(), cmp.AllowUnexported(Filter{})) {
				t.Errorf("ReplaceKeys: Got: %v, Error: %v Want: %v", tt.filter, err.Error(), tt.want)
			}
		})
	}
}

func TestFilter_ReplaceKeys_WithCaseInsensitive(t *testing.T) {
	f := &Filter{
		eq: map[string][]interface{}{
			"name":      {"MyPipeline"},
			"namespace": {"kubeflow"},
		},
	}

	keyMap := map[string]string{
		"name":      "Name",
		"namespace": "Namespace",
	}
	caseInsensitive := map[string]struct{}{
		"name": {},
	}

	err := f.ReplaceKeys(keyMap, "pipelines", caseInsensitive)
	assert.Nil(t, err)

	// "name" maps to "pipelines.Name" and should be case-insensitive
	assert.True(t, f.isCaseInsensitive("pipelines.Name"))
	// "namespace" maps to "pipelines.Namespace" and should NOT be case-insensitive
	assert.False(t, f.isCaseInsensitive("pipelines.Namespace"))
}

func TestAddToSelect_WithQuoting(t *testing.T) {
	protoFilter := &apiv2.Filter{
		Predicates: []*apiv2.Predicate{
			{Key: "CreatedAtInSec", Operation: apiv2.Predicate_GREATER_THAN, Value: &apiv2.Predicate_LongValue{LongValue: 100}},
			{Key: "name", Operation: apiv2.Predicate_EQUALS, Value: &apiv2.Predicate_StringValue{StringValue: "test"}},
		},
	}
	filter, err := New(protoFilter)
	assert.NoError(t, err)

	sb := squirrel.Select("mycolumn")
	// pgx style quoting
	quote := func(s string) string { return `"` + s + `"` }

	gotSQL, gotArgs, err := filter.AddToSelect(sb, quote).ToSql()
	assert.NoError(t, err)

	// Without caseInsensitiveKeys, string EQ uses exact comparison (no LOWER)
	wantSQL := `SELECT mycolumn WHERE ("name" = ? AND "CreatedAtInSec" > ?)`
	wantArgs := []interface{}{"test", int64(100)}

	assert.Equal(t, wantSQL, gotSQL)
	assert.Equal(t, wantArgs, gotArgs)
}

func TestAddToSelect_CaseInsensitiveKeys(t *testing.T) {
	// Whitelist fields should use LOWER(); non-whitelist fields should not
	f := &Filter{
		eq:                  map[string][]interface{}{"pipelines.Name": {"MyPipeline"}, "pipelines.UUID": {"abc-123"}},
		neq:                 map[string][]interface{}{"pipelines.Description": {"old"}},
		in:                  map[string][]interface{}{"pipelines.Name": {[]string{"a", "b"}}},
		caseInsensitiveKeys: map[string]struct{}{"pipelines.Name": {}, "pipelines.Description": {}},
	}

	sb := squirrel.Select("mycolumn")
	gotSQL, gotArgs, err := f.AddToSelect(sb, testQuote).ToSql()
	assert.NoError(t, err)

	// Name (whitelist): LOWER(), UUID (not whitelist): exact
	assert.Contains(t, gotSQL, `LOWER("pipelines"."Name") = LOWER(?)`)
	assert.Contains(t, gotSQL, `"pipelines"."UUID" = ?`)
	assert.Contains(t, gotSQL, `LOWER("pipelines"."Description") <> LOWER(?)`)
	assert.Contains(t, gotSQL, `LOWER("pipelines"."Name") IN (LOWER(?), LOWER(?))`)

	assert.Equal(t, 5, len(gotArgs))
}

func TestAddToSelect_StringIN_NoCaseInsensitive(t *testing.T) {
	// String IN without caseInsensitiveKeys should use exact comparison
	f := &Filter{
		in: map[string][]interface{}{"status": {[]string{"Running", "Stopped"}}},
	}

	sb := squirrel.Select("mycolumn")
	gotSQL, gotArgs, err := f.AddToSelect(sb, testQuote).ToSql()
	assert.NoError(t, err)

	assert.Equal(t, `SELECT mycolumn WHERE ("status" IN (?,?))`, gotSQL)
	assert.Equal(t, []interface{}{"Running", "Stopped"}, gotArgs)
}

func TestSetCaseInsensitiveFields_RestoresServerSemantics(t *testing.T) {
	// The token tries to make an identifier case-insensitive while omitting the
	// model's case-insensitive name field. Restoring it must correct both.
	const tokenFilter = `{
		"EQ":{"pipelines.Name":["MixedCase"],"pipelines.UUID":["ExactID"]},
		"NEQ":{"pipelines.Description":["Excluded"]},
		"GT":{"pipelines.CreatedAtInSec":[1]},
		"GTE":{"pipelines.CreatedAtInSec":[2]},
		"LT":{"pipelines.CreatedAtInSec":[10]},
		"LTE":{"pipelines.CreatedAtInSec":[9]},
		"IN":{"pipelines.Name":[["First","Second"]]},
		"SUBSTRING":{"pipelines.Description":["Part"]},
		"CaseInsensitiveKeys":{"pipelines.UUID":{},"stale.Name":{}}
	}`
	var f Filter
	if !assert.NoError(t, json.Unmarshal([]byte(tokenFilter), &f)) {
		return
	}
	before, err := json.Marshal(&f)
	if !assert.NoError(t, err) {
		return
	}

	f.SetCaseInsensitiveFields(
		map[string]string{"name": "Name", "id": "UUID"},
		"pipelines", map[string]struct{}{"name": {}},
	)

	sql, args, err := f.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql()
	assert.NoError(t, err)
	assert.Contains(t, sql, `LOWER("pipelines"."Name") = LOWER(?)`)
	assert.Contains(t, sql, `LOWER("pipelines"."Name") IN (LOWER(?), LOWER(?))`)
	assert.Contains(t, sql, `"pipelines"."UUID" = ?`)
	assert.NotContains(t, sql, `LOWER("pipelines"."UUID")`)
	assert.Contains(t, args, "MixedCase")
	assert.Contains(t, args, "ExactID")
	assert.NotContains(t, f.caseInsensitiveKeys, "stale.Name")

	// Every operator, qualified key, and predicate value must survive unchanged.
	after, err := json.Marshal(&f)
	if !assert.NoError(t, err) {
		return
	}
	var beforeFields, afterFields map[string]json.RawMessage
	assert.NoError(t, json.Unmarshal(before, &beforeFields))
	assert.NoError(t, json.Unmarshal(after, &afterFields))
	delete(beforeFields, "CaseInsensitiveKeys")
	delete(afterFields, "CaseInsensitiveKeys")
	assert.Equal(t, beforeFields, afterFields)
}

func TestSetCaseInsensitiveFields_ClearsStaleMetadata(t *testing.T) {
	for _, test := range []struct {
		name   string
		fields map[string]struct{}
	}{
		{name: "nil fields"},
		{name: "empty fields", fields: map[string]struct{}{}},
		{name: "unmapped fields", fields: map[string]struct{}{"unknown": {}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := &Filter{
				eq:                  map[string][]interface{}{"UUID": {"ExactID"}},
				caseInsensitiveKeys: map[string]struct{}{"UUID": {}},
			}
			f.SetCaseInsensitiveFields(map[string]string{"id": "UUID"}, "", test.fields)
			sql, args, err := f.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql()
			assert.NoError(t, err)
			assert.Equal(t, `SELECT UUID WHERE ("UUID" = ?)`, sql)
			assert.Equal(t, []interface{}{"ExactID"}, args)
			assert.Empty(t, f.caseInsensitiveKeys)
		})
	}
}

func TestDistinctFilterComparisons(t *testing.T) {
	input := &apiv2.Filter{}
	for i := range 6000 {
		input.Predicates = append(input.Predicates, &apiv2.Predicate{
			Key: "name", Operation: apiv2.Predicate_NOT_EQUALS,
			Value: &apiv2.Predicate_StringValue{StringValue: strconv.Itoa(i)},
		})
	}
	f, err := New(input)
	require.NoError(t, err)
	calls := 0
	_, args, err := f.AddToSelect(squirrel.Select("UUID"), func(key string) string {
		calls++
		return testQuote(key)
	}).ToSql()
	require.NoError(t, err)
	require.Len(t, args, len(input.Predicates))
	for i, arg := range args {
		require.Equal(t, strconv.Itoa(i), arg)
	}
	require.Equal(t, 1, calls)
}

func BenchmarkRepeatedFilterComparisons(b *testing.B) {
	input := &apiv2.Filter{}
	for i := range 6000 {
		input.Predicates = append(input.Predicates, &apiv2.Predicate{
			Key: "name", Operation: apiv2.Predicate_NOT_EQUALS,
			Value: &apiv2.Predicate_StringValue{StringValue: strconv.Itoa(i % 3)},
		})
	}
	b.ReportAllocs()
	for b.Loop() {
		f, err := New(input)
		if err != nil {
			b.Fatal(err)
		}
		if _, _, err := f.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRepeatedFilterTokenPreservesLegacyCriteria(t *testing.T) {
	f, err := NewFromPredicate([]*Predicate{
		{operation: "NOT_EQUALS", key: "name", value: "a"},
		{operation: "NOT_EQUALS", key: "name", value: "b"},
		{operation: "NOT_EQUALS", key: "name", value: "a"},
	})
	require.NoError(t, err)
	require.NoError(t, f.ReplaceKeys(map[string]string{"name": "Name"}, "pipelines", map[string]struct{}{"name": {}}))
	for range 2 {
		data, err := json.Marshal(f)
		require.NoError(t, err)
		var legacy filterForMarshaling
		require.NoError(t, json.Unmarshal(data, &legacy))
		require.Equal(t, []any{"a", "b", "a"}, legacy.NEQ["pipelines.Name"])
		var next Filter
		require.NoError(t, json.Unmarshal(data, &next))
		require.Equal(t, f, &next)
		_, args, err := next.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql()
		require.NoError(t, err)
		require.Len(t, args, 2)
		f = &next
	}
}

func TestArtifactAliasTokenMatchesFirstPage(t *testing.T) {
	f, err := NewFromPredicate([]*Predicate{
		{operation: "NOT_EQUALS", key: "id", value: "b"},
		{operation: "NOT_EQUALS", key: "artifact_id", value: "a"},
		{operation: "NOT_EQUALS", key: "id", value: "b"},
	})
	require.NoError(t, err)
	require.NoError(t, f.ReplaceKeys(map[string]string{"id": "UUID", "artifact_id": "UUID"}, "artifacts", nil))
	data, err := json.Marshal(f)
	require.NoError(t, err)
	var next Filter
	require.NoError(t, json.Unmarshal(data, &next))
	for _, page := range []*Filter{f, &next} {
		_, args, err := page.AddToSelect(squirrel.Select("UUID"), testQuote).ToSql()
		require.NoError(t, err)
		require.Equal(t, []any{"a", "b"}, args)
	}
	require.Equal(t, f, &next)
}

func TestRepeatedIntegerTokenPreservesLegacyCriteria(t *testing.T) {
	f, err := NewFromPredicate([]*Predicate{
		{operation: "NOT_EQUALS", key: "count", value: int32(2)},
		{operation: "NOT_EQUALS", key: "count", value: int32(1)},
		{operation: "NOT_EQUALS", key: "count", value: int32(2)},
	})
	require.NoError(t, err)
	data, err := json.Marshal(f)
	require.NoError(t, err)
	var next Filter
	require.NoError(t, json.Unmarshal(data, &next))
	require.Equal(t, []any{int64(2), int64(1)}, next.neq["count"])
	restored, err := json.Marshal(&next)
	require.NoError(t, err)
	require.JSONEq(t, string(data), string(restored))
}

func TestTokenPreservesLargeIntegerComparisons(t *testing.T) {
	var f Filter
	require.NoError(t, json.Unmarshal([]byte(`{"NEQ":{"count":[9007199254740992,9007199254740993,9007199254740993,1.25]},"IN":{"value":[[9007199254740993,1.25]]}}`), &f))
	require.Equal(t, []any{int64(9007199254740992), int64(9007199254740993), 1.25}, f.neq["count"])
	require.Equal(t, []any{int64(9007199254740993), 1.25}, f.in["value"][0])
	require.Error(t, json.Unmarshal([]byte(`{"GT":{"count":[9223372036854775808]}}`), &f))
}
