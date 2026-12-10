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

package kfpruntime

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// LaunchIDEnv names the environment variable by which whatever starts a
// worker tells it who started it. The worker writes the value next to its
// process ID into its lock, so that the same starter, and nobody else, can
// later recognize a worker it lost track of as its own.
const LaunchIDEnv = "KFP_RUNTIME_LAUNCH_ID"

// WorkerLock is the claim of one process to be the worker of an installation
// on this machine. It is held until Release or until the process ends,
// however it ends: the operating system drops it with the process.
type WorkerLock struct {
	file *os.File
}

// WorkerLockPath returns the file a worker holds its claim on.
//
// What two workers must not share is the database: both would pick up every
// pending run in it. With SQLite the database is a file, and the lock is
// beside it, whatever else the two workers are configured with. For a
// database server there is no such file on this machine; the lock is then
// beside the staging directory, which still keeps apart two workers of one
// installation, and nothing more: workers on other machines, or with other
// directories, need the leases of a later phase of KEP-15214.
func WorkerLockPath(sqlitePath, stagingRoot string) string {
	if sqlitePath != "" {
		return oneName(sqlitePath) + ".worker.lock"
	}
	return oneName(stagingRoot) + ".lock"
}

// ResolveWorkerLockPath is WorkerLockPath for taking the lock: it reports a
// path that has no one name, see CheckName, where WorkerLockPath falls back
// to the path as it is written.
func ResolveWorkerLockPath(sqlitePath, stagingRoot string) (string, error) {
	name, suffix := stagingRoot, ".lock"
	if sqlitePath != "" {
		name, suffix = sqlitePath, ".worker.lock"
	}
	resolved, err := resolveName(name)
	if err != nil {
		return "", err
	}
	return resolved + suffix, nil
}

// ResolveDatabaseUsePath is DatabaseUsePath for taking the lock, as
// ResolveWorkerLockPath is WorkerLockPath's.
func ResolveDatabaseUsePath(sqlitePath string) (string, error) {
	resolved, err := resolveName(sqlitePath)
	if err != nil {
		return "", err
	}
	return resolved + ".use.lock", nil
}

// oneName returns the path with the symbolic links in it followed, so that a
// database or directory that is reached under two names has one lock.
//
// The file need not exist yet, and neither need what a link leads to: a link
// to a database that is still to be created is followed to where the database
// will be, so that its lock is in one place before and after. The name is
// walked one part at a time, as the operating system walks it: a ".." is
// taken from where the links before it led, not from how the name was
// written, whether it is in a link's target or in the name itself. What does
// not exist is kept as it is named.
//
// Links that do not come to an end, because they lead back to themselves,
// give no name at all: resolveName reports them, and oneName, for a name that
// was checked with CheckName, is never asked about them.
func oneName(name string) string {
	resolved, err := resolveName(name)
	if err != nil {
		return filepath.Clean(name)
	}
	return resolved
}

// CheckName reports a name that cannot be followed to an end. No lock may be
// named after such a name: it would be the name as it was written, and the
// same database reached by another name would have another lock.
func CheckName(name string) error {
	if name == "" {
		return nil
	}
	_, err := resolveName(name)
	return err
}

func resolveName(name string) (string, error) {
	// Made absolute without tidying it: a ".." written in the name is for
	// the walk to take, like one that a link's target brings.
	absolute := name
	if !filepath.IsAbs(absolute) {
		directory, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("%q is relative, and the working directory cannot be read: %w", name, err)
		}
		absolute = directory + string(filepath.Separator) + name
	}
	volume := filepath.VolumeName(absolute)
	root := volume + string(filepath.Separator)
	pending := parts(absolute[len(volume):])
	resolved := root
	for hops := 0; len(pending) > 0; {
		part := pending[0]
		pending = pending[1:]
		if part == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, part)
		info, err := os.Lstat(next)
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			// Not being able to look is not the same as nothing being
			// there: what is there may be a link.
			return "", fmt.Errorf("look at %q in %q: %w", next, name, err)
		}
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			// A file or directory, or nothing yet.
			resolved = next
			continue
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", fmt.Errorf("follow the link %q in %q: %w", next, name, err)
		}
		if hops++; hops > maxLinkHops {
			return "", fmt.Errorf("%q leads through more than %d symbolic links, which is taken for links that lead back to themselves", name, maxLinkHops)
		}
		if filepath.IsAbs(target) {
			volume = filepath.VolumeName(target)
			resolved = volume + string(filepath.Separator)
			target = target[len(volume):]
		}
		pending = append(parts(target), pending...)
	}
	return resolved, nil
}

