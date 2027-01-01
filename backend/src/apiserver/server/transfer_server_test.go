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

package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/transfer"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

type fakeTransferService struct {
	authorize func(context.Context, string, bool) error
	export    func(context.Context, string, transfer.ExportOptions) ([]byte, error)
	restore   func(context.Context, string, []byte, transfer.ImportOptions) (transfer.Summary, error)
}

func (f fakeTransferService) AuthorizeTransfer(ctx context.Context, ns string, importing bool) error {
	if f.authorize != nil {
		return f.authorize(ctx, ns, importing)
	}
	return nil
}
func (f fakeTransferService) ExportTransfer(ctx context.Context, ns string, opts transfer.ExportOptions) ([]byte, error) {
	return f.export(ctx, ns, opts)
}
func (f fakeTransferService) ImportTransfer(ctx context.Context, ns string, data []byte, opts transfer.ImportOptions) (transfer.Summary, error) {
	return f.restore(ctx, ns, data, opts)
}
func transferRequest(path, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}
func TestTransferDownloadPreservesArchiveAndIdentity(t *testing.T) {
	archive := []byte(`{"large_id":9007199254740993}`)
	service := fakeTransferService{
		authorize: func(ctx context.Context, ns string, importing bool) error {
			require.Equal(t, "team", ns)
			require.False(t, importing)
			md, _ := metadata.FromIncomingContext(ctx)
			require.Equal(t, []string{"user@example.org"}, md.Get("kubeflow-userid"))
			return nil
		},
		export: func(_ context.Context, ns string, opts transfer.ExportOptions) ([]byte, error) {
			require.Equal(t, "team", ns)
			require.EqualValues(t, 100, opts.CompletedAfter)
			return archive, nil
		},
	}
	r := transferRequest("/apis/v2/transfer/export?namespace=team", `{"completed_after":100}`)
	r.Header.Set("Kubeflow-Userid", "user@example.org")
	w := httptest.NewRecorder()
	NewTransferServer(service).Export(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, w.Flushed, "flush buffered archive bytes before returning")
	require.Equal(t, archive, w.Body.Bytes())
	require.Contains(t, w.Header().Get("Content-Disposition"), "attachment")
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
}
func TestTransferImportDefaultsToPreviewAndPreservesBytes(t *testing.T) {
	archive := `{"large_id":9007199254740993}`
	for _, suffix := range []string{"", "&dry_run=true", "&dry_run=false"} {
		t.Run(suffix, func(t *testing.T) {
			s := NewTransferServer(fakeTransferService{restore: func(_ context.Context, ns string, data []byte, opts transfer.ImportOptions) (transfer.Summary, error) {
				require.Equal(t, "team", ns)
				require.Equal(t, archive, string(data))
				require.Equal(t, "old-", opts.NamePrefix)
				require.Equal(t, suffix != "&dry_run=false", opts.DryRun)
				return transfer.Summary{Counts: transfer.Counts{Experiments: 2, Schedules: 1}}, nil
			}})
			w := httptest.NewRecorder()
			s.Import(w, transferRequest("/apis/v2/transfer/import?namespace=team&name_prefix=old-"+suffix, archive))
			require.Equal(t, http.StatusOK, w.Code)
			require.Contains(t, w.Body.String(), `"schedules":1`)
			require.Contains(t, w.Body.String(), `"warnings":[]`)
		})
	}
}

type unreadableTransferBody struct{ read bool }

