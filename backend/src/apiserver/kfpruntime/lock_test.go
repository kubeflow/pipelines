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

// workerLockPath, databaseUsePath and resolved are ResolveWorkerLockPath,
// ResolveDatabaseUsePath and resolveName for a path that has one name.
func workerLockPath(t *testing.T, sqlitePath, stagingRoot string) string {
	t.Helper()
	path, err := ResolveWorkerLockPath(sqlitePath, stagingRoot)
	require.NoError(t, err)
	return path
}

func databaseUsePath(t *testing.T, sqlitePath string) string {
	t.Helper()
	path, err := ResolveDatabaseUsePath(sqlitePath)
	require.NoError(t, err)
	return path
}

func resolved(t *testing.T, name string) string {
	t.Helper()
	path, err := resolveName(name)
	require.NoError(t, err)
	return path
}

func TestHoldWorkerLock_OneWorkerPerInstallation(t *testing.T) {
	path := workerLockPath(t, filepath.Join(t.TempDir(), "data", "metadata.sqlite"), "/anywhere/staging")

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
	other, err := HoldWorkerLock(workerLockPath(t, filepath.Join(t.TempDir(), "metadata.sqlite"), "/anywhere/staging"), "")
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
func TestResolveWorkerLockPath_IsKeyedToTheDatabase(t *testing.T) {
	assert.Equal(t,
		workerLockPath(t, "/data/metadata.sqlite", "/data/runtime/staging"),
		workerLockPath(t, "/data/metadata.sqlite", "/somewhere/else/staging"),
		"two workers over one database with different staging directories hold different locks")
	assert.Equal(t, "/data/metadata.sqlite.worker.lock", workerLockPath(t, "/data/./metadata.sqlite", "/data/runtime/staging"))
	assert.NotEqual(t, workerLockPath(t, "/a/metadata.sqlite", "/s"), workerLockPath(t, "/b/metadata.sqlite", "/s"))
	// Nor does the name the database is reached by: through a link to its
	// directory it is the same database, and the same lock, also before the
	// database file exists.
	real := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(real, alias))
	assert.Equal(t,
		workerLockPath(t, filepath.Join(real, "metadata.sqlite"), ""),
		workerLockPath(t, filepath.Join(alias, "metadata.sqlite"), ""),
		"two workers that reach one database by different names hold different locks")
	assert.Equal(t,
		workerLockPath(t, "", filepath.Join(real, "runtime", "staging")),
		workerLockPath(t, "", filepath.Join(alias, "runtime", "staging")))
	first, err := HoldWorkerLock(workerLockPath(t, filepath.Join(real, "metadata.sqlite"), ""), "")
	require.NoError(t, err)
	_, err = HoldWorkerLock(workerLockPath(t, filepath.Join(alias, "metadata.sqlite"), ""), "")
	require.ErrorContains(t, err, "already executes the runs of this installation")
	first.Release()

	// The database file itself can be a link, to a database kept somewhere
	// else. Under the link's name and under its own it is one database.
	elsewhere := filepath.Join(t.TempDir(), "kept.sqlite")
	require.NoError(t, os.WriteFile(elsewhere, nil, 0o600))
	linked := filepath.Join(t.TempDir(), "metadata.sqlite")
	require.NoError(t, os.Symlink(elsewhere, linked))
	assert.Equal(t, workerLockPath(t, elsewhere, ""), workerLockPath(t, linked, ""),
		"two workers that reach one database through a link to its file hold different locks")
	byItsName, err := HoldWorkerLock(workerLockPath(t, elsewhere, ""), "")
	require.NoError(t, err)
	_, err = HoldWorkerLock(workerLockPath(t, linked, ""), "")
	require.ErrorContains(t, err, "already executes the runs of this installation")
	byItsName.Release()

	// With a database server there is no file to lock beside: one worker
	// per staging directory is all this machine can enforce.
	assert.Equal(t, "/data/runtime/staging.lock", workerLockPath(t, "", "/data/runtime/staging/"))
}

// Every process with the database open holds the database's lock, shared.
// Whoever deletes the installation's data needs it exclusively: it is refused
// while a process has the database open, and no process opens the database
// while it holds it.
func TestUseDatabase_ExcludesWhoeverDeletesTheData(t *testing.T) {
	database := filepath.Join(t.TempDir(), "metadata.sqlite")
	path := databaseUsePath(t, database)
	assert.Equal(t, resolved(t, database)+".use.lock", path)
	deleter := func() (*os.File, bool) {
		file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		require.NoError(t, err)
		held, err := lockExclusively(file)
		require.NoError(t, err)
		return file, held
	}

	// A server and its independent worker both have the database open.
	server, err := UseDatabase(path)
	require.NoError(t, err)
	worker, err := UseDatabase(path)
	require.NoError(t, err)
	file, held := deleter()
	assert.False(t, held, "the data could be deleted under a process that has the database open")
	file.Close()

	// Only when the last of them is gone.
	server.Release()
	file, held = deleter()
	assert.False(t, held)
	file.Close()
	worker.Release()
	file, held = deleter()
	require.True(t, held)

	// And while the data is being deleted, nothing opens the database.
	_, err = UseDatabase(path)
	require.ErrorContains(t, err, "is being deleted")
	file.Close()
	again, err := UseDatabase(path)
	require.NoError(t, err)
	again.Release()
	again.Release()
}

