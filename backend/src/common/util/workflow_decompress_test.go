// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/file"
	"github.com/argoproj/argo-workflows/v4/workflow/packer"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func compressedRetryWorkflow(encoded string) *Workflow {
	return NewWorkflow(&workflowapi.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "run", Labels: map[string]string{}},
		Spec:       workflowapi.WorkflowSpec{PodMetadata: &workflowapi.Metadata{Labels: map[string]string{V2ComponentKey: "true"}}},
		Status:     workflowapi.WorkflowStatus{Phase: workflowapi.WorkflowFailed, CompressedNodes: encoded},
	})
}

func TestWorkflowDecompressAtomic(t *testing.T) {
	t.Setenv(file.CompressionAlgorithmEnvVarKey, file.GZipAlgorithm)
	encode := func(s string) string { return file.CompressEncodeString(ArgoContext(), s) }
	raw, err := base64.StdEncoding.DecodeString(encode(`{"first":{"id":"first"}}`))
	require.NoError(t, err)
	raw[len(raw)-8] ^= 1 // Corrupt the checksum after the JSON payload.
	for name, encoded := range map[string]string{
		"invalid second node": encode(`{"first":{"id":"first"},"second":{"id":[]}}`),
		"truncated object":    encode(`{"first":{"id":"first"}`),
		"trailing value":      encode(`{"first":{"id":"first"}} {}`),
		"wrong shape":         encode(`[]`),
		"truncated header":    base64.StdEncoding.EncodeToString(raw[:2]),
		"checksum":            base64.StdEncoding.EncodeToString(raw),
		"invalid base64":      "invalid-base64",
	} {
		t.Run(name, func(t *testing.T) {
			w := compressedRetryWorkflow(encoded)
			require.Error(t, w.Decompress())
			require.Nil(t, w.Status.Nodes, "a failed decode must not install a partial graph")
			require.Equal(t, encoded, w.Status.CompressedNodes)
		})
	}
}

func TestWorkflowDecompressMatchesArgo(t *testing.T) {
	// Check typed fields, duplicate keys, and the graph that retry actually submits.
	const graph = `{
		"root":{"id":"root","name":"run","type":"DAG","phase":"Failed","children":["ok","again"],"outboundNodes":["again","ok"]},
		"ok":{"id":"ok","name":"run.previous","type":"Pod","phase":"Failed","message":"old value"},
		"ok":{"ID":"ok","name":"run.ok","type":"Pod","phase":"Succeeded","finishedAt":"2026-12-01T12:00:00Z",
		      "outputs":{"parameters":[{"name":"value","value":"42"},{"name":"flag","value":true}]}},
		"again":{"id":"again","name":"run.again","type":"Pod","phase":"Failed","templateName":"main"},
		"exit":{"id":"exit","name":"run.onExit","type":"Pod","phase":"Succeeded"}
	} `
	large := strings.Replace(graph, "42", strings.Repeat("parameter value ", 16384), 1)
	for _, codec := range []string{file.GZipAlgorithm, file.ZStdAlgorithm, file.BrotliAlgorithm} {
		t.Run(codec, func(t *testing.T) {
			t.Setenv(file.CompressionAlgorithmEnvVarKey, codec)
			raw, err := base64.StdEncoding.DecodeString(file.CompressEncodeString(ArgoContext(), graph))
			require.NoError(t, err)
			truncated := base64.StdEncoding.EncodeToString(raw[:len(raw)-1])
			broken := compressedRetryWorkflow(truncated)
			require.Error(t, broken.Decompress())
			require.Nil(t, broken.Status.Nodes)
			require.Equal(t, truncated, broken.Status.CompressedNodes)

			for _, data := range []string{graph, large, "{}", "null"} {
				encoded := file.CompressEncodeString(ArgoContext(), data)
				want, got := compressedRetryWorkflow(encoded), compressedRetryWorkflow(encoded)
				require.NoError(t, packer.DecompressWorkflow(ArgoContext(), want.Workflow))
				require.NoError(t, got.Decompress())
				require.Equal(t, want.Status, got.Status)
				wantRetry, wantPods, err := want.GenerateRetryExecution()
				require.NoError(t, err)
				retry, pods, err := got.GenerateRetryExecution()
				require.NoError(t, err)
				require.Equal(t, wantRetry, retry)
				require.ElementsMatch(t, wantPods, pods)
			}
		})
	}
	w := compressedRetryWorkflow("ignored")
	w.Status.Nodes = workflowapi.Nodes{"inline": {ID: "inline"}}
	before := w.Workflow.DeepCopy()
	require.NoError(t, w.Decompress())
	require.Equal(t, before, w.Workflow)
}

