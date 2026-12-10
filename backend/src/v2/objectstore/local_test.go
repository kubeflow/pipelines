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

package objectstore

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// enableLocalRoot permits file roots in a new directory for one test.
func enableLocalRoot(t *testing.T) string {
	t.Helper()
	root, err := SetLocalRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := SetLocalRoot("")
		require.NoError(t, err)
	})
	return root
}

func TestParseBucketPathToConfig_RejectsFileRootByDefault(t *testing.T) {
	_, err := ParseBucketPathToConfig("file:///tmp/artifacts")
	require.ErrorContains(t, err, "is not supported by this deployment")

	_, err = ParseProviderFromPath("file:///tmp/artifacts")
	require.Error(t, err)
}

func TestParseBucketPathToConfig_FileRoot(t *testing.T) {
	root := enableLocalRoot(t)
	rootURI := "file://" + filepath.ToSlash(root)

	for _, uri := range []string{rootURI, rootURI + "/", rootURI + "/pipeline/run", rootURI + "/with space/run/"} {
		t.Run(uri, func(t *testing.T) {
			config, err := ParseBucketPathToConfig(uri)
			require.NoError(t, err)
			assert.Equal(t, "file:///", config.Scheme)
			directory, err := config.localDirectory()
			require.NoError(t, err)
			assert.Equal(t, filepath.Clean(filepath.FromSlash(uri[len("file://"):])), directory)

			provider, err := ParseProviderFromPath(uri)
			require.NoError(t, err)
			assert.Equal(t, "file", provider)
		})
	}

	rootConfig, err := ParseBucketPathToConfig(rootURI)
	require.NoError(t, err)
	nested, err := ParseBucketPathToConfig(rootURI + "/pipeline/run")
	require.NoError(t, err)
	assert.True(t, IsWithinBucketRoot(rootConfig, nested))
	assert.Equal(t, rootURI+"/pipeline/run", nested.PrefixedBucket())
}

