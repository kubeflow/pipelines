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

// LaunchIDEnv is set by whatever starts a worker. The worker records it in its
// lock, so the starter can recognize a worker it lost track of.
const LaunchIDEnv = "KFP_RUNTIME_LAUNCH_ID"

// WorkerLock is a process's claim to be an installation's worker. The operating
// system drops it when the process ends.
type WorkerLock struct {
	file *os.File
}

// ResolveWorkerLockPath returns the worker lock's file, or an error if a path
// cannot be resolved.
//
// With SQLite the lock is beside the database, which two workers must not
// share. With a database server it is beside the staging directory, which only
// excludes workers of the same installation on this machine.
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

// ResolveDatabaseUsePath returns the file that every process using the SQLite
// database holds a shared lock on.
func ResolveDatabaseUsePath(sqlitePath string) (string, error) {
	resolved, err := resolveName(sqlitePath)
	if err != nil {
		return "", err
	}
	return resolved + ".use.lock", nil
}

// resolveName follows the symbolic links in a path, so that a database has one
// lock whatever name it is reached by.
//
// Parts that do not exist are kept, so the name is the same before and after
// the database is created. ".." is resolved after following links, as the OS
// does. A link loop is an error.
func resolveName(name string) (string, error) {
	// Not cleaned: ".." must be resolved after links are followed.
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
			// This may be a link, so do not treat it as missing.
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

// maxLinkHops bounds the links followed in one name. It exceeds what operating
// systems follow.
const maxLinkHops = 255

// parts splits a path, dropping empty and "." parts.
func parts(path string) []string {
	var found []string
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part != "" && part != "." {
			found = append(found, part)
		}
	}
	return found
}

// HoldWorkerLock claims the installation by locking path, and fails if another
// process holds it. launchID is recorded; see LaunchIDEnv.
//
// Two workers would both launch every pending run. The starter cannot always
// prevent that, for example if it crashes and leaves a server behind.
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
	// Record the holder: its process ID, then its launch ID.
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

// DatabaseUse marks a process as having the SQLite database open.
type DatabaseUse struct {
	file *os.File
}

// UseDatabase takes a shared lock on path; call it before opening the database.
// Whoever deletes the installation's data takes the lock exclusively. The
// worker lock is not enough: an API server with an external worker also has the
// database open.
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