// maxLinkHops bounds how many links are followed in one name. It is the bound
// of the standard library's own resolution, and well above what an operating
// system follows when it opens a file, so that every name a database can be
// opened by has its links followed to the end.
const maxLinkHops = 255

// parts returns the parts of a path between its separators, without the
// empty ones and the ones that mean "here".
func parts(path string) []string {
	var found []string
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part != "" && part != "." {
			found = append(found, part)
		}
	}
	return found
}

// HoldWorkerLock claims the installation for this process by locking path,
// and fails if another process holds it. launchID is recorded with the
// claim; see LaunchIDEnv.
//
// Two workers over one installation would both pick up every pending run and
// launch its tasks twice. Whoever starts the server normally prevents that,
// but cannot when it dies at the wrong moment and leaves a server behind
// that nothing has a record of. The worker therefore holds its own claim,
// which exists exactly as long as the worker does. It also names the holder,
// so that a server left behind can be found.
func HoldWorkerLock(path, launchID string) (*WorkerLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create the directory of the worker lock %q: %w", path, err)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the worker lock %q: %w", path, err)
	}
	held, err := lockExclusively(file)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("lock %q: %w", path, err)
	}
	if !held {
		holder := "another process"
		if content, readErr := os.ReadFile(path); readErr == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(content), "\n", 2)[0])); convErr == nil {
				holder = fmt.Sprintf("process %d", pid)
			}
		}
		file.Close()
		return nil, fmt.Errorf("%s already executes the runs of this installation (it holds %q); a second worker would run every task twice. Stop it first", holder, path)
	}
	// The holder, for whoever finds the lock taken: its process ID, and on
	// the next line what started it.
	err = file.Truncate(0)
	if err == nil {
		_, err = file.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"+strings.TrimSpace(launchID)+"\n"), 0)
	}
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("record the holder of the worker lock %q: %w", path, err)
	}
	return &WorkerLock{file: file}, nil
}

// DatabaseUse is the mark of one process that it has an installation's SQLite
// database open. It is held until Release or until the process ends.
type DatabaseUse struct {
	file *os.File
}

// DatabaseUsePath returns the file that every process with the installation's
// SQLite database open holds a shared lock on, or "" when the database is
// not a file on this machine. It is beside the worker lock, under the one
// name the database has however it is reached.
func DatabaseUsePath(sqlitePath string) string {
	if sqlitePath == "" {
		return ""
	}
	return oneName(sqlitePath) + ".use.lock"
}

// UseDatabase marks this process as having the database open, by a shared
// lock on path, and is called before the database is opened.
//
// The worker lock keeps a second worker out; it says nothing about an API
// server whose runs an independent worker executes, which has the database
// open all the same. Whoever deletes an installation's data takes this lock
// exclusively first: it gets it only while no process has the database open,
// and while it holds it none can open it.
func UseDatabase(path string) (*DatabaseUse, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create the directory of the database's lock %q: %w", path, err)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the database's lock %q: %w", path, err)
	}
	held, err := lockShared(file)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("lock %q: %w", path, err)
	}
	if !held {
		file.Close()
		return nil, fmt.Errorf("the data of this installation is being deleted (%q is held for that); start again when that is done", path)
	}
	return &DatabaseUse{file: file}, nil
}

// Release gives the mark up. A released or nil mark can be released again.
func (u *DatabaseUse) Release() {
	if u == nil || u.file == nil {
		return
	}
	u.file.Close()
	u.file = nil
}

// Release gives the claim up. A released or nil lock can be released again.
func (l *WorkerLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	// Closing the file releases the lock.
	l.file.Close()
	l.file = nil
}
