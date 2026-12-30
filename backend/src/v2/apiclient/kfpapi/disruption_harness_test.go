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

// Disruption harness for the runtime API client. A gRPC server interceptor
// injects faults, and channels decide when blocked calls proceed and when
// backoff ends, so tests assert status codes, attempt counts and recorded
// phases rather than elapsed time. Records hold the RPC name, attempt number
// and outcome only, never request or response payloads.

import (
	"context"
	"net"
	"path"
	"sync"
	"testing"
	"time"

	gc "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
)

// signalTimeout only stops a broken test from hanging; no assertion depends on it.
const signalTimeout = 10 * time.Second

type faultKind int

const (
	// faultFail returns code without calling the handler.
	faultFail faultKind = iota
	// faultBlock holds the call until release is closed or the caller gives up.
	faultBlock
	// faultDropResponse runs the handler, so the write commits, and then
	// returns Unavailable in place of its response.
	faultDropResponse
)

// Recorded outcomes of a call that reached the server.
const (
	outcomeOK       = "ok"
	outcomeError    = "error"
	outcomeInjected = "injected"
	outcomeCanceled = "canceled-while-blocked"
	outcomeDropped  = "committed-response-dropped"
)

type faultRule struct {
	method  string // RPC name, for example "GetRun"
	kind    faultKind
	code    codes.Code    // faultFail only
	times   int           // matching calls left to affect
	entered chan struct{} // faultBlock: receives once per blocked call
	release chan struct{} // faultBlock: close to let blocked calls proceed
}

func failRule(method string, code codes.Code, times int) *faultRule {
	return &faultRule{method: method, kind: faultFail, code: code, times: times}
}

func dropResponseRule(method string, times int) *faultRule {
	return &faultRule{method: method, kind: faultDropResponse, times: times}
}

func blockRule(t *testing.T, method string, times int) *faultRule {
	rule := &faultRule{
		method:  method,
		kind:    faultBlock,
		times:   times,
		entered: make(chan struct{}, times),
		release: make(chan struct{}),
	}
	t.Cleanup(func() { close(rule.release) })
	return rule
}

type callRecord struct {
	Method  string
	Attempt int
	Outcome string
}

// faultController injects faults and records every call that reaches a
// server. Share one controller across server restarts to keep counting.
type faultController struct {
	mu       sync.Mutex
	rules    []*faultRule
	attempts map[string]int
	records  []callRecord
}

func newFaultController(rules ...*faultRule) *faultController {
	return &faultController{rules: rules, attempts: map[string]int{}}
}

