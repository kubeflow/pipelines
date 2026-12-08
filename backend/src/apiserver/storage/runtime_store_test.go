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

package storage

import (
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newRuntimeStore(t *testing.T) *RuntimeStore {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.RuntimeRun{}, &model.RuntimeTask{}))
	return NewRuntimeStore(db)
}

func TestRuntimeStore_ClaimRunKeepsTheFirstExecutor(t *testing.T) {
	store := newRuntimeStore(t)

	executor, err := store.ClaimRun("run-1", "docker")
	require.NoError(t, err)
	assert.Equal(t, "docker", executor)

	// A worker restarted with another executor learns that the run is not its
	// to continue.
	executor, err = store.ClaimRun("run-1", "subprocess")
	require.NoError(t, err)
	assert.Equal(t, "docker", executor)

	executor, err = store.ClaimRun("run-2", "subprocess")
	require.NoError(t, err)
	assert.Equal(t, "subprocess", executor)
}

func TestRuntimeStore_AttemptLifecycle(t *testing.T) {
	store := newRuntimeStore(t)

	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-1"))
	attempts, err := store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, model.RuntimeTaskSubmitting, attempts[0].State)
	assert.Equal(t, "attempt-1", *attempts[0].AttemptUUID)
	assert.Nil(t, attempts[0].ExecutionReference, "no workload is known before submission returns")

	require.NoError(t, store.SetAttemptReference("task-1", "attempt-1", `{"containerId":"abc"}`))
	attempts, err = store.ListAttempts("run-1")
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeTaskRunning, attempts[0].State)
	assert.Equal(t, `{"containerId":"abc"}`, string(*attempts[0].ExecutionReference))

	require.NoError(t, store.FinishAttempt("task-1", "attempt-1"))
	require.NoError(t, store.FinishAttempt("task-1", "attempt-1"), "finishing twice succeeds")
	attempts, err = store.ListAttempts("run-1")
	require.NoError(t, err)
	assert.Empty(t, attempts)
}

func TestRuntimeStore_RejectsWritesFromASupersededAttempt(t *testing.T) {
	store := newRuntimeStore(t)
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-1"))
	require.NoError(t, store.SetAttemptReference("task-1", "attempt-1", `{"containerId":"first"}`))

	// A retry replaces the task's attempt and clears the previous reference.
	require.NoError(t, store.StartAttempt("run-1", "task-1", "attempt-2"))
	attempts, err := store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, "attempt-2", *attempts[0].AttemptUUID)
	assert.Equal(t, model.RuntimeTaskSubmitting, attempts[0].State)
	assert.Nil(t, attempts[0].ExecutionReference)

	err = store.SetAttemptReference("task-1", "attempt-1", `{"containerId":"late"}`)
	require.Error(t, err)
	assert.True(t, IsStaleAttempt(err))

	// A late finish of the old attempt must not delete the new one.
	require.NoError(t, store.FinishAttempt("task-1", "attempt-1"))
	attempts, err = store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.Equal(t, "attempt-2", *attempts[0].AttemptUUID)
}

func TestRuntimeStore_ListAttemptsIsPerRun(t *testing.T) {
	store := newRuntimeStore(t)
	require.NoError(t, store.StartAttempt("run-1", "task-b", "attempt-b"))
	require.NoError(t, store.StartAttempt("run-1", "task-a", "attempt-a"))
	require.NoError(t, store.StartAttempt("run-2", "task-c", "attempt-c"))

	attempts, err := store.ListAttempts("run-1")
	require.NoError(t, err)
	require.Len(t, attempts, 2)
	assert.Equal(t, "task-a", attempts[0].TaskUUID)
	assert.Equal(t, "task-b", attempts[1].TaskUUID)
}