func (b *unreadableTransferBody) Read([]byte) (int, error) {
	b.read = true
	return 0, errors.New("must not read")
}
func (*unreadableTransferBody) Close() error { return nil }
func TestTransferDenialDoesNotReadArchive(t *testing.T) {
	b := &unreadableTransferBody{}
	r := transferRequest("/apis/v2/transfer/import?namespace=other", "{}")
	r.Body = b
	s := NewTransferServer(fakeTransferService{authorize: func(context.Context, string, bool) error {
		return util.NewPermissionDeniedError(errors.New("denied"), "No access to destination")
	}})
	w := httptest.NewRecorder()
	s.Import(w, r)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.False(t, b.read)
}
func TestTransferRejectsInvalidRequestsBeforeEngine(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		export           bool
		want             int
	}{
		{"unknown option", "/export", `{"unknown":1}`, true, 400},
		{"trailing JSON", "/export", `{} {}`, true, 400},
		{"null export", "/export", `null`, true, 400},
		{"reversed interval", "/export", `{"completed_after":20,"completed_before":10}`, true, 400},
		{"invalid dry run", "/import?dry_run=no", "{}", false, 400},
		{"empty archive", "/import", "", false, 400},
		{"large archive", "/import", strings.Repeat("x", 33), false, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewTransferServer(fakeTransferService{})
			s.maxArchiveBytes = 32
			w := httptest.NewRecorder()
			r := transferRequest(tc.path, tc.body)
			if tc.export {
				s.Export(w, r)
			} else {
				s.Import(w, r)
			}
			require.Equal(t, tc.want, w.Code)
		})
	}
}
func TestTransferErrorsDoNotExposeStorageDetails(t *testing.T) {
	for _, tc := range []struct {
		err     error
		code    int
		message string
	}{
		{errors.New("password=private database query"), 500, "Transfer did not complete"},
		{util.NewUnavailableServerError(errors.New("password=private"), "password=private"), 503, "temporarily unavailable"},
		{util.NewAlreadyExistError("Pipeline name conflicts; choose a name prefix"), 409, "choose a name prefix"},
	} {
		s := NewTransferServer(fakeTransferService{restore: func(context.Context, string, []byte, transfer.ImportOptions) (transfer.Summary, error) {
			return transfer.Summary{}, tc.err
		}})
		w := httptest.NewRecorder()
		s.Import(w, transferRequest("/import", "{}"))
		require.Equal(t, tc.code, w.Code)
		require.Contains(t, w.Body.String(), tc.message)
		require.NotContains(t, w.Body.String(), "password=")
	}
}
func TestTransferLimitsConcurrentWorkAndReleasesSlot(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := NewTransferServer(fakeTransferService{export: func(context.Context, string, transfer.ExportOptions) ([]byte, error) {
		close(started)
		<-release
		return []byte("{}"), nil
	}, restore: func(context.Context, string, []byte, transfer.ImportOptions) (transfer.Summary, error) {
		return transfer.Summary{}, nil
	}})
	done := make(chan struct{})
	go func() { defer close(done); s.Export(httptest.NewRecorder(), transferRequest("/export", "{}")) }()
	<-started
	w := httptest.NewRecorder()
	s.Import(w, transferRequest("/import", "{}"))
	require.Equal(t, 429, w.Code)
	close(release)
	<-done
	w = httptest.NewRecorder()
	s.Import(w, transferRequest("/import", "{}"))
	require.Equal(t, 200, w.Code)
}
func TestTransferRejectsMethodsAndMediaTypes(t *testing.T) {
	s := NewTransferServer(fakeTransferService{})
	r := httptest.NewRequest(http.MethodGet, "/export", nil)
	w := httptest.NewRecorder()
	s.Export(w, r)
	require.Equal(t, 405, w.Code)
	r = httptest.NewRequest(http.MethodPost, "/import", io.NopCloser(strings.NewReader("{}")))
	w = httptest.NewRecorder()
	s.Import(w, r)
	require.Equal(t, 415, w.Code)
}

type transferRecorder struct {
	*httptest.ResponseRecorder
	readDeadline, writeDeadline bool
	beforeWrite                 func()
}

func (w *transferRecorder) SetReadDeadline(time.Time) error {
	w.readDeadline = true
	return nil
}

func (w *transferRecorder) SetWriteDeadline(time.Time) error {
	w.writeDeadline = true
	return nil
}

func (w *transferRecorder) Write(p []byte) (int, error) {
	if w.beforeWrite != nil {
		w.beforeWrite()
	}
	return w.ResponseRecorder.Write(p)
}

type transferReaderFunc func([]byte) (int, error)

func (f transferReaderFunc) Read(p []byte) (int, error) { return f(p) }

