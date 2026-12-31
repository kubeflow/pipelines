// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package history

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/transfer"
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

func TestDecodeNamespaceStreamsTags(t *testing.T) {
	for _, field := range []string{"PipelineTags", "VersionTags"} {
		t.Run(field, func(t *testing.T) {
			head := strings.NewReader(`{"` + field + `":[{"unknown":true},`)
			tail := strings.NewReader(`{}]}`)
			_, err := DecodeNamespaceFrom(t.Context(), io.MultiReader(head, tail))
			require.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument))
			require.Equal(t, len(`{}]}`), tail.Len(), "reject the first invalid tag before reading the next")
		})
	}
	raw := `{"PipelineTags":[{"PipelineID":"p","TagKey":"key","TagValue":"value"}],"VersionTags":[{"PipelineVersionID":"v","TagKey":"build","TagValue":"1"}]}`
	b, err := DecodeNamespaceFrom(t.Context(), iotest.OneByteReader(strings.NewReader(raw)))
	require.NoError(t, err)
	require.Equal(t, []model.PipelineTag{{PipelineID: "p", TagKey: "key", TagValue: "value"}}, b.PipelineTags)
	require.Equal(t, []model.PipelineVersionTag{{PipelineVersionID: "v", TagKey: "build", TagValue: "1"}}, b.VersionTags)
}

func TestDecodeNamespaceStreamBoundaries(t *testing.T) {
	// Use a small budget to exercise both paths without a 256 MiB fixture.
	const limit = 2
	buf := bytes.NewReader([]byte("bad"))
	_, err := decodeNamespace(t.Context(), buf, limit)
	require.ErrorContains(t, err, "Archive exceeds")
	require.Equal(t, 3, buf.Len(), "reject a known oversize archive before parsing")

	_, err = decodeNamespace(t.Context(), strings.NewReader("{} "), limit)
	require.ErrorContains(t, err, "Archive exceeds")
	b, err := decodeNamespace(t.Context(), iotest.DataErrReader(strings.NewReader("{}")), limit)
	require.NoError(t, err)
	require.NotNil(t, b)

	// A complete object still needs a clean end of stream.
	r := io.MultiReader(strings.NewReader("{}"), iotest.ErrReader(io.ErrUnexpectedEOF))
	b, err = DecodeNamespaceFrom(t.Context(), r)
	require.Nil(t, b)
	var readErr *transfer.ArchiveReadError
	require.ErrorAs(t, err, &readErr)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	unread := strings.NewReader("{}")
	_, err = DecodeNamespaceFrom(ctx, unread)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, unread.Len())
}
