// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/history"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/transfer"
	"github.com/stretchr/testify/require"
)

// Leave the real catalog and history paths in place but fail on the compatibility API.
type streamingOnlyTransferService struct{ *resource.ResourceManager }

func (streamingOnlyTransferService) ExportTransfer(context.Context, string, transfer.ExportOptions) ([]byte, error) {
	return nil, errors.New("unexpected buffered export")
}

func populatedTransferServer(t testing.TB, rows int) *TransferServer {
	t.Helper()
	server := newImportTestServer(t)
	w := httptest.NewRecorder()
	server.Import(w, transferRequest("/import?namespace=team&dry_run=false", transferImportFixture(t, rows)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	return server
}

func TestTransferDownloadStreamsPreparedArchive(t *testing.T) {
	s := populatedTransferServer(t, 4)
	original, err := s.service.ExportTransfer(t.Context(), "team", transfer.ExportOptions{})
	require.NoError(t, err)
	s.service = streamingOnlyTransferService{s.service.(*resource.ResourceManager)}
	w := httptest.NewRecorder()
	s.Export(w, transferRequest("/export?namespace=team", "{}"))
	require.Equal(t, http.StatusOK, w.Code, "download must not call the byte-only export path")
	require.Equal(t, strconv.Itoa(len(original)), w.Header().Get("Content-Length"))
	require.Equal(t, original, w.Body.Bytes())
	require.True(t, w.Flushed)
	decoded, err := history.DecodeNamespace(w.Body.Bytes())
	require.NoError(t, err)
	require.Len(t, decoded.Experiments, 4)
	s.maxArchiveBytes = int64(len(original) - 1)
	w = httptest.NewRecorder()
	s.Export(w, transferRequest("/export?namespace=team", "{}"))
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	require.Empty(t, w.Header().Get("Content-Disposition"))
}

type countingDownload struct {
	*httptest.ResponseRecorder
	size int
}

func (w *countingDownload) Write(p []byte) (int, error) {
	w.size += len(p)
	return len(p), nil
}

func BenchmarkTransferDownload(b *testing.B) {
	for _, rows := range []int{4, 64, 256} {
		b.Run(fmt.Sprintf("rows-%d", rows), func(b *testing.B) {
			s := populatedTransferServer(b, rows)
			original, err := s.service.ExportTransfer(b.Context(), "team", transfer.ExportOptions{})
			require.NoError(b, err)
			size := len(original)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				w := &countingDownload{ResponseRecorder: httptest.NewRecorder()}
				s.Export(w, transferRequest("/export?namespace=team", "{}"))
				if w.Code != http.StatusOK || w.size != size {
					b.Fatalf("download returned status %d with %d bytes, expected %d", w.Code, w.size, size)
				}
			}
		})
	}
}
