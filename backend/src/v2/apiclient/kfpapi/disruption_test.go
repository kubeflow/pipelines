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

package kfpapi

import (
	"context"
	"testing"
	"time"

	gc "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// runAsync runs call on its own goroutine so waitCall can bound it.
func runAsync(call func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- call() }()
	return done
}

func waitCall(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(signalTimeout):
		t.Fatal("timed out waiting for the runtime RPC to return")
		return nil
	}
}

func getRun(ctx context.Context, api API, run **gc.Run) func() error {
	return func() error {
		result, err := api.GetRun(ctx, &gc.GetRunRequest{RunId: "run-1"})
		if run != nil {
			*run = result
		}
		return err
	}
}

func TestDisruption_GetRunRecoversAfterServerRestartWithinBudget(t *testing.T) {
	blocked := blockRule(t, "GetRun", 1)
	faults := newFaultController(blocked)
	first := startDisruptableAPIServer(t, "127.0.0.1:0", faults)
	policy := disruptionPolicy()
	backoff := newGatedBackoff(t, policy.MaxAttempts)
	client, api := newDisruptionAPI(t, first.addr, policy, backoff.env())
	waitConnReady(t, client.Conn)

	var run *gc.Run
	done := runAsync(getRun(context.Background(), api, &run))

	waitSignal(t, blocked.entered, "the read to reach the API server")
	first.stop(t)
	waitSignal(t, backoff.entered, "the client to back off")
	startDisruptableAPIServer(t, first.addr, faults)
	waitConnReady(t, client.Conn)
	backoff.open()

	require.NoError(t, waitCall(t, done))
	require.Equal(t, "run-1", run.GetRunId())
	require.Equal(t, 1, backoff.backoffs(), "one retry is enough once the server is back")
	require.Equal(t, []callRecord{
		{Method: "GetRun", Attempt: 1, Outcome: outcomeCanceled},
		{Method: "GetRun", Attempt: 2, Outcome: outcomeOK},
	}, faults.recordsFor("GetRun"))
}

func TestDisruption_GetRunFailsUnavailableWhenServerStaysDown(t *testing.T) {
	faults := newFaultController()
	server := startDisruptableAPIServer(t, "127.0.0.1:0", faults)
	policy := disruptionPolicy()
	backoff := immediateBackoff(t, policy.MaxAttempts)
	client, api := newDisruptionAPI(t, server.addr, policy, backoff.env())
	waitConnReady(t, client.Conn)
	server.stop(t)

	err := waitCall(t, runAsync(getRun(context.Background(), api, nil)))

	require.Equal(t, codes.Unavailable, status.Code(err), "the documented terminal result when the server stays down")
	require.Equal(t, policy.MaxAttempts-1, backoff.backoffs(), "every allowed attempt is used, then the read stops")
	require.Zero(t, faults.attemptsFor("GetRun"), "no attempt reached a server")
}

func TestDisruption_AcceptedReadNeverCompletesIsBoundedByAttempts(t *testing.T) {
	policy := disruptionPolicy()
	policy.AttemptTimeout = 200 * time.Millisecond
	blocked := blockRule(t, "GetRun", policy.MaxAttempts)
	faults := newFaultController(blocked)
	server := startDisruptableAPIServer(t, "127.0.0.1:0", faults)
	backoff := immediateBackoff(t, policy.MaxAttempts)
	client, api := newDisruptionAPI(t, server.addr, policy, backoff.env())
	waitConnReady(t, client.Conn)

	err := waitCall(t, runAsync(getRun(context.Background(), api, nil)))

	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	require.Equal(t, policy.MaxAttempts-1, backoff.backoffs(), "each attempt times out and is retried up to the limit")
	waitSignal(t, blocked.entered, "the server to accept the read")
	require.LessOrEqual(t, faults.attemptsFor("GetRun"), policy.MaxAttempts)
}

