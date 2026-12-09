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
	stagingRoot := filepath.Join(t.TempDir(), "runtime", "staging")

	first, err := HoldWorkerLock(stagingRoot)
	require.NoError(t, err)
	assert.NoDirExists(t, stagingRoot, "the lock is beside the staging directory, which holds attempts only")
	holder, err := os.ReadFile(WorkerLockPath(stagingRoot))
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("%d\n", os.Getpid()), string(holder))

	// A second worker over the same installation does not start, and is
	// told who holds it.
	_, err = HoldWorkerLock(stagingRoot)
	require.ErrorContains(t, err, fmt.Sprintf("process %d already executes the runs of this installation", os.Getpid()))
	require.ErrorContains(t, err, "would run every task twice")

	// Another installation is not affected.
	other, err := HoldWorkerLock(filepath.Join(t.TempDir(), "staging"))
	require.NoError(t, err)
	other.Release()

	// Once the worker is gone, the next one can start.
	first.Release()
	first.Release()
	second, err := HoldWorkerLock(stagingRoot)
	require.NoError(t, err)
	second.Release()
}
