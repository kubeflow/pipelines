// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build unix

package staging

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fifo leaves a named pipe at name, as a workload can, and at the end of the
// test lets go whoever still waits to read it.
func fifo(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
	require.NoError(t, syscall.Mkfifo(name, 0o644))
	t.Cleanup(func() {
		if writer, err := os.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			writer.Close()
		}
	})
}

// collectSoon collects the attempt's outputs and fails the test if that does
// not end.
func collectSoon(t *testing.T, f *fixture) runtime.TaskExecutionResult {
	t.Helper()
	collected := make(chan runtime.TaskExecutionResult, 1)
	go func() {
		result, err := f.area.Collect(context.Background(), identity, nil)
		assert.NoError(t, err)
		collected <- result
	}()
	select {
	case result := <-collected:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("collecting the outputs waits for somebody to write to the named pipe")
		return runtime.TaskExecutionResult{}
	}
}

// A workload can leave a named pipe where an output is expected and end
// successfully. Opening one to read waits for a writer that never comes, so
// an output that is not a regular file is the component's failure, and
// nothing is read from it.
func TestCollect_DoesNotWaitForAnOutputThatIsANamedPipe(t *testing.T) {
	for _, inPlace := range []bool{false, true} {
		prepare := func(t *testing.T) (*fixture, string) {
			f := newFixture(t, inPlace)
			_, err := f.area.Prepare(context.Background(), f.request)
			require.NoError(t, err)
			model := f.area.HostPath(identity, filepath.ToSlash(filepath.Join(f.artifactRoot, "run", "train", "model")))
			return f, model
		}
		rows := func(f *fixture) string { return f.area.HostPath(identity, "/tmp/kfp/outputs/rows") }

		t.Run(mode(inPlace)+"an output parameter", func(t *testing.T) {
			f, model := prepare(t)
			fifo(t, rows(f))
			require.NoError(t, os.WriteFile(model, []byte("weights"), 0o644))

			result := collectSoon(t, f)
			require.NotNil(t, result.Failure)
			assert.Equal(t, runtime.InvalidDeclaredOutput, result.Failure.Condition)
			assert.Contains(t, result.Failure.Message, "not a regular file")
		})

		t.Run(mode(inPlace)+"the executor output file", func(t *testing.T) {
			f, model := prepare(t)
			fifo(t, f.area.HostPath(identity, "/tmp/kfp_outputs/output_metadata.json"))
			require.NoError(t, os.WriteFile(rows(f), []byte("3"), 0o644))
			require.NoError(t, os.WriteFile(model, []byte("weights"), 0o644))

			result := collectSoon(t, f)
			require.NotNil(t, result.Failure)
			assert.Equal(t, runtime.InvalidDeclaredOutput, result.Failure.Condition)
			assert.Contains(t, result.Failure.Message, "not a regular file")
		})

		t.Run(mode(inPlace)+"an output artifact", func(t *testing.T) {
			f, model := prepare(t)
			require.NoError(t, os.WriteFile(rows(f), []byte("3"), 0o644))
			fifo(t, model)

			result := collectSoon(t, f)
			require.NotNil(t, result.Failure)
			assert.Equal(t, runtime.InvalidDeclaredOutput, result.Failure.Condition)
			assert.Contains(t, result.Failure.Message, "not a regular file")
		})

		t.Run(mode(inPlace)+"a file of an output artifact", func(t *testing.T) {
			f, model := prepare(t)
			require.NoError(t, os.WriteFile(rows(f), []byte("3"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(model, "checkpoints"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(model, "weights"), []byte("weights"), 0o644))
			fifo(t, filepath.Join(model, "checkpoints", "latest"))

			result := collectSoon(t, f)
			require.NotNil(t, result.Failure)
			assert.Equal(t, runtime.InvalidDeclaredOutput, result.Failure.Condition)
			assert.Contains(t, result.Failure.Message, "not a regular file")
			assert.NoDirExists(t, filepath.Join(f.artifactRoot, "run", "train"), "part of the artifact was published")
		})
	}
}
