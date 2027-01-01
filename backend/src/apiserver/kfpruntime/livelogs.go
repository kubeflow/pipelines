// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kfpruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
)

// ErrNoLiveLog means the task has no launched attempt: it is waiting, or it is
// over and its log is its executor-logs artifact.
var ErrNoLiveLog = errors.New("the task is not running, so it has no live log; the log of a finished task is its executor-logs artifact")

// LogProvider is the part of runtime.WorkloadExecutorPlugin that LiveLogs needs.
type LogProvider interface {
	Logs(ctx context.Context, reference runtime.ExecutionReference) (runtime.ExecutionLogSource, error)
}

// LiveLogs reads the logs of running tasks from their executor.
type LiveLogs struct {
	store    *storage.RuntimeStore
	executor LogProvider
}

// NewLiveLogs returns a reader of the logs of the attempts in store.
func NewLiveLogs(store *storage.RuntimeStore, executor LogProvider) *LiveLogs {
	return &LiveLogs{store: store, executor: executor}
}

// Read copies the log of the task's current attempt. With follow it continues
// until that attempt ends or ctx is canceled; a retry has a log of its own. A
// nil LiveLogs has none.
func (l *LiveLogs) Read(ctx context.Context, runID, taskID string, follow bool, destination io.Writer) error {
	if l == nil {
		return ErrNoLiveLog
	}
	attempts, err := l.store.ListAttempts(runID)
	if err != nil {
		return err
	}
	for _, attempt := range attempts {
		if attempt.TaskUUID != taskID || attempt.ExecutionReference == nil {
			continue
		}
		var reference runtime.ExecutionReference
		if err := json.Unmarshal([]byte(*attempt.ExecutionReference), &reference); err != nil {
			return fmt.Errorf("the execution reference of task %s cannot be read: %w", taskID, err)
		}
		source, err := l.executor.Logs(ctx, reference)
		if err != nil {
			return err
		}
		return source.Stream(ctx, follow, destination)
	}
	return ErrNoLiveLog
}
