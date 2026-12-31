// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/history"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/transfer"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func newImportTestServer(t testing.TB) *TransferServer {
	t.Helper()
	old := viper.Get("MULTIUSER")
	viper.Set("MULTIUSER", false)
	t.Cleanup(func() { viper.Set("MULTIUSER", old) })
	clients := resource.NewFakeClientManagerOrFatalV2()
	t.Cleanup(func() { require.NoError(t, clients.Close()) })
	return NewTransferServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))
}

func TestTransferImportStopsAtInvalidField(t *testing.T) {
	s := newImportTestServer(t)
	tail := strings.NewReader("false}")
	req := transferRequest("/import?namespace=team", "")
	req.ContentLength = -1
	req.Body = io.NopCloser(io.MultiReader(strings.NewReader(`{"unknown":`), tail))
	w := httptest.NewRecorder()
	s.Import(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "Invalid transfer archive")
	require.Equal(t, len("false}"), tail.Len(), "reject an unknown field without buffering the rest of the upload")
}

func transferImportFixture(t testing.TB, count int) string {
	t.Helper()
	// Export an empty catalog to get the running server's schema signature.
	source := newImportTestServer(t)
	template, err := source.service.ExportTransfer(t.Context(), "team", transfer.ExportOptions{})
	require.NoError(t, err)
	archive, err := history.DecodeNamespace(template)
	require.NoError(t, err)
	description := strings.Repeat("x", 64<<10)
	for i := range count {
		id := fmt.Sprintf("experiment-%d", i)
		archive.Experiments = append(archive.Experiments, model.Experiment{
			UUID: id, Name: id, Namespace: "team", Description: description,
		})
	}
	raw, err := json.Marshal(archive)
	require.NoError(t, err)
	return string(raw)
}

func BenchmarkTransferImport(b *testing.B) {
	for _, rows := range []int{4, 64, 256} {
		b.Run(fmt.Sprintf("rows-%d", rows), func(b *testing.B) {
			s := newImportTestServer(b)
			archive := transferImportFixture(b, rows)
			b.SetBytes(int64(len(archive)))
			b.ReportAllocs()
			for b.Loop() {
				w := httptest.NewRecorder()
				s.Import(w, transferRequest("/import?namespace=team", archive))
				if w.Code != http.StatusOK {
					b.Fatalf("preview failed (%d): %s", w.Code, w.Body)
				}
			}
		})
	}
}

func BenchmarkTransferExport(b *testing.B) {
	for _, rows := range []int{4, 64, 256} {
		b.Run(fmt.Sprintf("rows-%d", rows), func(b *testing.B) {
			s := newImportTestServer(b)
			w := httptest.NewRecorder()
			s.Import(w, transferRequest("/import?namespace=team&dry_run=false", transferImportFixture(b, rows)))
			require.Equal(b, http.StatusOK, w.Code, w.Body.String())
			archive, err := s.service.ExportTransfer(b.Context(), "team", transfer.ExportOptions{})
			require.NoError(b, err)
			bundle, err := history.DecodeNamespace(archive)
			require.NoError(b, err)
			require.Len(b, bundle.Experiments, rows)
			size := len(archive)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				data, err := s.service.ExportTransfer(b.Context(), "team", transfer.ExportOptions{})
				if err != nil || len(data) != size {
					b.Fatalf("export returned %d bytes, want %d, err = %v", len(data), size, err)
				}
			}
		})
	}
}

func TestTransferImportStreamingErrors(t *testing.T) {
	s := newImportTestServer(t)
	archive := transferImportFixture(t, 1)
	s.maxArchiveBytes = int64(len(archive))
	for _, tc := range []struct {
		name    string
		input   string
		readErr error
		status  int
		message string
	}{
		{"empty", "", nil, http.StatusBadRequest, "Select a nonempty transfer archive"},
		{"truncated", archive[:len(archive)-1], nil, http.StatusBadRequest, "Invalid transfer archive"},
		{"second object", "{} {}", nil, http.StatusBadRequest, "exactly one JSON object"},
		{"over limit", archive + " ", nil, http.StatusRequestEntityTooLarge, "Archive exceeds"},
		{"late timeout", archive, context.DeadlineExceeded, http.StatusRequestTimeout, "Transfer upload timed out"},
		{"late read failure", archive, errors.New("private read error"), http.StatusBadRequest, "Could not read the archive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := transferRequest("/import?namespace=team&dry_run=false", "")
			r.ContentLength = -1
			input := strings.NewReader(tc.input)
			r.Body = io.NopCloser(transferReaderFunc(func(p []byte) (int, error) {
				n, err := input.Read(p)
				if n > 0 && input.Len() == 0 && tc.readErr != nil {
					return n, tc.readErr
				}
				return n, err
			}))
			w := httptest.NewRecorder()
			s.Import(w, r)
			require.Equal(t, tc.status, w.Code)
			require.Contains(t, w.Body.String(), tc.message)
			require.NotContains(t, w.Body.String(), "private read error")
		})
	}
	// A read error accompanying the last bytes must not publish an import.
	w := httptest.NewRecorder()
	s.Import(w, transferRequest("/import?namespace=team&dry_run=false", archive))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"imported":1`)
}

func TestTransferImportCancellation(t *testing.T) {
	s := newImportTestServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := transferRequest("/import?namespace=team&dry_run=false", "").WithContext(ctx)
	r.ContentLength = -1
	reads := 0
	r.Body = io.NopCloser(transferReaderFunc(func(p []byte) (int, error) {
		reads++
		if reads == 1 {
			cancel()
			return copy(p, `{"namespace":"team",`), nil
		}
		return 0, io.EOF
	}))
	w := httptest.NewRecorder()
	s.Import(w, r)
	require.Equal(t, 1, reads)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Empty(t, s.active)
}

func TestTransferImportStreamRoundTrip(t *testing.T) {
	s := newImportTestServer(t)
	archive := transferImportFixture(t, 32)
	s.maxArchiveBytes = int64(len(archive))
	for _, step := range []struct {
		query             string
		dryRun            bool
		imported, skipped int
	}{
		{"", true, 32, 0},
		{"&dry_run=false", false, 32, 0},
		{"&dry_run=false", false, 0, 32},
	} {
		w := httptest.NewRecorder()
		req := transferRequest("/import?namespace=team"+step.query, archive)
		req.ContentLength = -1
		s.Import(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var result transfer.Summary
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, step.dryRun, result.DryRun)
		require.Equal(t, step.imported, result.Imported)
		require.Equal(t, step.skipped, result.Skipped)
	}
	w := httptest.NewRecorder()
	s.maxArchiveBytes = transfer.MaxArchiveBytes
	s.Export(w, transferRequest("/export?namespace=team", "{}"))
	require.Equal(t, http.StatusOK, w.Code)
	got, err := history.DecodeNamespace(w.Body.Bytes())
	require.NoError(t, err)
	require.Len(t, got.Experiments, 32)
	for _, e := range got.Experiments {
		require.Equal(t, strings.Repeat("x", 64<<10), e.Description)
	}
}
