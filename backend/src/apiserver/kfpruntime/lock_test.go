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

package kfpruntime

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHoldWorkerLock_OneWorkerPerInstallation(t *testing.T) {
	path := WorkerLockPath(filepath.Join(t.TempDir(), "data", "metadata.sqlite"), "/anywhere/staging")

	first, err := HoldWorkerLock(path, "launch-1")
	require.NoError(t, err)
	holder, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("%d\nlaunch-1\n", os.Getpid()), string(holder), "the process, and what started it")

	// A second worker over the same installation does not start, and is
	// told who holds it.
	_, err = HoldWorkerLock(path, "launch-2")
	require.ErrorContains(t, err, fmt.Sprintf("process %d already executes the runs of this installation", os.Getpid()))
	require.ErrorContains(t, err, "would run every task twice")
	holder, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("%d\nlaunch-1\n", os.Getpid()), string(holder), "a refused claim changes nothing")

	// Another installation is not affected.
	other, err := HoldWorkerLock(WorkerLockPath(filepath.Join(t.TempDir(), "metadata.sqlite"), "/anywhere/staging"), "")
	require.NoError(t, err)
	other.Release()

	// Once the worker is gone, the next one can start.
	first.Release()
	first.Release()
	second, err := HoldWorkerLock(path, "")
	require.NoError(t, err)
	second.Release()
}

// What two workers must not share is the database. Two servers over one
// SQLite file therefore claim the same lock, whatever staging directory each
// is configured with.
func TestWorkerLockPath_IsKeyedToTheDatabase(t *testing.T) {
	assert.Equal(t,
		WorkerLockPath("/data/metadata.sqlite", "/data/runtime/staging"),
		WorkerLockPath("/data/metadata.sqlite", "/somewhere/else/staging"),
		"two workers over one database with different staging directories hold different locks")
	assert.Equal(t, "/data/metadata.sqlite.worker.lock", WorkerLockPath("/data/./metadata.sqlite", "/data/runtime/staging"))
	assert.NotEqual(t, WorkerLockPath("/a/metadata.sqlite", "/s"), WorkerLockPath("/b/metadata.sqlite", "/s"))
	// Nor does the name the database is reached by: through a link to its
	// directory it is the same database, and the same lock, also before the
	// database file exists.
	real := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(real, alias))
	assert.Equal(t,
		WorkerLockPath(filepath.Join(real, "metadata.sqlite"), ""),
		WorkerLockPath(filepath.Join(alias, "metadata.sqlite"), ""),
		"two workers that reach one database by different names hold different locks")
	assert.Equal(t,
		WorkerLockPath("", filepath.Join(real, "runtime", "staging")),
		WorkerLockPath("", filepath.Join(alias, "runtime", "staging")))
	first, err := HoldWorkerLock(WorkerLockPath(filepath.Join(real, "metadata.sqlite"), ""), "")
	require.NoError(t, err)
	_, err = HoldWorkerLock(WorkerLockPath(filepath.Join(alias, "metadata.sqlite"), ""), "")
	require.ErrorContains(t, err, "already executes the runs of this installation")
	first.Release()

	// The database file itself can be a link, to a database kept somewhere
	// else. Under the link's name and under its own it is one database.
	elsewhere := filepath.Join(t.TempDir(), "kept.sqlite")
	require.NoError(t, os.WriteFile(elsewhere, nil, 0o600))
	linked := filepath.Join(t.TempDir(), "metadata.sqlite")
	require.NoError(t, os.Symlink(elsewhere, linked))
	assert.Equal(t, WorkerLockPath(elsewhere, ""), WorkerLockPath(linked, ""),
		"two workers that reach one database through a link to its file hold different locks")
	byItsName, err := HoldWorkerLock(WorkerLockPath(elsewhere, ""), "")
	require.NoError(t, err)
	_, err = HoldWorkerLock(WorkerLockPath(linked, ""), "")
	require.ErrorContains(t, err, "already executes the runs of this installation")
	byItsName.Release()

	// With a database server there is no file to lock beside: one worker
	// per staging directory is all this machine can enforce.
	assert.Equal(t, "/data/runtime/staging.lock", WorkerLockPath("", "/data/runtime/staging/"))
}
