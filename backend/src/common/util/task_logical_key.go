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
)

// TaskLogicalKey computes the canonical SHA-256 hex digest identifying a
// logical pipeline task execution across retries and replays. It matches
// TaskStore's UNIQUE KEY idx_tasks_logical_key byte-for-byte.
//
// Returns (nil, nil) when any required field (runID, scopePath, name, or
// non-zero taskType) is missing.
func TaskLogicalKey(runID, parentTaskID, scopePath, name string, taskType int32, iterationIndex *int64) (*string, error) {
	if runID == "" || scopePath == "" || name == "" || taskType == 0 {
		return nil, nil
	}
	var logicalIdentity bytes.Buffer
	for _, value := range []string{
		runID,
		parentTaskID,
		scopePath,
		name,
	} {
		if err := writeLengthPrefixedString(&logicalIdentity, value); err != nil {
			return nil, err
		}
	}
	if err := binary.Write(&logicalIdentity, binary.BigEndian, taskType); err != nil {
		return nil, err
	}
	if err := writeOptionalInt64(&logicalIdentity, iterationIndex); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(logicalIdentity.Bytes())
	logicalKey := hex.EncodeToString(digest[:])
	return &logicalKey, nil
}

func writeLengthPrefixedString(buffer *bytes.Buffer, value string) error {
	if err := binary.Write(buffer, binary.BigEndian, uint32(len(value))); err != nil {
		return err
	}
	_, err := buffer.WriteString(value)
	return err
}

func writeOptionalInt64(buffer *bytes.Buffer, value *int64) error {
	if value == nil {
		return buffer.WriteByte(0)
	}
	if err := buffer.WriteByte(1); err != nil {
		return err
	}
	return binary.Write(buffer, binary.BigEndian, *value)
}
