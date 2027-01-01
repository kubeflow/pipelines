// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package history

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/kubeflow/pipelines/backend/src/apiserver/transfer"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

type transferRowLimit struct {
	remaining int
	name      string
}

type namespaceDecoder struct {
	*json.Decoder
	objects, runs, rows transferRowLimit
}

// DecodeNamespace reads a namespace archive one row at a time. Shared limits
// apply before allocating rows, including rows in subsequent history entries.
func DecodeNamespace(archive []byte) (*NamespaceBundle, error) {
	return DecodeNamespaceFrom(context.Background(), bytes.NewReader(archive))
}

type archiveReader struct {
	ctx    context.Context
	source io.LimitedReader
	err    error
}

func (r *archiveReader) Read(p []byte) (int, error) {
	if r.err == nil {
		r.err = r.ctx.Err()
	}
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.source.Read(p)
	r.err = err
	return n, err
}

// DecodeNamespaceFrom decodes the upload incrementally and requires a clean EOF
// before the caller can stage any resources.
func DecodeNamespaceFrom(ctx context.Context, src io.Reader) (*NamespaceBundle, error) {
	return decodeNamespace(ctx, src, transfer.MaxArchiveBytes)
}

func decodeNamespace(ctx context.Context, src io.Reader, maxBytes int64) (*NamespaceBundle, error) {
	const tooLarge = "Archive exceeds 256 MiB. Narrow the completion time window"
	// Preserve immediate rejection for callers that already have the bytes.
	if buf, ok := src.(*bytes.Reader); ok && int64(buf.Len()) > maxBytes {
		return nil, util.NewInvalidInputError(tooLarge)
	}
	input := &archiveReader{ctx: ctx, source: io.LimitedReader{R: src, N: maxBytes + 1}}
	b, err := decodeNamespaceJSON(input)
	// A Reader can return the last bytes and a transport error together.
	// Check the original error even when the JSON decoder accepted the bytes.
	switch {
	case input.source.N == 0:
		return nil, util.NewInvalidInputError(tooLarge)
	case input.err != nil && input.err != io.EOF:
		return nil, &transfer.ArchiveReadError{Err: input.err}
	case ctx.Err() != nil:
		return nil, &transfer.ArchiveReadError{Err: ctx.Err()}
	case input.source.N == maxBytes+1:
		return nil, util.NewInvalidInputError("Select a nonempty transfer archive")
	}
	return b, err
}

func decodeNamespaceJSON(archive io.Reader) (*NamespaceBundle, error) {
	d := &namespaceDecoder{
		Decoder: json.NewDecoder(archive),
		objects: transferRowLimit{MaxTransferObjects, "catalog and schedule objects"},
		runs:    transferRowLimit{MaxTransferRuns, "completed runs"},
		rows:    transferRowLimit{MaxTransferRows, "history rows"},
	}
	d.UseNumber()
	d.DisallowUnknownFields()
	b := &NamespaceBundle{}
	err := decodeTransferObject(d.Decoder, func(name string) error {
		switch strings.ToLower(name) {
		case "format":
			return d.Decode(&b.Format)
		case "source":
			return d.Decode(&b.Source)
		case "schema":
			return d.Decode(&b.Schema)
		case "namespace":
			return d.Decode(&b.Namespace)
		case "runtime_namespace":
			return d.Decode(&b.RuntimeNamespace)
		case "experiments":
			return decodeTransferRows(d, &d.objects, &b.Experiments)
		case "pipelines":
			return decodeTransferRows(d, &d.objects, &b.Pipelines)
		case "versions":
			return decodeTransferRows(d, &d.objects, &b.Versions)
		case "schedules":
			return decodeTransferRows(d, &d.objects, &b.Schedules)
		case "job_tags":
			return decodeTransferRows(d, nil, &b.JobTags)
		case "pipelinetags":
			return decodeTransferRows(d, nil, &b.PipelineTags)
		case "versiontags":
			return decodeTransferRows(d, nil, &b.VersionTags)
		case "runtags":
			return decodeTransferRows(d, nil, &b.RunTags)
		case "entries":
			d.rows.remaining = MaxTransferRows
			return decodeTransferRows(d, &d.runs, &b.Entries)
		default:
			return errors.New("unknown namespace archive field")
		}
	})
	if err != nil {
		var limit *util.UserError
		if errors.As(err, &limit) {
			return nil, limit
		}
		return nil, util.NewInvalidInputErrorWithDetails(err, "Invalid transfer archive")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, util.NewInvalidInputError("Archive must contain exactly one JSON object")
	}
	return b, nil
}

func decodeTransferObject(d *json.Decoder, field func(string) error) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return errors.New("expected an archive object")
	}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("expected an archive field name")
		}
		if err := field(key); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func decodeTransferRows[T any](d *namespaceDecoder, limit *transferRowLimit, out *[]T) error {
	// Tags have no separate row limit. For counted collections a repeated
	// field replaces the previous slice, so only charge the resulting rows.
	if limit != nil {
		limit.remaining += len(*out)
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	if token == nil {
		*out = nil
		return nil
	}
	if token != json.Delim('[') {
		return errors.New("expected an archive array")
	}
	var empty T
	rows := []T{}
	for d.More() {
		if limit != nil {
			if limit.remaining == 0 {
				return util.NewInvalidInputError("Archive exceeds the limit for %s. Reduce the archive size", limit.name)
			}
			limit.remaining--
		}
		rows = append(rows, empty)
		if err := d.decodeRow(&rows[len(rows)-1]); err != nil {
			return err
		}
	}
	*out = rows
	_, err = d.Token()
	return err
}

// Decode model rows normally, including JSON numbers and unknown-field checks.
// Only the entry's four history collections share the history row count.
func (d *namespaceDecoder) decodeRow(dst any) error {
	entry, ok := dst.(*Entry)
	if !ok {
		return d.Decode(dst)
	}
	return decodeTransferObject(d.Decoder, func(name string) error {
		switch strings.ToLower(name) {
		case "run":
			return d.Decode(&entry.Run)
		case "tasks":
			return decodeTransferRows(d, &d.rows, &entry.Tasks)
		case "artifacts":
			return decodeTransferRows(d, &d.rows, &entry.Artifacts)
		case "links":
			return decodeTransferRows(d, &d.rows, &entry.Links)
		case "metrics":
			return decodeTransferRows(d, &d.rows, &entry.Metrics)
		default:
			return errors.New("unknown history entry field")
		}
	})
}
