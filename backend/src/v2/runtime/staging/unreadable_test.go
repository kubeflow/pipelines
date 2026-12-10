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

package staging

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A container may run as a user this process is not, typically root on a
// Linux host, and what it writes may be readable by that user alone. The task
// succeeded all the same: its outputs are then read through its container.
func TestCollect_ReadsWhatOnlyTheWorkloadsUserCanRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file; run as another user")
	}
	ctx := context.Background()
	const outputFile, rowsFile = "/tmp/kfp_outputs/output_metadata.json", "/tmp/kfp/outputs/rows"

	// written is what the container wrote: content by the path it has in the
	// container, with MODEL for the path of the model artifact. The host sees
	// each of the three outputs and can read none of them, unless readable
	// names it.
	prepared := func(t *testing.T, written map[string]string, readable ...string) (*fixture, string) {
		f := newFixture(t, false)
		_, err := f.area.Prepare(ctx, f.request)
		require.NoError(t, err)
		modelPath := filepath.ToSlash(filepath.Join(f.artifactRoot, "run", "train", "model"))
		for name, content := range written {
			delete(written, name)
			name = strings.Replace(name, "MODEL", modelPath, 1)
			written[name] = content
			staged := f.area.HostPath(identity, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(staged), 0o755))
			require.NoError(t, os.WriteFile(staged, []byte(content), 0o600))
		}
		var locked []string
		for _, name := range []string{outputFile, rowsFile, modelPath} {
			staged := f.area.HostPath(identity, name)
			if _, err := os.Lstat(staged); err != nil || len(readable) > 0 && readable[0] == name {
				continue
			}
			require.NoError(t, os.Chmod(staged, 0))
			locked = append(locked, staged)
		}
		t.Cleanup(func() {
			// So that the test's directory can be removed.
			for _, name := range locked {
				_ = os.Chmod(name, 0o700)
			}
		})
		return f, modelPath
	}
	// container copies out of the container as the Docker CLI does: owned by
	// whoever asks, with the mode the file has in the container.
	container := func(written map[string]string, asked *[]string) Fetch {
		return func(_ context.Context, workloadPath, destination string) error {
			*asked = append(*asked, workloadPath)
			if content, isFile := written[workloadPath]; isFile {
				return os.WriteFile(destination, []byte(content), 0o600)
			}
			found := false
			for name, content := range written {
				relative, inside := strings.CutPrefix(name, workloadPath+"/")
				if !inside {
					continue
				}
				found = true
				if err := os.MkdirAll(filepath.Dir(filepath.Join(destination, relative)), 0o700); err != nil {
					return err
				}
				mode := os.FileMode(0o600)
				if strings.HasSuffix(name, "sealed") {
					// Not even its owner may read it, in the container.
					mode = 0
				}
				if err := os.WriteFile(filepath.Join(destination, relative), []byte(content), mode); err != nil {
					return err
				}
			}
			if !found {
				return os.ErrNotExist
			}
			return nil
		}
	}

	t.Run("an output parameter, the executor output file and an artifact directory", func(t *testing.T) {
		written := map[string]string{
			rowsFile:               "3",
			outputFile:             `{"artifacts":{"model":{"artifacts":[{"metadata":{"framework":"none"}}]}}}`,
			"MODEL/weights":        "weights",
			"MODEL/nested/more":    "more",
			"MODEL/nested/sealed":  "sealed",
			"/tmp/kfp/outputs/log": "not an output",
		}
		f, modelPath := prepared(t, written)

		var asked []string
		for range 2 {
			// Twice: collection can be repeated after a restart.
			result, err := f.area.Collect(ctx, identity, container(written, &asked))
			require.NoError(t, err)
			require.Nil(t, result.Failure, "%+v", result.Failure)
			assert.Equal(t, float64(3), result.OutputParameters["rows"].GetNumberValue())
			model := result.OutputArtifacts["model"].GetArtifacts()[0]
			assert.Equal(t, "none", model.GetMetadata().GetFields()["framework"].GetStringValue())
		}
		assert.ElementsMatch(t, []string{outputFile, rowsFile, modelPath, outputFile, rowsFile, modelPath}, asked, "only what could not be read is asked of the container")
		for name, content := range map[string]string{"weights": "weights", "nested/more": "more", "nested/sealed": "sealed"} {
			published, err := os.ReadFile(filepath.Join(f.artifactRoot, "run", "train", "model", filepath.FromSlash(name)))
			require.NoError(t, err)
			assert.Equal(t, content, string(published))
		}
	})

	t.Run("an artifact that is one file", func(t *testing.T) {
		written := map[string]string{rowsFile: "3", "MODEL": "weights"}
		f, modelPath := prepared(t, written, rowsFile)

		var asked []string
		result, err := f.area.Collect(ctx, identity, container(written, &asked))
		require.NoError(t, err)
		require.Nil(t, result.Failure, "%+v", result.Failure)
		assert.Equal(t, []string{modelPath}, asked, "what this process can read it reads itself")
		assert.Equal(t, "weights", f.publishedModel(t))
	})

	t.Run("what the container cannot hand over fails the task with both reasons", func(t *testing.T) {
		written := map[string]string{rowsFile: "3", "MODEL": "weights"}
		f, _ := prepared(t, written, rowsFile)

		result, err := f.area.Collect(ctx, identity, func(context.Context, string, string) error {
			return errors.New("the daemon is not reachable")
		})
		require.NoError(t, err)
		require.NotNil(t, result.Failure)
		// The computation succeeded: no retry policy repeats it for this.
		assert.Equal(t, runtime.FatalInfrastructureFailure, result.Failure.Condition)
		assert.Contains(t, result.Failure.Message, `output artifact "model"`)
		assert.Contains(t, result.Failure.Message, "permission denied")
		assert.Contains(t, result.Failure.Message, "the daemon is not reachable")
		assert.NoFileExists(t, filepath.Join(f.artifactRoot, "run", "train", "model"))
	})

	// A link the container left is still not followed on the host, whichever
	// way its content was read.
	t.Run("a link out of the attempt in what was copied out", func(t *testing.T) {
		secret := filepath.Join(t.TempDir(), "host-secret")
		require.NoError(t, os.WriteFile(secret, []byte("secret"), 0o600))
		written := map[string]string{rowsFile: "3", "MODEL/weights": "weights"}
		f, _ := prepared(t, written, rowsFile)

		var asked []string
		copied := container(written, &asked)
		result, err := f.area.Collect(ctx, identity, func(ctx context.Context, workloadPath, destination string) error {
			if err := copied(ctx, workloadPath, destination); err != nil {
				return err
			}
			return os.Symlink(secret, filepath.Join(destination, "link"))
		})
		require.NoError(t, err)
		require.NotNil(t, result.Failure, "a link to a host file was followed")
		assert.Contains(t, result.Failure.Message, "outside what the task may write")
		assert.NoDirExists(t, filepath.Join(f.artifactRoot, "run", "train", "model"), "nothing of the host may be published")
	})

	// A host process ran as this user: there is no container to ask, and
	// nothing changes for it.
	t.Run("without a container the failure is reported as before", func(t *testing.T) {
		written := map[string]string{rowsFile: "3", "MODEL": "weights"}
		f, _ := prepared(t, written, rowsFile)
		result, err := f.area.Collect(ctx, identity, nil)
		require.NoError(t, err)
		require.NotNil(t, result.Failure)
		assert.Contains(t, result.Failure.Message, `failed to publish output artifact "model"`)
	})
}
