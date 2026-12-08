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

package model

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// TestRuntimeTablesDoNotReferenceExistingTables guards the upgrade path: a
// foreign key to run_details or tasks would lock those tables when the runtime
// tables are created in an installation that already has data.
func TestRuntimeTablesDoNotReferenceExistingTables(t *testing.T) {
	for _, runtimeModel := range []any{&RuntimeRun{}, &RuntimeTask{}} {
		parsed, err := schema.Parse(runtimeModel, &sync.Map{}, schema.NamingStrategy{})
		require.NoError(t, err)
		assert.Empty(t, parsed.Relationships.Relations, parsed.Table)
	}
	for _, existing := range AllModels() {
		parsed, err := schema.Parse(existing, &sync.Map{}, schema.NamingStrategy{})
		require.NoError(t, err)
		for _, relation := range parsed.Relationships.Relations {
			assert.NotContains(t, []string{"runtime_runs", "runtime_tasks"}, relation.FieldSchema.Table,
				"%s.%s", parsed.Table, relation.Name)
		}
	}
}

func TestRuntimeTask_OneRowPerTaskAndAttempt(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&RuntimeRun{}, &RuntimeTask{}))

	attempt := "attempt-1"
	require.NoError(t, db.Create(&RuntimeTask{TaskUUID: "task-1", RunUUID: "run-1", State: RuntimeTaskWaiting}).Error)
	// Several tasks may wait without an attempt.
	require.NoError(t, db.Create(&RuntimeTask{TaskUUID: "task-2", RunUUID: "run-1", State: RuntimeTaskWaiting}).Error)
	require.NoError(t, db.Create(&RuntimeTask{TaskUUID: "task-3", RunUUID: "run-1", State: RuntimeTaskSubmitting, AttemptUUID: &attempt}).Error)

	require.Error(t, db.Create(&RuntimeTask{TaskUUID: "task-1", RunUUID: "run-1", State: RuntimeTaskReady}).Error,
		"a task has at most one runtime row")
	require.Error(t, db.Create(&RuntimeTask{TaskUUID: "task-4", RunUUID: "run-1", State: RuntimeTaskSubmitting, AttemptUUID: &attempt}).Error,
		"an attempt belongs to one task")

	var stored RuntimeTask
	require.NoError(t, db.First(&stored, map[string]any{"TaskUUID": "task-1"}).Error)
	assert.Nil(t, stored.AttemptUUID)
	assert.Nil(t, stored.NextEligibleAtInSec)
	assert.Nil(t, stored.ExecutionRequest)
	assert.Zero(t, stored.RetryCount)
}