func TestWorkflowDecompressIndependentZstdStreams(t *testing.T) {
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	defer encoder.Close()
	for i := range 8 {
		id := fmt.Sprintf("run-%d", i)
		data := fmt.Sprintf(`{%q:{"id":%q}}`, id, id)
		encoded := base64.StdEncoding.EncodeToString(encoder.EncodeAll([]byte(data), nil))
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			for range 4 {
				w := compressedRetryWorkflow(encoded)
				require.NoError(t, w.Decompress())
				require.Equal(t, workflowapi.Nodes{id: {ID: id}}, w.Status.Nodes)
			}
		})
	}
}

type cancelOnNodeRead struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancelOnNodeRead) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

func TestDecodeWorkflowNodes(t *testing.T) {
	t.Run("stop at invalid node", func(t *testing.T) {
		tail := strings.NewReader(`"next":{"id":"next"}}`)
		remaining := tail.Len()
		_, err := decodeWorkflowNodes(t.Context(), io.MultiReader(strings.NewReader(`{"first":{"id":[]},`), tail))
		require.Error(t, err)
		require.Equal(t, remaining, tail.Len(), "must not buffer the rest of the graph")
	})

	t.Run("canceled during node", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tail := strings.NewReader(`"}}`)
		remaining := tail.Len()
		r := io.MultiReader(strings.NewReader(`{"first":{"id":"`),
			cancelOnNodeRead{Reader: strings.NewReader("first"), cancel: cancel}, tail)
		nodes, err := decodeWorkflowNodes(ctx, r)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, nodes)
		require.Equal(t, remaining, tail.Len())
	})

	t.Run("read error alongside final bytes", func(t *testing.T) {
		r := iotest.DataErrReader(iotest.TimeoutReader(strings.NewReader(`{"first":{"id":"first"}}`)))
		nodes, err := decodeWorkflowNodes(t.Context(), r)
		require.ErrorIs(t, err, iotest.ErrTimeout)
		require.Nil(t, nodes)
	})
}

func TestDecompressExecution(t *testing.T) {
	t.Setenv(file.CompressionAlgorithmEnvVarKey, file.GZipAlgorithm)
	encoded := file.CompressEncodeString(ArgoContext(), `{"first":{"id":"first"}}`)
	w := compressedRetryWorkflow(encoded)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, DecompressExecution(ctx, w), context.Canceled)
	require.Equal(t, encoded, w.Status.CompressedNodes)
	require.Nil(t, w.Status.Nodes)

	// Engines implementing only the original ExecutionSpec contract still work.
	legacy := struct{ ExecutionSpec }{w}
	require.ErrorIs(t, DecompressExecution(ctx, legacy), context.Canceled)
	require.NoError(t, DecompressExecution(t.Context(), legacy))
	require.Equal(t, "first", w.Status.Nodes["first"].ID)
	require.Empty(t, w.Status.CompressedNodes)
}

func BenchmarkRetryCompressedNodes(b *testing.B) {
	for _, codec := range []string{file.GZipAlgorithm, file.ZStdAlgorithm, file.BrotliAlgorithm} {
		b.Run(codec, func(b *testing.B) {
			b.Setenv(file.CompressionAlgorithmEnvVarKey, codec)
			for _, size := range []int{64, 1024} {
				b.Run(fmt.Sprintf("nodes-%d", size), func(b *testing.B) {
					nodes := workflowapi.Nodes{}
					for i := range size {
						id := fmt.Sprintf("run-%d", i)
						phase := workflowapi.NodeSucceeded
						if i%2 != 0 {
							phase = workflowapi.NodeFailed
						}
						nodes[id] = workflowapi.NodeStatus{ID: id, Name: "run." + id, TemplateName: "executor", Type: workflowapi.NodeTypePod, Phase: phase,
							Message: strings.Repeat("step completed ", 128) + id}
					}
					data, err := json.Marshal(nodes)
					require.NoError(b, err)
					encoded := file.CompressEncodeString(ArgoContext(), string(data))
					b.SetBytes(int64(len(data)))
					b.ReportAllocs()
					for b.Loop() {
						w := compressedRetryWorkflow(encoded)
						if err := w.Decompress(); err != nil {
							b.Fatal(err)
						}
						retry, pods, err := w.GenerateRetryExecution()
						if err != nil || len(pods) != size/2 || len(retry.(*Workflow).Status.Nodes) != size/2 {
							b.Fatal("wrong retry result", err)
						}
					}
				})
			}
		})
	}
}