// A link to a database that does not exist yet names the same lock as the
// database will once it exists: a server that starts on a new installation
// through such a link, and whoever deletes that installation's data by its
// own name, must meet at one file.
func TestResolveName_FollowsLinksToWhatDoesNotExistYet(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	alias, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	database := filepath.Join(real, "metadata.sqlite")

	// A link to a file that is not there.
	link := filepath.Join(alias, "metadata.sqlite")
	require.NoError(t, os.Symlink(database, link))
	assert.Equal(t, database, resolved(t, link), "the lock of a database that is still to be created is beside the link, not beside the database")
	assert.Equal(t, databaseUsePath(t, database), databaseUsePath(t, link))
	assert.Equal(t, workerLockPath(t, database, ""), workerLockPath(t, link, ""))

	// The same once the database exists.
	require.NoError(t, os.WriteFile(database, nil, 0o600))
	assert.Equal(t, database, resolved(t, link))
	require.NoError(t, os.Remove(database))

	// A relative link, a chain of two, and a link through a linked
	// directory to a directory that is not there.
	relative := filepath.Join(real, "relative.sqlite")
	require.NoError(t, os.Symlink("metadata.sqlite", relative))
	assert.Equal(t, database, resolved(t, relative))
	chained := filepath.Join(alias, "chained.sqlite")
	require.NoError(t, os.Symlink(link, chained))
	assert.Equal(t, database, resolved(t, chained))
	directory := filepath.Join(alias, "directory")
	require.NoError(t, os.Symlink(filepath.Join(real, "absent"), directory))
	assert.Equal(t, filepath.Join(real, "absent", "metadata.sqlite"), resolved(t, filepath.Join(directory, "metadata.sqlite")))

	// A ".." after a link is taken from where the link led, as SQLite will
	// take it when it creates the database, not from where the link is.
	data := filepath.Join(alias, "data")
	inner := filepath.Join(real, "elsewhere", "inner")
	require.NoError(t, os.MkdirAll(data, 0o700))
	require.NoError(t, os.MkdirAll(inner, 0o700))
	require.NoError(t, os.Symlink(inner, filepath.Join(data, "pivot")))
	climbing := filepath.Join(data, "metadata.sqlite")
	// Written out: joining the parts would take the ".." away.
	require.NoError(t, os.Symlink("pivot/../new.sqlite", climbing))
	created := filepath.Join(real, "elsewhere", "new.sqlite")
	assert.Equal(t, created, resolved(t, climbing), "the lock of a database still to be created is not where the database will be")
	require.NoError(t, os.WriteFile(created, nil, 0o600))
	assert.Equal(t, created, resolved(t, climbing), "the lock moved when the database was created")
	opened, err := filepath.EvalSymlinks(climbing)
	require.NoError(t, err)
	assert.Equal(t, opened, resolved(t, climbing))
	// The same for a ".." that is written in the name itself.
	written := filepath.Join(data, "pivot") + "/../new.sqlite"
	assert.Equal(t, created, resolved(t, written), "a '..' in the name was taken from how the name is written")
	assert.Equal(t, filepath.Join(real, "elsewhere", "later.sqlite"), resolved(t, filepath.Join(data, "pivot")+"/../later.sqlite"))

	// What is simply missing stays where it is named.
	assert.Equal(t, filepath.Join(real, "no", "such", "metadata.sqlite"), resolved(t, filepath.Join(real, "no", "such", "metadata.sqlite")))
	// Links that lead back to themselves are no name to lock by, and say so.
	first, second := filepath.Join(alias, "first"), filepath.Join(alias, "second")
	require.NoError(t, os.Symlink(second, first))
	require.NoError(t, os.Symlink(first, second))
	_, err = ResolveDatabaseUsePath(first)
	require.ErrorContains(t, err, "symbolic links")
	_, err = ResolveWorkerLockPath(first, "")
	require.ErrorContains(t, err, "symbolic links")
	_, err = ResolveWorkerLockPath("", first)
	require.ErrorContains(t, err, "symbolic links")

	// A long chain of links that does end is followed to its end, further
	// than an operating system follows one when it opens a file: whatever
	// name a database can be opened by leads to the one lock.
	require.NoError(t, os.WriteFile(database, nil, 0o600))
	previous := database
	for hop := 1; hop <= 60; hop++ {
		next := filepath.Join(alias, fmt.Sprintf("hop-%d", hop))
		require.NoError(t, os.Symlink(previous, next))
		previous = next
	}
	assert.Equal(t, database, resolved(t, previous), "a database reached through many links has a lock of its own")
	assert.Equal(t, workerLockPath(t, database, ""), workerLockPath(t, previous, ""))
}
