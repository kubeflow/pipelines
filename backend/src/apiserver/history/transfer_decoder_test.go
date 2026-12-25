// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package history

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

func TestDecodeNamespaceRoundTrip(t *testing.T) {
	b := namespaceFixture(t, database(t))
	data, err := json.Marshal(b)
	require.NoError(t, err)
	decoded, err := DecodeNamespace(data)
	require.NoError(t, err)
	require.Equal(t, cloneTransfer(t, b), decoded)
	require.NoError(t, ValidateNamespace(decoded, "team", "team"))
}

func TestDecodeNamespaceKeepsStrictFormat(t *testing.T) {
	for _, data := range []string{
		`null`, `[]`, `{} {}`, `{"unknown":1}`, `{"entries":{}}`,
		`{"Entries":[{"unknown":true}]}`, `{"Entries":[{"Tasks":[{"unknown":true}]}]}`,
		`{"Versions":[{"Tags":{"a":3}}]}`, `{"Entries":[`,
	} {
		_, err := DecodeNamespace([]byte(data))
		require.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), "%s: %v", data, err)
	}
}

func TestDecodeNamespaceExistingLimits(t *testing.T) {
	// Place an invalid row just over the boundary. An unknown-field error
	// would mean that the decoder had already tried to read it.
	rows := func(n int) string { return strings.TrimSuffix(strings.Repeat("{},", n), ",") }
	catalog := `{"Experiments":[` + rows(MaxTransferObjects-1) + `],"Schedules":[{}`
	entries := `{"Entries":[` + rows(MaxTransferRuns)
	history := `{"Entries":[{"Tasks":[{}],"Artifacts":[{}],"Links":[{}]},{"Metrics":[` + rows(MaxTransferRows-3)
	for _, tc := range []struct{ prefix, suffix, label string }{
		{catalog, `]}`, "catalog and schedule objects"},
		{entries, `]}`, "completed runs"},
		{history, `]}]}`, "history rows"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			_, err := DecodeNamespace([]byte(tc.prefix + tc.suffix))
			require.NoError(t, err)
			_, err = DecodeNamespace([]byte(tc.prefix + `,{"unknown":1}` + tc.suffix))
			require.ErrorContains(t, err, tc.label)
			require.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument))
		})
	}
}

func TestDecodeNamespacePreservesNumbersAndTags(t *testing.T) {
	tags := map[string]string{}
	for i := range model.MaxTagsPerEntity + 1 {
		tags[fmt.Sprintf("tag%d", i)] = "value"
	}
	raw, err := json.Marshal(tags)
	require.NoError(t, err)
	archive := `{"Pipelines":[{"Tags":` + string(raw) + `}],"Entries":[{"Artifacts":[{"Metadata":{"id":9007199254740993}}]}]}`
	b, err := DecodeNamespace([]byte(archive))
	require.NoError(t, err)
	require.Equal(t, tags, b.Pipelines[0].Tags)
	require.Equal(t, json.Number("9007199254740993"), b.Entries[0].Artifacts[0].Metadata["id"])
}
