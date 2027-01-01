// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"

	"github.com/kubeflow/pipelines/backend/src/apiserver/transfer"
)

// namespaceArchive retains the validated, sorted snapshot, never an open
// transaction. Its size is measured before the first HTTP response byte.
type namespaceArchive struct {
	ctx    context.Context
	bundle *NamespaceBundle
	size   int64
}

// PrepareNamespaceArchive measures the v1 encoding without retaining a second
// copy of the archive. The caller must not mutate the snapshot after this call.
func PrepareNamespaceArchive(ctx context.Context, b *NamespaceBundle) (transfer.Archive, error) {
	a := &namespaceArchive{ctx: ctx, bundle: b}
	size, err := a.WriteTo(io.Discard)
	if err != nil {
		return nil, err
	}
	a.size = size
	return a, nil
}

func (a *namespaceArchive) Size() int64 { return a.size }

// WriteTo mirrors the field order and nil slices of json.Marshal. Encode
// individual model rows so encoding/json needs scratch space for only one row,
// even for a single run with a large history.
func (a *namespaceArchive) WriteTo(w io.Writer) (int64, error) {
	e := newNamespaceEncoder(a.ctx, w)
	b := a.bundle
	e.text(`{"Format":`)
	e.value(b.Format)
	e.text(`,"Source":`)
	e.value(b.Source)
	e.text(`,"Schema":`)
	e.value(b.Schema)
	e.text(`,"Experiments":`)
	encodeTransferRows(e, b.Experiments)
	e.text(`,"Pipelines":`)
	encodeTransferRows(e, b.Pipelines)
	e.text(`,"Versions":`)
	encodeTransferRows(e, b.Versions)
	e.text(`,"PipelineTags":`)
	encodeTransferRows(e, b.PipelineTags)
	e.text(`,"VersionTags":`)
	encodeTransferRows(e, b.VersionTags)
	e.text(`,"RunTags":`)
	encodeTransferRows(e, b.RunTags)
	e.text(`,"Entries":`)
	encodeTransferRows(e, b.Entries)
	e.text(`,"namespace":`)
	e.value(b.Namespace)
	e.text(`,"runtime_namespace":`)
	e.value(b.RuntimeNamespace)
	e.text(`,"schedules":`)
	encodeTransferRows(e, b.Schedules)
	e.text(`,"job_tags":`)
	encodeTransferRows(e, b.JobTags)
	e.text("}")
	return e.written, e.err
}

type namespaceEncoder struct {
	ctx     context.Context
	writer  io.Writer
	json    *json.Encoder
	written int64
	err     error
}

func newNamespaceEncoder(ctx context.Context, w io.Writer) *namespaceEncoder {
	e := &namespaceEncoder{ctx: ctx, writer: w}
	e.json = json.NewEncoder(e)
	return e
}

// transferDigest preserves the receipt format, including the encoded prefix,
// without marshaling an entire run and its history into a temporary byte slice.
func transferDigest(ctx context.Context, prefix string, value any) (string, error) {
	hash := sha256.New()
	e := newNamespaceEncoder(ctx, hash)
	e.text("[")
	e.value(prefix)
	e.text(",")
	e.value(value)
	e.text("]")
	if e.err != nil {
		return "", e.err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Write strips the newline appended by json.Encoder.Encode. Newlines in JSON
// string values are escaped by the encoder.
func (e *namespaceEncoder) Write(p []byte) (int, error) {
	if err := e.ctx.Err(); err != nil {
		return 0, err
	}
	data := bytes.TrimSuffix(p, []byte("\n"))
	n, err := e.writer.Write(data)
	e.written += int64(n)
	if err != nil {
		return n, err
	}
	if n != len(data) {
		return n, io.ErrShortWrite
	}
	return len(p), nil
}

func (e *namespaceEncoder) text(s string) {
	if e.err != nil {
		return
	}
	if e.err = e.ctx.Err(); e.err != nil {
		return
	}
	n, err := io.WriteString(e.writer, s)
	e.written += int64(n)
	if err == nil && n != len(s) {
		err = io.ErrShortWrite
	}
	e.err = err
}

func (e *namespaceEncoder) value(v any) {
	if e.err != nil {
		return
	}
	if e.err = e.ctx.Err(); e.err != nil {
		return
	}
	entry, ok := v.(*Entry)
	if !ok {
		e.err = e.json.Encode(v)
		return
	}
	e.text(`{"Run":`)
	e.value(&entry.Run)
	e.text(`,"Tasks":`)
	encodeTransferRows(e, entry.Tasks)
	e.text(`,"Artifacts":`)
	encodeTransferRows(e, entry.Artifacts)
	e.text(`,"Links":`)
	encodeTransferRows(e, entry.Links)
	e.text(`,"Metrics":`)
	encodeTransferRows(e, entry.Metrics)
	e.text("}")
}

func encodeTransferRows[T any](e *namespaceEncoder, rows []T) {
	if rows == nil {
		e.text("null")
		return
	}
	e.text("[")
	for i := range rows {
		if e.err != nil {
			return
		}
		if i != 0 {
			e.text(",")
		}
		e.value(&rows[i])
	}
	e.text("]")
}