func TestParseBucketPathToConfig_RejectsUnsafeFileRoots(t *testing.T) {
	root := enableLocalRoot(t)
	rootURI := "file://" + filepath.ToSlash(root)

	for name, test := range map[string]struct {
		uri  string
		want string
	}{
		"outside the root":         {"file:///etc/kfp", "is outside the local artifact root"},
		"the root's parent":        {"file://" + filepath.ToSlash(filepath.Dir(root)), "is outside the local artifact root"},
		"sibling with same prefix": {rootURI + "-other/run", "is outside the local artifact root"},
		"parent segment":           {rootURI + "/run/../../escape", "parent-directory segment"},
		"leading parent segment":   {"file:///../etc", "parent-directory segment"},
		"query parameters":         {rootURI + "/run?create_dir=true", "query parameters"},
		"escaped characters":       {rootURI + "/run%2F..%2F..", "are not supported"},
		"fragment":                 {rootURI + "/run#fragment", "are not supported"},
		"host instead of path":     {"file://localhost" + filepath.ToSlash(root), "unsupported Cloud bucket"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseBucketPathToConfig(test.uri)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestSetLocalRoot_RejectsUnusableDirectories(t *testing.T) {
	t.Cleanup(func() {
		_, err := SetLocalRoot("")
		require.NoError(t, err)
	})
	for _, directory := range []string{"relative/artifacts", "/data/50%/artifacts", "/data/#1/artifacts", "/data/what?/artifacts"} {
		_, err := SetLocalRoot(directory)
		require.Error(t, err, directory)
	}
	// A rejected directory leaves file roots disabled.
	_, err := ParseBucketPathToConfig("file:///data/artifacts")
	require.ErrorContains(t, err, "is not supported by this deployment")
}

// CheckRoot tells apart a root that can never be written to from one that
// may only be out of reach for now.
func TestCheckRoot_ReportsWhatCanNeverBeWrittenTo(t *testing.T) {
	root := enableLocalRoot(t)
	inside := "file://" + filepath.ToSlash(root)
	require.NoError(t, CheckRoot(inside))
	require.NoError(t, CheckRoot(inside+"/v2/artifacts/pipeline/run"))
	// Nothing is opened: a bucket that does not exist is not asked for.
	require.NoError(t, CheckRoot("s3://no-such-bucket/prefix"))
	require.NoError(t, CheckRoot("gs://no-such-bucket"))

	require.ErrorContains(t, CheckRoot("file://"+filepath.ToSlash(t.TempDir())), "is outside the local artifact root")
	require.ErrorContains(t, CheckRoot(inside+"/../elsewhere"), "parent-directory segment")
	require.ErrorContains(t, CheckRoot(inside+"?versioning=on"), "query parameters")
	require.Error(t, CheckRoot("relative/directory"))
	require.Error(t, CheckRoot(""))

	// Without a local root, no file root is served.
	_, err := SetLocalRoot("")
	require.NoError(t, err)
	require.ErrorContains(t, CheckRoot(inside), "is not supported by this deployment")
}

func TestOpenBucket_RejectsFileConfigOutsideLocalRoot(t *testing.T) {
	enableLocalRoot(t)
	outside := t.TempDir()

	_, err := OpenBucket(context.Background(), nil, "", &Config{Scheme: "file:///", BucketName: outside[1:]}, nil)
	require.ErrorContains(t, err, "is outside the local artifact root")
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// TestLocalBucket_ArtifactsAndLogsSurviveReopen covers the KEP-15214 local blob
// storage acceptance: blobs written before a restart are readable after it
// without an external object store.
func TestLocalBucket_ArtifactsAndLogsSurviveReopen(t *testing.T) {
	ctx := context.Background()
	root := enableLocalRoot(t)
	runRoot := "file://" + filepath.ToSlash(root) + "/v2/artifacts/pipeline/run-1"

	source := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(source, "model", "weights"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(source, "model", "config.json"), []byte(`{"layers":2}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(source, "model", "weights", "part-0"), []byte("weights"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(source, "main.log"), []byte("step 1\nstep 2\n"), 0o644))

	config, err := ParseBucketPathToConfig(runRoot)
	require.NoError(t, err)
	bucket, err := OpenBucket(ctx, nil, "", config, &SessionInfo{Provider: "file"})
	require.NoError(t, err)
	require.NoError(t, UploadBlob(ctx, bucket, filepath.Join(source, "model"), "train/model"))
	require.NoError(t, UploadBlob(ctx, bucket, filepath.Join(source, "main.log"), "train/logs/main.log"))
	require.NoError(t, bucket.Close())

	// The stored layout is exactly what was uploaded: no attribute sidecars
	// or stranded temporary files.
	var stored []string
	require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(root, path)
		stored = append(stored, filepath.ToSlash(relative))
		return err
	}))
	assert.ElementsMatch(t, []string{
		"v2/artifacts/pipeline/run-1/train/model/config.json",
		"v2/artifacts/pipeline/run-1/train/model/weights/part-0",
		"v2/artifacts/pipeline/run-1/train/logs/main.log",
	}, stored)

	reopenedConfig, err := ParseBucketPathToConfig(runRoot)
	require.NoError(t, err)
	reopened, err := OpenBucket(ctx, nil, "", reopenedConfig, &SessionInfo{Provider: "file"})
	require.NoError(t, err)
	defer reopened.Close()

	destination := t.TempDir()
	require.NoError(t, DownloadBlob(ctx, reopened, filepath.Join(destination, "model"), "train/model"))
	require.NoError(t, DownloadBlob(ctx, reopened, filepath.Join(destination, "main.log"), "train/logs/main.log"))
	for path, want := range map[string]string{
		"model/config.json":    `{"layers":2}`,
		"model/weights/part-0": "weights",
		"main.log":             "step 1\nstep 2\n",
	} {
		got, err := os.ReadFile(filepath.Join(destination, filepath.FromSlash(path)))
		require.NoError(t, err)
		assert.Equal(t, want, string(got), path)
	}
}
