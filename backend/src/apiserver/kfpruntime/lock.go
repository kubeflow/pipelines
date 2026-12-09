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

// WorkerLock is the claim of one process to be the worker of an installation
// on this machine. It is held until Release or until the process ends,
// however it ends: the operating system drops it with the process.
type WorkerLock struct {
	file *os.File
}

// WorkerLockPath returns the file a worker over stagingRoot holds its claim
// on. It is beside the staging directory, not in it: the directory holds
// attempts only.
func WorkerLockPath(stagingRoot string) string {
	return filepath.Clean(stagingRoot) + ".lock"
}

// HoldWorkerLock claims the installation whose attempts are staged under
// stagingRoot for this process, and fails if another process holds it.
//
// Two workers over one installation would both pick up every pending run and
// launch its tasks twice. Whoever starts the server normally prevents that,
// but cannot when it dies at the wrong moment and leaves a server behind
// that nothing has a record of. The worker therefore holds its own claim,
// which exists exactly as long as the worker does. It also names the holder,
// so that a server left behind can be found and stopped.
func HoldWorkerLock(stagingRoot string) (*WorkerLock, error) {
	path := WorkerLockPath(stagingRoot)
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
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(content))); convErr == nil {
				holder = fmt.Sprintf("process %d", pid)
			}
		}
		file.Close()
		return nil, fmt.Errorf("%s already executes the runs of this installation (it holds %q); a second worker would run every task twice. Stop it first", holder, path)
	}
	// The holder's ID, for whoever finds the lock taken.
	err = file.Truncate(0)
	if err == nil {
		_, err = file.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("record the holder of the worker lock %q: %w", path, err)
	}
	return &WorkerLock{file: file}, nil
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
