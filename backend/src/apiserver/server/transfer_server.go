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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/transfer"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

// TransferService keeps HTTP parsing separate from authorized resource transfer.
type TransferService interface {
	AuthorizeTransfer(context.Context, string, bool) error
	ExportTransfer(context.Context, string, transfer.ExportOptions) ([]byte, error)
	ImportTransfer(context.Context, string, []byte, transfer.ImportOptions) (transfer.Summary, error)
}

// A prepared export supports Content-Length and validation before streaming.
type streamingTransferExporter interface {
	PrepareTransferExport(context.Context, string, transfer.ExportOptions) (transfer.Archive, error)
}

func (s *TransferServer) exportArchive(ctx context.Context, namespace string, options transfer.ExportOptions) (transfer.Archive, error) {
	if exporter, ok := s.service.(streamingTransferExporter); ok {
		return exporter.PrepareTransferExport(ctx, namespace, options)
	}
	data, err := s.service.ExportTransfer(ctx, namespace, options)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(data), nil
}

// The API server's ResourceManager can decode directly from the request.
// Keep the original TransferService contract for byte-only implementations.
type streamingTransferImporter interface {
	ImportTransferFrom(context.Context, string, io.Reader, transfer.ImportOptions) (transfer.Summary, error)
}

// TransferServer serves metadata downloads and uploads through the existing
// authenticated HTTP surface, without exposing database credentials to users.
type TransferServer struct {
	service         TransferService
	active          chan struct{}
	maxArchiveBytes int64
}

func NewTransferServer(service TransferService) *TransferServer {
	return &TransferServer{service: service, active: make(chan struct{}, 1), maxArchiveBytes: transfer.MaxArchiveBytes}
}

func transferContext(r *http.Request) context.Context {
	md := metadata.MD{}
	for key, values := range r.Header {
		md.Set(key, values...)
	}
	return metadata.NewIncomingContext(r.Context(), md)
}

func (s *TransferServer) begin(w http.ResponseWriter, r *http.Request, importing bool) (context.Context, bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeTransferError(w, http.StatusMethodNotAllowed, "Use POST for export and import")
		return nil, false
	}
	ctx := transferContext(r)
	if err := s.service.AuthorizeTransfer(ctx, r.URL.Query().Get("namespace"), importing); err != nil {
		transferServiceError(w, err)
		return nil, false
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeTransferError(w, http.StatusUnsupportedMediaType, "Send an application/json archive or export request")
		return nil, false
	}
	return ctx, true
}

// Only one archive may be buffered at a time across all namespaces.
func (s *TransferServer) acquire(w http.ResponseWriter) bool {
	select {
	case s.active <- struct{}{}:
		return true
	default:
		w.Header().Set("Retry-After", "5")
		writeTransferError(w, http.StatusTooManyRequests, "Another transfer is running on this server. Retry shortly")
		return false
	}
}

func transferReadError(w http.ResponseWriter, err error, message string) {
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		writeTransferError(w, http.StatusRequestTimeout, "Transfer upload timed out. Retry or choose a smaller completed-history date range")
		return
	}
	writeTransferError(w, http.StatusBadRequest, message)
}

