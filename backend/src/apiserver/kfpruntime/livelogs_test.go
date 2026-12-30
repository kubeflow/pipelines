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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeLogs serves "<attempt> follow=<follow>" as the log of an attempt.
type fakeLogs struct{}

type fakeLogSource struct{ identity runtime.TaskAttemptIdentity }

func (fakeLogs) Logs(_ context.Context, reference runtime.ExecutionReference) (runtime.ExecutionLogSource, error) {
	return fakeLogSource{reference.Identity}, nil
}

func (s fakeLogSource) Identity() runtime.TaskAttemptIdentity { return s.identity }

func (s fakeLogSource) Stream(_ context.Context, follow bool, destination io.Writer) error {
	text := s.identity.AttemptID
	if follow {
		text += " followed"
	}
	_, err := io.WriteString(destination, text)
	return err
}

func TestLiveLogs_ReadsTheTasksCurrentAttempt(t *testing.T) {
	runs, _, _, taskID := newStoredRun(t, "{}")
	logs := NewLiveLogs(runs.RuntimeStore, fakeLogs{})
	ctx := context.Background()
	read := func(runID, task string, follow bool) (string, error) {
		var log bytes.Buffer
		err := logs.Read(ctx, runID, task, follow, &log)
		return log.String(), err
	}
	launch := func(attemptID string, retry int) {
		require.NoError(t, runs.StartAttempt("run-1", taskID, attemptID, retry, "{}", time.Time{}))
	}
	refer := func(attemptID string) {
		reference, err := json.Marshal(runtime.ExecutionReference{
			Executor: "fake", Version: 1, Identity: runtime.TaskAttemptIdentity{RunID: "run-1", TaskID: taskID, AttemptID: attemptID},
		})
		require.NoError(t, err)
		require.NoError(t, runs.SetAttemptReference(taskID, attemptID, string(reference)))
	}

	_, err := read("run-1", taskID, true)
	require.ErrorIs(t, err, ErrNoLiveLog, "not launched")
	launch("attempt-1", 0)
	_, err = read("run-1", taskID, true)
	require.ErrorIs(t, err, ErrNoLiveLog, "still being submitted")

	refer("attempt-1")
	log, err := read("run-1", taskID, true)
	require.NoError(t, err)
	assert.Equal(t, "attempt-1 followed", log)
	log, err = read("run-1", taskID, false)
	require.NoError(t, err)
	assert.Equal(t, "attempt-1", log)

	launch("attempt-2", 1)
	refer("attempt-2")
	log, err = read("run-1", taskID, false)
	require.NoError(t, err)
	assert.Equal(t, "attempt-2", log, "a retry has its own log")

	_, err = read("another-run", taskID, false)
	require.ErrorIs(t, err, ErrNoLiveLog)
	require.NoError(t, runs.FinishAttempt(taskID, "attempt-2"))
	_, err = read("run-1", taskID, false)
	require.ErrorIs(t, err, ErrNoLiveLog, "the log is an artifact now")
}