func TestTransferWaitsForExportOptionsBeforeTakingSlot(t *testing.T) {
	s := NewTransferServer(fakeTransferService{
		export: func(context.Context, string, transfer.ExportOptions) ([]byte, error) {
			return []byte("{}"), nil
		},
		restore: func(context.Context, string, []byte, transfer.ImportOptions) (transfer.Summary, error) {
			return transfer.Summary{}, nil
		},
	})
	req := transferRequest("/export", "")
	body := strings.NewReader("{}")
	req.Body = io.NopCloser(transferReaderFunc(func(p []byte) (int, error) {
		// A second request can use the slot while the first awaits its options.
		if body.Len() != 0 {
			w := httptest.NewRecorder()
			s.Import(w, transferRequest("/import", "{}"))
			require.Equal(t, http.StatusOK, w.Code)
		}
		return body.Read(p)
	}))
	w := &transferRecorder{ResponseRecorder: httptest.NewRecorder()}
	s.Export(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.False(t, w.readDeadline, "do not override the HTTP server's deadlines")
	require.False(t, w.writeDeadline)
}

func TestTransferImportReleasesSlotBeforeSummary(t *testing.T) {
	s := NewTransferServer(fakeTransferService{
		restore: func(context.Context, string, []byte, transfer.ImportOptions) (transfer.Summary, error) {
			return transfer.Summary{}, nil
		},
	})
	w := &transferRecorder{ResponseRecorder: httptest.NewRecorder()}
	w.beforeWrite = func() {
		// The archive has been processed. A client still reading the summary
		// should not delay the next transfer.
		next := httptest.NewRecorder()
		s.Import(next, transferRequest("/import", "{}"))
		require.Equal(t, http.StatusOK, next.Code)
	}
	s.Import(w, transferRequest("/import", "{}"))
	require.Equal(t, http.StatusOK, w.Code)
	require.False(t, w.readDeadline)
	require.False(t, w.writeDeadline)
}

func TestTransferReleasesSlotAfterUploadTimeout(t *testing.T) {
	s := NewTransferServer(fakeTransferService{
		restore: func(context.Context, string, []byte, transfer.ImportOptions) (transfer.Summary, error) {
			return transfer.Summary{}, nil
		},
	})
	w := httptest.NewRecorder()
	req := transferRequest("/import", "")
	req.Body = io.NopCloser(transferReaderFunc(func([]byte) (int, error) {
		return 0, context.DeadlineExceeded
	}))
	s.Import(w, req)
	require.Equal(t, http.StatusRequestTimeout, w.Code)
	w = httptest.NewRecorder()
	s.Import(w, transferRequest("/import", "{}"))
	require.Equal(t, http.StatusOK, w.Code)
}

type blockedTransferWriter struct {
	*stalledResponseWriter
	started chan struct{}
}

func (w *blockedTransferWriter) Write([]byte) (int, error) {
	close(w.started)
	select {
	case <-w.expired:
		return 0, context.DeadlineExceeded
	case <-time.After(10 * time.Minute):
		return 0, io.ErrClosedPipe
	}
}

func TestTransferInterruptedExport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{"canceled", true},
		{"stalled", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := NewTransferServer(fakeTransferService{
					export: func(context.Context, string, transfer.ExportOptions) ([]byte, error) {
						return []byte("{}"), nil
					},
					restore: func(context.Context, string, []byte, transfer.ImportOptions) (transfer.Summary, error) {
						return transfer.Summary{}, nil
					},
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &blockedTransferWriter{&stalledResponseWriter{httptest.NewRecorder(), make(chan struct{})}, make(chan struct{})}
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.Export(w, transferRequest("/export?namespace=a", "{}").WithContext(ctx))
				}()
				<-w.started
				preview := func() int {
					next := httptest.NewRecorder()
					s.Import(next, transferRequest("/import?namespace=b", "{}"))
					return next.Code
				}
				require.Equal(t, http.StatusTooManyRequests, preview())
				if tc.cancel {
					cancel()
				} else {
					time.Sleep(2 * time.Minute)
				}
				synctest.Wait()
				status := preview()
				<-done
				require.Equal(t, http.StatusOK, status, "interrupted export should release the slot")
			})
		})
	}
}

type stalledTransferFlusher struct {
	*stalledResponseWriter
}

func (w *stalledTransferFlusher) FlushError() error {
	select {
	case <-w.expired:
		return context.DeadlineExceeded
	case <-time.After(10 * time.Minute):
		return io.ErrClosedPipe
	}
}

func TestTransferExportFinalFlush(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancelAfter time.Duration
		wantElapsed time.Duration
	}{
		{"canceled", time.Second, time.Second},
		{"stalled", 0, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancelAfter > 0 {
					defer time.AfterFunc(tc.cancelAfter, cancel).Stop()
				}
				w := &stalledTransferFlusher{&stalledResponseWriter{httptest.NewRecorder(), make(chan struct{})}}
				start := time.Now()
				err := writeTransferArchive(ctx, w, strings.NewReader("{}"))
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, tc.wantElapsed, time.Since(start))
				require.Equal(t, "{}", w.Body.String())
			})
		})
	}
}

func TestTransferProgressingExport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		archive := []byte(`{"name":"` + strings.Repeat("x", 128<<10) + `"}`)
		s := NewTransferServer(fakeTransferService{
			export: func(context.Context, string, transfer.ExportOptions) ([]byte, error) {
				return archive, nil
			},
		})
		w := &transferRecorder{ResponseRecorder: httptest.NewRecorder()}
		w.beforeWrite = func() { time.Sleep(time.Minute) }
		start := time.Now()
		s.Export(w, transferRequest("/export", "{}"))
		require.Greater(t, time.Since(start), 2*time.Minute)
		require.False(t, w.writeDeadline)
		require.Equal(t, archive, w.Body.Bytes())
		require.Equal(t, strconv.Itoa(len(archive)), w.Header().Get("Content-Length"))
	})
}
