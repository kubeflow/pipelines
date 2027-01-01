// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package history

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/stretchr/testify/require"
)

func TestNamespaceArchiveEncoding(t *testing.T) {
	fixture := namespaceFixture(t, database(t))
	populated := &NamespaceBundle{
		Bundle: Bundle{
			Format: TransferFormat, Source: "source", Schema: "schema",
			Experiments:  []model.Experiment{{Name: "one"}, {Name: "two"}},
			Pipelines:    []model.Pipeline{{Name: "<a>&\n", Tags: map[string]string{"k": "\u2028"}}},
			Versions:     []model.PipelineVersion{{Name: "version"}},
			PipelineTags: []model.PipelineTag{{TagKey: "key", TagValue: "value"}},
			VersionTags:  []model.PipelineVersionTag{},
			Entries: []Entry{
				{
					Run:       model.Run{DisplayName: "example"},
					Tasks:     []model.Task{{Name: "one"}, {Name: "two"}},
					Artifacts: []model.Artifact{{Metadata: model.JSONData{"id": json.Number("9007199254740993")}}},
					Links:     []model.ArtifactTask{{TaskID: "one"}},
					Metrics:   []model.RunMetricV1{{Name: "accuracy"}},
				},
				{Tasks: []model.Task{}, Links: []model.ArtifactTask{}},
			},
		},
		Namespace: "team", RuntimeNamespace: "team", Schedules: []model.Job{{DisplayName: "job"}},
	}
	for _, bundle := range []*NamespaceBundle{{}, fixture, populated} {
		want, err := json.Marshal(bundle)
		require.NoError(t, err)
		archive, err := PrepareNamespaceArchive(t.Context(), bundle)
		require.NoError(t, err)
		require.Equal(t, int64(len(want)), archive.Size())
		var buf bytes.Buffer
		n, err := archive.WriteTo(&buf)
		require.NoError(t, err)
		require.Equal(t, archive.Size(), n)
		require.Equal(t, want, buf.Bytes())
		_, err = DecodeNamespace(buf.Bytes())
		require.NoError(t, err)
	}
	for _, value := range []any{
		populated.Experiments[0], populated.Pipelines[0], populated.Versions[0],
		populated.Schedules[0], &populated.Entries[0], &populated.Entries[1],
	} {
		const prefix = "old-<team>\n"
		original := value
		if entry, ok := value.(*Entry); ok {
			// The previous receipt encoder received an Entry value.
			original = *entry
		}
		want, err := digest([]any{prefix, original})
		require.NoError(t, err)
		got, err := transferDigest(t.Context(), prefix, value)
		require.NoError(t, err)
		require.Equal(t, want, got, "previous receipts must still match")
	}
}

type archiveWriteFunc func([]byte) (int, error)

func (f archiveWriteFunc) Write(p []byte) (int, error) { return f(p) }

func historyWithTasks(count int) *NamespaceBundle {
	rows := make([]model.Task, count)
	text := strings.Repeat("x", 64<<10)
	for i := range rows {
		rows[i].TypeAttrs = model.JSONData{"text": text}
	}
	return &NamespaceBundle{Bundle: Bundle{Entries: []Entry{{Tasks: rows}}}}
}

func TestNamespaceArchiveStreamsHistory(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	archive, err := PrepareNamespaceArchive(ctx, historyWithTasks(32))
	require.NoError(t, err)
	var largest int
	n, err := archive.WriteTo(archiveWriteFunc(func(data []byte) (int, error) {
		largest = max(largest, len(data))
		return len(data), nil
	}))
	require.NoError(t, err)
	require.Equal(t, archive.Size(), n)
	require.Greater(t, n, int64(2<<20))
	require.Less(t, largest, 128<<10, "a single run's tasks must be encoded individually")
	n, err = archive.WriteTo(archiveWriteFunc(func(data []byte) (int, error) { return len(data) - 1, nil }))
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.Less(t, n, archive.Size())
	n, err = archive.WriteTo(archiveWriteFunc(func(data []byte) (int, error) {
		if len(data) > 64<<10 {
			cancel()
		}
		return len(data), nil
	}))
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, n, archive.Size())
	_, err = PrepareNamespaceArchive(ctx, historyWithTasks(1))
	require.ErrorIs(t, err, context.Canceled)
}

func TestNamespaceArchiveRejectsEncodingErrorBeforeDownload(t *testing.T) {
	b := historyWithTasks(2)
	b.Entries[0].Tasks[1].TypeAttrs["bad"] = math.NaN()
	archive, err := PrepareNamespaceArchive(t.Context(), b)
	require.Error(t, err)
	require.Nil(t, archive)
	_, err = transferDigest(t.Context(), "", &b.Entries[0])
	require.Error(t, err)
}

func BenchmarkTransferReceipt(b *testing.B) {
	bundle := historyWithTasks(256)
	entry := &bundle.Entries[0]
	b.Run("whole-entry", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := digest([]any{"prefix", *entry}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("stream", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := transferDigest(b.Context(), "prefix", entry); err != nil {
				b.Fatal(err)
			}
		}
	})
}
