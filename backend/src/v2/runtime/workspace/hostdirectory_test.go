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

package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newProvisioner(t *testing.T) (*HostDirectory, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "workspaces")
	provisioner, err := NewHostDirectory(root)
	require.NoError(t, err)
	return provisioner, root
}

func TestHostDirectory_Lifecycle(t *testing.T) {
	ctx := context.Background()
	provisioner, root := newProvisioner(t)
	assert.Equal(t, "host-directory", provisioner.Type())

	reference, err := provisioner.Provision(ctx, runtime.WorkspaceRequest{RunID: "run-1"})
	require.NoError(t, err)
	directory := filepath.Join(root, "run-1")
	assert.DirExists(t, directory)
	// Any user a container runs as can write to it; no other local user can
	// reach it.
	info, err := os.Stat(directory)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o777), info.Mode().Perm())
	info, err = os.Stat(root)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	// Provisioning again, as after a crash before the reference was
	// recorded, returns the same workspace with its contents.
	require.NoError(t, os.WriteFile(filepath.Join(directory, "kept"), []byte("data"), 0o644))
	again, err := provisioner.Provision(ctx, runtime.WorkspaceRequest{RunID: "run-1"})
	require.NoError(t, err)
	assert.Equal(t, reference, again)
	assert.FileExists(t, filepath.Join(directory, "kept"))

	// Every executor on this host reaches it as the same directory.
	for _, executor := range []string{"docker", "subprocess"} {
		attachment, err := provisioner.ResolveAttachment(ctx, reference, runtime.ExecutionTarget{Executor: executor})
		require.NoError(t, err)
		hostPath, err := HostPath(&attachment)
		require.NoError(t, err)
		assert.Equal(t, directory, hostPath)
	}

	// Another run has its own.
	other, err := provisioner.Provision(ctx, runtime.WorkspaceRequest{RunID: "run-2"})
	require.NoError(t, err)
	assert.NotEqual(t, reference, other)

	require.NoError(t, provisioner.Cleanup(ctx, reference))
	assert.NoDirExists(t, directory)
	assert.DirExists(t, filepath.Join(root, "run-2"))
	// Cleaning up what is already gone is not an error.
	require.NoError(t, provisioner.Cleanup(ctx, reference))
}

// On a Linux host a container leaves files in the workspace as its own user,
// usually root, which a worker that is not root cannot delete. A directory
// that may not be written to stands in for them here.
func TestHostDirectory_CleanupUsesTheEmptierForWhatItMayNotDelete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may delete anything, so nothing here can be undeletable")
	}
	ctx := context.Background()
	provisioner, root := newProvisioner(t)
	reference, err := provisioner.Provision(ctx, runtime.WorkspaceRequest{RunID: "run-1"})
	require.NoError(t, err)
	directory := filepath.Join(root, "run-1")
	locked := filepath.Join(directory, "data")
	require.NoError(t, os.Mkdir(locked, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "test_file.txt"), []byte("from a container"), 0o644))
	require.NoError(t, os.Chmod(locked, 0o555))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	// Without more rights the workspace stays, and the error says so.
	err = provisioner.Cleanup(ctx, reference)
	require.ErrorContains(t, err, "delete it manually")
	assert.FileExists(t, filepath.Join(locked, "test_file.txt"))

	// An emptier that fails leaves it too, and both reasons are reported.
	provisioner.UseEmptier(func(context.Context, string) error { return errors.New("no image is present") })
	err = provisioner.Cleanup(ctx, reference)
	require.ErrorContains(t, err, "no image is present")
	require.ErrorContains(t, err, "also with more rights")
	assert.DirExists(t, directory)

	var emptied []string
	provisioner.UseEmptier(func(_ context.Context, target string) error {
		emptied = append(emptied, target)
		// As root would.
		if err := os.Chmod(locked, 0o755); err != nil {
			return err
		}
		return os.RemoveAll(locked)
	})
	require.NoError(t, provisioner.Cleanup(ctx, reference))
	assert.Equal(t, []string{directory}, emptied)
	assert.NoDirExists(t, directory)

	// A workspace this process can delete does not involve the emptier.
	reference, err = provisioner.Provision(ctx, runtime.WorkspaceRequest{RunID: "run-2"})
	require.NoError(t, err)
	require.NoError(t, provisioner.Cleanup(ctx, reference))
	assert.Len(t, emptied, 1)
}

func TestHostDirectory_OnlyTouchesItsOwnWorkspaces(t *testing.T) {
	ctx := context.Background()
	provisioner, root := newProvisioner(t)

	_, err := provisioner.Provision(ctx, runtime.WorkspaceRequest{RunID: "../escape"})
	require.ErrorContains(t, err, "not usable as a directory name")
	assert.NoDirExists(t, filepath.Join(filepath.Dir(root), "escape"))

	// A reference that names anything but a direct child of the root is
	// refused: cleanup deletes what the reference names.
	precious := filepath.Join(t.TempDir(), "precious")
	require.NoError(t, os.MkdirAll(precious, 0o755))
	for _, path := range []string{precious, root, filepath.Join(root, "run-1", "nested"), filepath.Join(root, "run-1", "..", "..", "precious")} {
		data, err := json.Marshal(location{HostPath: path})
		require.NoError(t, err)
		forged := runtime.WorkspaceReference{Provisioner: HostDirectoryType, Version: hostDirectoryVersion, Data: data}
		require.ErrorContains(t, provisioner.Cleanup(ctx, forged), "is not in the workspace root", path)
		_, err = provisioner.ResolveAttachment(ctx, forged, runtime.ExecutionTarget{})
		require.ErrorContains(t, err, "is not in the workspace root", path)
	}
	assert.DirExists(t, precious)

	foreign := runtime.WorkspaceReference{Provisioner: "pvc", Version: 1, Data: json.RawMessage(`{"claim":"x"}`)}
	require.ErrorContains(t, provisioner.Cleanup(ctx, foreign), "was not issued by host-directory/v1")
	require.ErrorContains(t, provisioner.Cleanup(ctx, runtime.WorkspaceReference{Provisioner: HostDirectoryType, Version: hostDirectoryVersion, Data: json.RawMessage(`{}`)}), "names no directory")
}

func TestHostPath_RejectsOtherAttachments(t *testing.T) {
	_, err := HostPath(&runtime.WorkspaceAttachment{Provisioner: "pvc", Version: 1})
	require.ErrorContains(t, err, "is not a host directory")
	_, err = HostPath(&runtime.WorkspaceAttachment{Provisioner: HostDirectoryType, Version: hostDirectoryVersion, Data: json.RawMessage(`{"hostPath":"relative"}`)})
	require.ErrorContains(t, err, "names no host directory")
}

func TestNewHostDirectory_RequiresAnAbsoluteRoot(t *testing.T) {
	_, err := NewHostDirectory("relative/workspaces")
	require.ErrorContains(t, err, "not an absolute path")
}