func TestDisruption_AcceptedReadNeverCompletesIsBoundedByTotalTimeout(t *testing.T) {
	policy := disruptionPolicy()
	policy.TotalTimeout = 200 * time.Millisecond
	blocked := blockRule(t, "GetRun", 1)
	faults := newFaultController(blocked)
	server := startDisruptableAPIServer(t, "127.0.0.1:0", faults)
	backoff := immediateBackoff(t, policy.MaxAttempts)
	client, api := newDisruptionAPI(t, server.addr, policy, backoff.env())
	waitConnReady(t, client.Conn)

	err := waitCall(t, runAsync(getRun(context.Background(), api, nil)))

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, backoff.backoffs(), "the spent time budget stops the read before it backs off")
	waitSignal(t, blocked.entered, "the server to accept the read")
	require.Equal(t, 1, faults.attemptsFor("GetRun"), "no attempt starts after the budget is spent")
}

func TestDisruption_AcceptedWriteNeverCompletesIsNotRetried(t *testing.T) {
	policy := disruptionPolicy()
	policy.WriteTimeout = 50 * time.Millisecond
	blocked := blockRule(t, "CreateTask", 2)
	faults := newFaultController(blocked)
	server := startDisruptableAPIServer(t, "127.0.0.1:0", faults)
	client, api := newDisruptionAPI(t, server.addr, policy, immediateBackoff(t, policy.MaxAttempts).env())
	waitConnReady(t, client.Conn)

	err := waitCall(t, runAsync(func() error {
		_, err := api.CreateTask(context.Background(), &gc.CreateTaskRequest{Task: &gc.PipelineTask{Name: "task"}})
		return err
	}))

	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	require.Contains(t, err.Error(), "may or may not have been committed")
	waitSignal(t, blocked.entered, "the server to accept the write")
	require.Equal(t, 1, faults.attemptsFor("CreateTask"), "a write is sent once and never retried")
}

func TestDisruption_DroppedWriteResponseIsNotRetried(t *testing.T) {
	faults := newFaultController(dropResponseRule("CreateTask", 1))
	server := startDisruptableAPIServer(t, "127.0.0.1:0", faults)
	policy := disruptionPolicy()
	client, api := newDisruptionAPI(t, server.addr, policy, immediateBackoff(t, policy.MaxAttempts).env())
	waitConnReady(t, client.Conn)

	err := waitCall(t, runAsync(func() error {
		_, err := api.CreateTask(context.Background(), &gc.CreateTaskRequest{Task: &gc.PipelineTask{Name: "task"}})
		return err
	}))

	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, 1, faults.attemptsFor("CreateTask"), "a write is sent once and never retried")
	require.Equal(t, []string{outcomeDropped}, faults.outcomesFor("CreateTask"), "the handler ran before the response was dropped")
}

func TestDisruption_CallerCancelDuringInFlightAttempt(t *testing.T) {
	blocked := blockRule(t, "GetRun", 1)
	faults := newFaultController(blocked)
	server := startDisruptableAPIServer(t, "127.0.0.1:0", faults)
	policy := disruptionPolicy()
	backoff := immediateBackoff(t, policy.MaxAttempts)
	client, api := newDisruptionAPI(t, server.addr, policy, backoff.env())
	waitConnReady(t, client.Conn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := runAsync(getRun(ctx, api, nil))
	waitSignal(t, blocked.entered, "the read to reach the API server")
	cancel()

	require.ErrorIs(t, waitCall(t, done), context.Canceled)
	require.Zero(t, backoff.backoffs(), "a canceled read is not retried")
	require.Eventually(t, func() bool {
		outcomes := faults.outcomesFor("GetRun")
		return len(outcomes) == 1 && outcomes[0] == outcomeCanceled
	}, signalTimeout, 10*time.Millisecond, "the server sees the call canceled")
}

func TestDisruption_CallerCancelDuringBackoff(t *testing.T) {
	faults := newFaultController(failRule("GetRun", codes.Unavailable, 1))
	server := startDisruptableAPIServer(t, "127.0.0.1:0", faults)
	policy := disruptionPolicy()
	backoff := newGatedBackoff(t, policy.MaxAttempts)
	client, api := newDisruptionAPI(t, server.addr, policy, backoff.env())
	waitConnReady(t, client.Conn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := runAsync(getRun(ctx, api, nil))
	waitSignal(t, backoff.entered, "the client to back off after UNAVAILABLE")
	cancel()

	require.ErrorIs(t, waitCall(t, done), context.Canceled)
	require.Equal(t, []string{outcomeInjected}, faults.outcomesFor("GetRun"), "no attempt after the caller canceled")
}
