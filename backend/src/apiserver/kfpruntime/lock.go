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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// oneName returns the path with the symbolic links in it followed, so that a
// database or directory that is reached under two names has one lock.
//
// The file need not exist yet, and neither need what a link leads to: a link
// to a database that is still to be created is followed to where the database
// will be, so that its lock is in one place before and after. What does not
// exist and is no link is kept as it is. Links that lead back to themselves
// leave the name unchanged.
func oneName(name string) string {
	name = filepath.Clean(name)
	original := name
	for hops := 0; hops < maxLinkHops; hops++ {
		resolved, rest, found := longestResolvable(name)
		if !found {
			return original
		}
		if len(rest) == 0 {
			return resolved
		}
		// The first part that does not resolve is missing, or is a link to
		// something missing.
		next := filepath.Join(resolved, rest[0])
		target, err := os.Readlink(next)
		if err != nil {
			return filepath.Join(append([]string{resolved}, rest...)...)
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(resolved, target)
		}
		name = filepath.Clean(filepath.Join(append([]string{target}, rest[1:]...)...))
	}
	return original
}

// maxLinkHops bounds how many links that lead nowhere are followed in one
// name, as the operating system bounds the links it follows.
const maxLinkHops = 40

// longestResolvable returns the resolution of the longest leading part of
// name that exists, and the components after it.
func longestResolvable(name string) (resolved string, rest []string, found bool) {
	for current := name; ; {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			return resolved, rest, true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", nil, false
		}
		rest = append([]string{filepath.Base(current)}, rest...)
		current = parent
	}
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
