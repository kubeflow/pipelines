// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"sync"

	"github.com/andybalholm/brotli"
	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/klauspost/compress/zstd"
)

// Decompress expands stored workflow nodes when inline nodes are absent.
func (w *Workflow) Decompress() error {
	return w.DecompressWithContext(context.Background())
}

// DecompressWithContext preserves Argo's preference for inline nodes. Install
// the decoded graph only after the entire stream, including its checksum, is valid.
func (w *Workflow) DecompressWithContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(w.Status.Nodes) != 0 || w.Status.CompressedNodes == "" {
		return nil
	}

	compressed, err := base64.StdEncoding.DecodeString(w.Status.CompressedNodes)
	if err != nil {
		return err
	}
	nodes, err := decodeCompressedWorkflowNodes(ctx, compressed)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.Status.Nodes = nodes
	w.Status.CompressedNodes = ""
	return nil
}

// Match Argo's util/file.DecompressContent format detection, but stream the
// expanded bytes instead of building a byte slice and string for the full graph.
func decodeCompressedWorkflowNodes(ctx context.Context, compressed []byte) (workflowapi.Nodes, error) {
	input := bytes.NewReader(compressed)
	switch {
	case bytes.HasPrefix(compressed, []byte{0x1f, 0x8b}):
		reader, err := gzip.NewReader(input)
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return decodeWorkflowNodes(ctx, reader)
	case bytes.HasPrefix(compressed, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		return decodeZstdWorkflowNodes(ctx, input)
	default:
		// Brotli has no magic bytes.
		return decodeWorkflowNodes(ctx, brotli.NewReader(input))
	}
}

var workflowZstdDecoders sync.Pool

func decodeZstdWorkflowNodes(ctx context.Context, input io.Reader) (workflowapi.Nodes, error) {
	decoder, ok := workflowZstdDecoders.Get().(*zstd.Decoder)
	if !ok {
		// Decode on demand so abandoning a retry also stops decompression.
		var err error
		decoder, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}
	}
	if err := decoder.Reset(input); err != nil {
		decoder.Close()
		return nil, err
	}
	nodes, err := decodeWorkflowNodes(ctx, decoder)
	// Reuse the block buffers only after a complete stream. Detach the
	// workflow input before returning the decoder to the pool.
	if err == nil && decoder.Reset(nil) == nil {
		workflowZstdDecoders.Put(decoder)
	} else {
		decoder.Close()
	}
	return nodes, err
}

// A decoder can consume the last bytes of a JSON value without reporting a
// simultaneous read error. Preserve that error for the final EOF check.
type workflowNodeReader struct {
	ctx context.Context
	src io.Reader
	err error
}

func (r *workflowNodeReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.src.Read(p)
	r.err = err
	return n, err
}

func decodeWorkflowNodes(ctx context.Context, r io.Reader) (workflowapi.Nodes, error) {
	// Keep Argo's encoding/json field matching, duplicate keys and null
	// handling. Disable the legacy full-document validation pass so the
	// decoder populates a private map as it reads and stops on the first error.
	var nodes workflowapi.Nodes
	reader := &workflowNodeReader{ctx: ctx, src: r}
	if err := jsonv2.UnmarshalRead(reader, &nodes, json.DefaultOptionsV1(), json.ReportErrorsWithLegacySemantics(false)); err != nil {
		return nil, err
	}
	return nodes, nil
}