// Export downloads a namespace archive; the optional time range applies only
// to completed history, never to the full catalog, experiments or schedules.
func (s *TransferServer) Export(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.begin(w, r, false)
	if !ok {
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	var options *transfer.ExportOptions
	if err := decoder.Decode(&options); err != nil || options == nil {
		transferReadError(w, err, "Export options must be one JSON object")
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		transferReadError(w, err, "Export options must contain exactly one JSON object")
		return
	}
	if options.CompletedAfter < 0 || options.CompletedBefore < 0 ||
		(options.CompletedBefore != 0 && options.CompletedBefore <= options.CompletedAfter) {
		writeTransferError(w, http.StatusBadRequest, "Choose a completed-history end time after its start time")
		return
	}
	// The small options body must not occupy the archive slot while in flight.
	if !s.acquire(w) {
		return
	}
	defer func() { <-s.active }()
	archive, err := s.exportArchive(ctx, r.URL.Query().Get("namespace"), *options)
	if err != nil {
		transferServiceError(w, err)
		return
	}
	if archive.Size() > s.maxArchiveBytes {
		writeTransferError(w, http.StatusRequestEntityTooLarge, "Metadata exceeds the archive limit. Export a smaller completed-history date range")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="kfp-transfer.json"`)
	w.Header().Set("Content-Length", strconv.FormatInt(archive.Size(), 10))
	if err := writeTransferArchive(ctx, w, archive); err != nil {
		glog.Warningf("Transfer download interrupted: %v", err)
	}
}

// Keep the write timeout active through the final flush. Progress renews the
// timeout without extending a shorter deadline already set by the server.
func writeTransferArchive(ctx context.Context, w http.ResponseWriter, archive io.WriterTo) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer interruptResponseWrites(ctx, w)()
	timer := time.AfterFunc(transferWriteTimeout, cancel)
	defer timer.Stop()
	w.WriteHeader(http.StatusOK)
	// Coalesce small writes from the JSON encoder. Large records still pass
	// through downloadWriter in chunks so cancellation can interrupt a write.
	buffer := bufio.NewWriterSize(&downloadWriter{ctx: ctx, dst: w, timer: timer}, transferChunkSize)
	if _, err := archive.WriteTo(buffer); err != nil {
		return err
	}
	if err := buffer.Flush(); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

const (
	transferChunkSize    = 32 << 10
	transferWriteTimeout = 2 * time.Minute
)

type downloadWriter struct {
	ctx   context.Context
	dst   io.Writer
	timer *time.Timer
}

func (w *downloadWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		if err := w.ctx.Err(); err != nil {
			return written, err
		}
		chunk := data[:min(len(data), transferChunkSize)]
		n, err := w.dst.Write(chunk)
		written += n
		if err != nil {
			return written, err
		}
		if n != len(chunk) {
			return written, io.ErrShortWrite
		}
		data = data[n:]
		w.timer.Reset(transferWriteTimeout)
	}
	return written, nil
}

// Import validates by default. Publication requires the explicit dry_run=false
// query argument and repeats all authorization and archive checks.
func (s *TransferServer) Import(w http.ResponseWriter, r *http.Request) {
	ctx, ok := s.begin(w, r, true)
	if !ok {
		return
	}
	options := transfer.ImportOptions{DryRun: true, NamePrefix: r.URL.Query().Get("name_prefix")}
	if raw := r.URL.Query().Get("dry_run"); raw != "" {
		if raw != "true" && raw != "false" {
			writeTransferError(w, http.StatusBadRequest, "dry_run must be true or false")
			return
		}
		options.DryRun, _ = strconv.ParseBool(raw)
	}
	if !utf8.ValidString(options.NamePrefix) || utf8.RuneCountInString(options.NamePrefix) > 63 {
		writeTransferError(w, http.StatusBadRequest, "Name prefix must contain at most 63 characters")
		return
	}
	summary, ok := s.importArchive(ctx, w, r, options)
	if !ok {
		return
	}
	summary.DryRun = options.DryRun
	if summary.Warnings == nil {
		summary.Warnings = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(summary); err != nil {
		glog.Warningf("Transfer response interrupted: %v", err)
	}
}

// Only hold the archive slot while reading and processing the archive.
// A slow client reading the summary can no longer block the next transfer.
func (s *TransferServer) importArchive(ctx context.Context, w http.ResponseWriter, r *http.Request, options transfer.ImportOptions) (transfer.Summary, bool) {
	if !s.acquire(w) {
		return transfer.Summary{}, false
	}
	defer func() { <-s.active }()
	const tooLargeMessage = "Archive exceeds 256 MiB. Export a smaller completed-history date range"
	if r.ContentLength > s.maxArchiveBytes {
		writeTransferError(w, http.StatusRequestEntityTooLarge, tooLargeMessage)
		return transfer.Summary{}, false
	}
	body := http.MaxBytesReader(w, r.Body, s.maxArchiveBytes)
	summary, err := s.readAndImport(ctx, r.URL.Query().Get("namespace"), body, options)
	if err != nil {
		var tooLarge *http.MaxBytesError
		var readErr *transfer.ArchiveReadError
		switch {
		case errors.As(err, &tooLarge):
			writeTransferError(w, http.StatusRequestEntityTooLarge, tooLargeMessage)
		case errors.As(err, &readErr):
			transferReadError(w, err, "Could not read the archive. Upload the complete file and retry")
		default:
			transferServiceError(w, err)
		}
		return transfer.Summary{}, false
	}
	return summary, true
}

func (s *TransferServer) readAndImport(ctx context.Context, namespace string, body io.Reader, options transfer.ImportOptions) (transfer.Summary, error) {
	if importer, ok := s.service.(streamingTransferImporter); ok {
		return importer.ImportTransferFrom(ctx, namespace, body, options)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return transfer.Summary{}, &transfer.ArchiveReadError{Err: err}
	}
	if len(data) == 0 {
		return transfer.Summary{}, util.NewInvalidInputError("Select a nonempty transfer archive")
	}
	return s.service.ImportTransfer(ctx, namespace, data, options)
}

func transferServiceError(w http.ResponseWriter, err error) {
	var userError *util.UserError
	if errors.As(err, &userError) {
		code := http.StatusInternalServerError
		switch userError.ExternalStatusCode() {
		case codes.InvalidArgument:
			code = http.StatusBadRequest
		case codes.AlreadyExists, codes.Aborted, codes.FailedPrecondition:
			code = http.StatusConflict
		case codes.Unauthenticated:
			code = http.StatusUnauthorized
		case codes.PermissionDenied:
			code = http.StatusForbidden
		case codes.NotFound:
			code = http.StatusNotFound
		case codes.ResourceExhausted:
			code = http.StatusRequestEntityTooLarge
		case codes.Unavailable:
			code = http.StatusServiceUnavailable
		}
		if code == http.StatusServiceUnavailable {
			writeTransferError(w, code, "Transfer service is temporarily unavailable. Retry the same archive")
			return
		}
		if code < 500 {
			writeTransferError(w, code, userError.ExternalMessage())
			return
		}
	}
	// SQL errors and runtime details can contain source metadata or credentials.
	glog.Errorf("Namespace transfer failed (error type %T)", err)
	writeTransferError(w, http.StatusInternalServerError, "Transfer did not complete. Retry the same archive; contact your administrator if the problem persists")
}

func writeTransferError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