func (f *faultController) intercept(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	method := path.Base(info.FullMethod)
	f.mu.Lock()
	f.attempts[method]++
	attempt := f.attempts[method]
	var rule *faultRule
	for _, candidate := range f.rules {
		if candidate.method == method && candidate.times > 0 {
			candidate.times--
			rule = candidate
			break
		}
	}
	f.mu.Unlock()

	if rule != nil && rule.kind == faultFail {
		f.record(method, attempt, outcomeInjected)
		return nil, status.Error(rule.code, "injected fault")
	}
	if rule != nil && rule.kind == faultBlock {
		rule.entered <- struct{}{}
		select {
		case <-rule.release:
		case <-ctx.Done():
			f.record(method, attempt, outcomeCanceled)
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	resp, err := handler(ctx, req)
	if rule != nil && rule.kind == faultDropResponse && err == nil {
		f.record(method, attempt, outcomeDropped)
		return nil, status.Error(codes.Unavailable, "injected fault")
	}
	outcome := outcomeOK
	if err != nil {
		outcome = outcomeError
	}
	f.record(method, attempt, outcome)
	return resp, err
}

func (f *faultController) record(method string, attempt int, outcome string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records = append(f.records, callRecord{Method: method, Attempt: attempt, Outcome: outcome})
}

func (f *faultController) attemptsFor(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts[method]
}

func (f *faultController) recordsFor(method string) []callRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	var records []callRecord
	for _, r := range f.records {
		if r.Method == method {
			records = append(records, r)
		}
	}
	return records
}

func (f *faultController) outcomesFor(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var outcomes []string
	for _, r := range f.records {
		if r.Method == method {
			outcomes = append(outcomes, r.Outcome)
		}
	}
	return outcomes
}

// disruptionRunServer answers the runtime RPCs the scenarios use; faults come
// from the interceptor.
type disruptionRunServer struct {
	gc.UnimplementedRunServiceServer
}

func (disruptionRunServer) GetRun(_ context.Context, req *gc.GetRunRequest) (*gc.Run, error) {
	return &gc.Run{RunId: req.GetRunId()}, nil
}

func (disruptionRunServer) CreateTask(_ context.Context, req *gc.CreateTaskRequest) (*gc.PipelineTask, error) {
	return req.GetTask(), nil
}

// disruptableAPIServer is one API server instance. Starting another instance
// on the same address simulates an API server restart.
type disruptableAPIServer struct {
	addr      string
	server    *grpc.Server
	serveDone chan struct{}
}

func startDisruptableAPIServer(t *testing.T, addr string, faults *faultController) *disruptableAPIServer {
	t.Helper()
	return startAPIServer(t, addr, faults, func(s *grpc.Server) {
		gc.RegisterRunServiceServer(s, disruptionRunServer{})
	})
}

// startAPIServer serves whatever register installs behind the fault interceptor.
func startAPIServer(t *testing.T, addr string, faults *faultController, register func(*grpc.Server)) *disruptableAPIServer {
	t.Helper()
	listener, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	instance := &disruptableAPIServer{
		addr:      listener.Addr().String(),
		server:    grpc.NewServer(grpc.UnaryInterceptor(faults.intercept), grpc.WaitForHandlers(true)),
		serveDone: make(chan struct{}),
	}
	register(instance.server)
	go func() {
		defer close(instance.serveDone)
		_ = instance.server.Serve(listener)
	}()
	t.Cleanup(func() { instance.stop(t) })
	return instance
}

// stop closes the listener and every connection, cancels in-flight calls, and
// waits until their handlers and Serve have returned. Calling it twice is safe.
func (s *disruptableAPIServer) stop(t *testing.T) {
	t.Helper()
	s.server.Stop()
	waitSignal(t, s.serveDone, "API server to stop serving")
}

// newDisruptionAPI connects the real runtime client to addr. Short reconnect
// backoff lets a restarted server become reachable quickly without sleeping.
func newDisruptionAPI(t *testing.T, addr string, policy RetryPolicy, env retryEnv) (*apiclient.Client, API) {
	t.Helper()
	client, err := apiclient.New(&apiclient.Config{
		Endpoint:          addr,
		BackoffBaseDelay:  "10ms",
		BackoffMaxDelay:   "50ms",
		MinConnectTimeout: "1s",
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client, newWithRetryEnv(client, policy, env)
}

// gatedBackoff replaces the retry delay with a gate. Each backoff signals
// entered and then waits for proceed or for the overall context to end.
type gatedBackoff struct {
	mu       sync.Mutex
	count    int
	entered  chan struct{}
	proceed  chan struct{}
	openOnce sync.Once
}

func newGatedBackoff(t *testing.T, maxAttempts int) *gatedBackoff {
	g := &gatedBackoff{entered: make(chan struct{}, maxAttempts), proceed: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

// immediateBackoff ends every backoff at once and only counts them.
func immediateBackoff(t *testing.T, maxAttempts int) *gatedBackoff {
	g := newGatedBackoff(t, maxAttempts)
	g.open()
	return g
}

// open lets current and future backoffs end; calling it again is a no-op.
func (g *gatedBackoff) open() {
	g.openOnce.Do(func() { close(g.proceed) })
}

func (g *gatedBackoff) env() retryEnv {
	return retryEnv{
		jitter: func(time.Duration) time.Duration { return 0 },
		sleep: func(ctx context.Context, _ time.Duration) error {
			g.mu.Lock()
			g.count++
			g.mu.Unlock()
			// Never block here: extra backoffs show up in backoffs().
			select {
			case g.entered <- struct{}{}:
			default:
			}
			select {
			case <-g.proceed:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
}

func (g *gatedBackoff) backoffs() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.count
}

// disruptionPolicy keeps every timeout well past signalTimeout, so only an
// injected fault, a cancellation or an explicit short timeout in a test ends a
// call. Tests wait for calls with waitCall, so a client that ignored those
// would hang past the guard and fail.
func disruptionPolicy() RetryPolicy {
	return RetryPolicy{
		AttemptTimeout: time.Minute,
		TotalTimeout:   2 * time.Minute,
		MaxAttempts:    3,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     time.Millisecond,
		WriteTimeout:   time.Minute,
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(signalTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// waitConnReady blocks on connection state changes until conn is ready, so
// connection setup never consumes a test's attempt or caller deadline.
func waitConnReady(t *testing.T, conn *grpc.ClientConn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), signalTimeout)
	defer cancel()
	conn.Connect()
	for state := conn.GetState(); state != connectivity.Ready; state = conn.GetState() {
		require.Truef(t, conn.WaitForStateChange(ctx, state), "connection never became ready; last state %s", state)
	}
}
