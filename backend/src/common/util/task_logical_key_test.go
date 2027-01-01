// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package util

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func legacyTaskLogicalKeyDigest(runID, parentTaskID, scopePath, name string, taskType int32, iterationIndex *int64) string {
	var buf bytes.Buffer
	for _, value := range []string{runID, parentTaskID, scopePath, name} {
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(value)))
		_, _ = buf.WriteString(value)
	}
	_ = binary.Write(&buf, binary.BigEndian, taskType)
	if iterationIndex == nil {
		_ = buf.WriteByte(0)
	} else {
		_ = buf.WriteByte(1)
		_ = binary.Write(&buf, binary.BigEndian, *iterationIndex)
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

func TestTaskLogicalKey_GoldenVectors(t *testing.T) {
	zero := int64(0)
	one := int64(1)
	tests := []struct {
		name           string
		runID          string
		parentTaskID   string
		scopePath      string
		taskName       string
		taskType       int32
		iterationIndex *int64
	}{
		{
			name:         "root task without parent or iteration",
			runID:        "run-123",
			parentTaskID: "",
			scopePath:    "root",
			taskName:     "root",
			taskType:     1,
		},
		{
			name:           "runtime task without iteration",
			runID:          "run-123",
			parentTaskID:   "parent-task-1",
			scopePath:      "root.train",
			taskName:       "train",
			taskType:       2,
			iterationIndex: nil,
		},
		{
			name:           "runtime task with explicit zero iteration",
			runID:          "run-123",
			parentTaskID:   "parent-task-1",
			scopePath:      "root.train",
			taskName:       "train",
			taskType:       2,
			iterationIndex: &zero,
		},
		{
			name:           "runtime task with iteration one",
			runID:          "run-123",
			parentTaskID:   "parent-task-1",
			scopePath:      "root.train",
			taskName:       "train",
			taskType:       2,
			iterationIndex: &one,
		},
	}

	keys := make(map[string]string, len(tests))
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := TaskLogicalKey(tc.runID, tc.parentTaskID, tc.scopePath, tc.taskName, tc.taskType, tc.iterationIndex)
			require.NoError(t, err)
			require.NotNil(t, got)
			want := legacyTaskLogicalKeyDigest(tc.runID, tc.parentTaskID, tc.scopePath, tc.taskName, tc.taskType, tc.iterationIndex)
			assert.Equal(t, want, *got, "must match task_store.go encoding byte-for-byte")
			if prev, exists := keys[*got]; exists {
				t.Fatalf("expected distinct key from %q", prev)
			}
			keys[*got] = tc.name
		})
	}
}

func TestTaskLogicalKey_MissingRequiredFieldsReturnsNil(t *testing.T) {
	tests := []struct {
		name      string
		runID     string
		scopePath string
		taskName  string
		taskType  int32
	}{
		{name: "empty runID", scopePath: "root.t", taskName: "t", taskType: 2},
		{name: "empty scopePath", runID: "r", taskName: "t", taskType: 2},
		{name: "empty taskName", runID: "r", scopePath: "root.t", taskType: 2},
		{name: "zero taskType", runID: "r", scopePath: "root.t", taskName: "t", taskType: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := TaskLogicalKey(tc.runID, "parent", tc.scopePath, tc.taskName, tc.taskType, nil)
			require.NoError(t, err)
			assert.Nil(t, got)
		})
	}
}
