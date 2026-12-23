// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package list

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOrderingVersionAffectedLegacySorts(t *testing.T) {
	cases := []struct {
		model  Listable
		fields []string
	}{
		{&model.Experiment{UUID: "e"}, []string{"storage_state"}},
		{&model.Pipeline{UUID: "p"}, []string{"namespace"}},
		{&model.PipelineVersion{UUID: "v"}, []string{"description"}},
		{&model.Job{UUID: "j"}, []string{"updated_at"}},
		{&model.Run{UUID: "r"}, []string{"state", "state_history", "storage_state", "experiment_id", "namespace", "runtime_details", "recurring_run_id", "scheduled_at", "finished_at"}},
		{&model.Task{UUID: "t"}, []string{"name", "display_name", "parent_task_id", "start_time", "end_time", "scope_path", "lifecycle_message", "lifecycle_category"}},
	}
	for _, tc := range cases {
		for _, field := range tc.fields {
			for _, direction := range []string{"asc", "desc"} {
				t.Run(tc.model.GetModelName()+field+direction, func(t *testing.T) {
					opts, err := NewOptions(tc.model, 2, field+" "+direction, nil)
					require.NoError(t, err)
					encoded, err := opts.NextPageToken(tc.model)
					require.NoError(t, err)
					require.True(t, strings.HasPrefix(encoded, orderingTokenPrefix(opts.OrderingVersion)))
					// This is the base64 decoder used by the actual 2.17.2 token implementation.
					_, oldDecodeError := base64.StdEncoding.DecodeString(encoded)
					require.Error(t, oldDecodeError)
					restored, err := NewOptionsFromToken(encoded, 2)
					require.NoError(t, err)
					require.NoError(t, restored.ValidateOrdering(tc.model))
					require.Equal(t, opts.OrderingVersion, restored.OrderingVersion)
					// Remove metadata as a historical reader would when serializing its own token.
					restored.OrderingVersion = 0
					legacy, err := restored.marshal()
					require.NoError(t, err)
					old, err := NewOptionsFromToken(legacy, 2)
					require.NoError(t, err)
					err = old.ValidateOrdering(tc.model)
					require.Equal(t, codes.FailedPrecondition, status.Code(err))
				})
			}
		}
	}
}

// 2.18 emits bare version-1 tokens for these model fields, with a value
// that may have been normalized instead of the one stored in SQL.
func TestOrderingVersion218StoredValueSorts(t *testing.T) {
	for _, tc := range []struct {
		model Listable
		field string
	}{
		{&model.Experiment{UUID: "e"}, "storage_state"},
		{&model.Run{UUID: "r"}, "storage_state"},
		{&model.Run{UUID: "r"}, "experiment_id"},
		{&model.Run{UUID: "r"}, "namespace"},
		{&model.Run{UUID: "r"}, "runtime_details"},
	} {
		for _, direction := range []string{"asc", "desc"} {
			t.Run(tc.model.GetModelName()+"/"+tc.field+"/"+direction, func(t *testing.T) {
				opts, err := NewOptions(tc.model, 1, tc.field+" "+direction, nil)
				require.NoError(t, err)
				cursor, err := opts.nextPageToken(tc.model)
				require.NoError(t, err)
				cursor.OrderingVersion = 1
				cursor.SortByFieldValue = "AVAILABLE"
				page, err := cursor.marshal()
				require.NoError(t, err)
				old, err := NewOptionsFromToken(page, 1)
				require.NoError(t, err)
				require.Equal(t, codes.FailedPrecondition, status.Code(old.ValidateOrdering(tc.model)))
				page, err = opts.NextPageToken(tc.model)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(page, "kfp2:"), "2.18 must reject a new stored-value cursor")
			})
		}
	}
}

func TestOrderingVersionCompatibleTokensAndUntrustedMetadata(t *testing.T) {
	opts, err := NewOptions(&model.Run{UUID: "r"}, 2, "created_at", nil)
	require.NoError(t, err)
	encoded, err := opts.NextPageToken(&model.Run{UUID: "r"})
	require.NoError(t, err)
	require.NotContains(t, encoded, ":")
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	var fields map[string]interface{}
	require.NoError(t, json.Unmarshal(decoded, &fields))
	encode := func() string {
		b, err := json.Marshal(fields)
		require.NoError(t, err)
		return base64.StdEncoding.EncodeToString(b)
	}
	delete(fields, "OrderingVersion")
	compatible, err := NewOptionsFromToken(encode(), 2)
	require.NoError(t, err)
	require.NoError(t, compatible.ValidateOrdering(&model.Run{}))
	for _, version := range []int{0, 2} {
		fields["OrderingVersion"] = version
		_, err = NewOptionsFromToken("kfp1:"+encode(), 2)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	}
	fields["OrderingVersion"] = 3
	future, err := NewOptionsFromToken(encode(), 2)
	require.NoError(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(future.ValidateOrdering(&model.Run{})))
	fields["OrderingVersion"] = "malformed"
	_, err = NewOptionsFromToken(encode(), 2)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	fields["OrderingVersion"] = 1
	fields["KeyFieldName"] = "UUID; DROP TABLE runs"
	_, err = NewOptionsFromToken(encode(), 2)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	fields["KeyFieldName"] = "UUID"
	fields["OrderingVersion"] = 0
	fields["ModelName"] = "experiments" // A nonnullable model claim cannot override the endpoint.
	fields["SortByFieldName"] = "UUID"
	fields["SortBySQLColumn"] = "State"
	spoofed, err := NewOptionsFromToken(encode(), 2)
	require.NoError(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(spoofed.ValidateOrdering(&model.Run{})))
	_, err = NewOptionsFromToken("kfp3:"+encoded, 2)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = NewOptionsFromToken("kfp1:not-base64", 2)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestOrderingVersionMasterTaskNullableFields(t *testing.T) {
	for _, field := range []string{"StatusMetadata", "StateHistory", "InputParameters", "OutputParameters"} {
		opts := &Options{token: &token{SortByFieldName: field, SortBySQLColumn: field}}
		require.Equal(t, codes.FailedPrecondition, status.Code(opts.ValidateOrdering(model.Task{})))
	}
	opts := &Options{token: &token{SortByFieldName: "State", SortBySQLColumn: "State"}}
	require.NoError(t, opts.ValidateOrdering(model.Task{})) // State is NOT NULL on master.
}
