// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type stalledLogSAR struct{ entered chan struct{} }

func (s stalledLogSAR) Create(ctx context.Context, _ *authzv1.SubjectAccessReview, _ metav1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	select {
	case s.entered <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestLogOverloadBeforeScopeLookup(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	sar := stalledLogSAR{entered: make(chan struct{})}
	clients.SubjectAccessReviewClientFake = sar
	manager := resource.NewLogResourceManager(clients, nil, clients.SubjectAccessReviewClient(), clients.Authenticators())
	manager.SetLogPoolBudget(16)
	server := NewRunLogServer(manager)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	read := func(ctx context.Context, id string, caller string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/log?archive_context=true", nil)
		req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+caller+"@google.com")
		req = mux.SetURLVars(req, map[string]string{RunKey: id, NodeKey: "pod-a"})
		rec := httptest.NewRecorder()
		server.ReadRunLog(rec, req)
		return rec
	}
	done := make(chan struct{}, 32)
	for i := range 32 {
		go func() {
			read(ctx, run.UUID, fmt.Sprintf("caller-%d", i/8))
			done <- struct{}{}
		}()
		select {
		case <-sar.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("request did not reach authorization")
		}
	}
	response := read(ctx, "missing", "z")
	cancel()
	for range 32 {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("authorization did not stop")
		}
	}
	require.Equal(t, http.StatusTooManyRequests, response.Code)
	require.NotEmpty(t, response.Header().Get("Retry-After"))
	require.Empty(t, response.Header().Get("X-KFP-Log-Source"))
	require.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
	// Once canceled, all slots should be available for normal scope lookups.
	require.Zero(t, server.admission.active)
	require.Equal(t, http.StatusForbidden, read(t.Context(), "missing", "z").Code)
}

func TestLogAdmissionReservesFiniteReads(t *testing.T) {
	gate := logAdmission{maxActive: maxActiveLogs, maxFollows: maxFollowingLogs}
	for range 16 {
		require.True(t, gate.acquire("follow"))
	}
	require.False(t, gate.acquire("follow"))
	for range 16 {
		require.True(t, gate.acquire("finite"))
	}
	require.False(t, gate.acquire("context"))
	for range 16 {
		gate.release("finite")
		gate.release("follow")
	}
	require.True(t, gate.acquire("context"))
	gate.release("context")
}

// The thin log manager must serve archive metadata without loading tasks.
func TestLogContextWithoutTaskHydration(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, false)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	manager := resource.NewLogResourceManager(clients, nil, nil, nil)
	_, err := clients.DB().Exec("ALTER TABLE tasks RENAME TO unavailable_tasks")
	require.NoError(t, err)
	scope, err := manager.GetRunLogArchiveContext(t.Context(), run.UUID, "pod-a")
	require.NoError(t, err)
	require.Equal(t, run.UUID, scope.RunID)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = manager.GetRunLogArchiveContext(ctx, run.UUID, "pod-a")
	require.Error(t, err)
}

type stalledResponseWriter struct {
	*httptest.ResponseRecorder
	expired chan struct{}
}

func (w *stalledResponseWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.After(time.Now()) {
		close(w.expired)
	}
	return nil
}

func TestInterruptLogWrites(t *testing.T) {
	for _, cancelFirst := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		w := &stalledResponseWriter{httptest.NewRecorder(), make(chan struct{})}
		stop := interruptResponseWrites(ctx, w)
		if cancelFirst {
			cancel()
		}
		stop()
		cancel()
		select {
		case <-w.expired:
			require.True(t, cancelFirst)
		default:
			require.False(t, cancelFirst)
		}
	}
}

type logLookupFixture struct {
	storage.RunStoreInterface
	lookup func(context.Context) (*model.Run, error)
}

func (s logLookupFixture) GetRunWithoutTasks(ctx context.Context, _ string) (*model.Run, error) {
	return s.lookup(ctx)
}

func TestLegacyLogLookupCancellation(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	for _, endpoint := range []string{"log", "context"} {
		t.Run(endpoint, func(t *testing.T) {
			clients, _, run := initWithOneTimeRun(t)
			defer clients.Close()
			run.Namespace = ""
			run.ImportedFrom = "source"
			clients.SetRunStore(logLookupFixture{clients.RunStore(), func(context.Context) (*model.Run, error) { return run, nil }})
			manager := resource.NewLogResourceManager(clients, nil, nil, nil)
			db := clients.DB()
			db.SetMaxOpenConns(1)
			conn, err := db.Conn(t.Context())
			require.NoError(t, err)
			defer conn.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := db.Stats().WaitCount
			done := make(chan error, 1)
			go func() {
				if endpoint == "context" {
					_, err := manager.GetRunLogArchiveContext(ctx, run.UUID, "pod-a")
					done <- err
				} else {
					done <- manager.ReadLog(ctx, run.UUID, "pod-a", false, io.Discard)
				}
			}()
			require.Eventually(t, func() bool { return db.Stats().WaitCount > before }, 5*time.Second, time.Millisecond)
			cancel()
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(time.Second):
				t.Fatal("legacy experiment query ignored cancellation")
			}
		})
	}
}

func TestLogExpiryBeforeFirstByte(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, false)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	clients.SetRunStore(logLookupFixture{clients.RunStore(), func(ctx context.Context) (*model.Run, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	server := NewRunLogServer(resource.NewLogResourceManager(clients, nil, nil, nil))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 50*time.Millisecond)
		defer cancel()
		req := mux.SetURLVars(r.WithContext(ctx), map[string]string{RunKey: run.UUID, NodeKey: "pod-a"})
		server.ReadRunLog(w, req)
	}))
	defer ts.Close()
	c := ts.Client()
	c.Timeout = 3 * time.Second
	res, err := c.Get(ts.URL)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusGatewayTimeout, res.StatusCode)
	require.Contains(t, string(body), "log read timed out")
	require.Empty(t, res.Header.Get("X-KFP-Log-Source"))
}

func TestLogTenantAndLookupHeadroom(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	second := *run
	second.Namespace, second.UUID, second.K8SName = "other", "other", "second"
	_, err := clients.RunStore().CreateRun(&second)
	require.NoError(t, err)
	wait := make(chan struct{}, 32)
	clients.SetRunStore(logLookupFixture{clients.RunStore(), func(ctx context.Context) (*model.Run, error) {
		wait <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	manager := resource.NewLogResourceManager(clients, nil, clients.SubjectAccessReviewClient(), clients.Authenticators())
	manager.SetLogPoolBudget(16)
	server := NewRunLogServer(manager)
	read := func(ctx context.Context, user, id string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/log?archive_context=true", nil)
		req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+user+"@google.com")
		req = mux.SetURLVars(req, map[string]string{RunKey: id, NodeKey: "pod-a"})
		rec := httptest.NewRecorder()
		server.ReadRunLog(rec, req)
		return rec
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{}, 8)
	for i := range 8 {
		go func() {
			read(ctx, fmt.Sprintf("caller-%d", i), run.UUID)
			done <- struct{}{}
		}()
		select {
		case <-wait:
		case <-time.After(time.Second):
			t.Fatal("lookup did not start")
		}
	}
	rejectedCtx, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	res := read(rejectedCtx, "other", second.UUID)
	cancel()
	for range 8 {
		<-done
	}
	require.Equal(t, http.StatusTooManyRequests, res.Code)
	require.Equal(t, "2", res.Header().Get("Retry-After"))
	require.Empty(t, res.Header().Get("X-KFP-Log-Source"))
	require.Zero(t, server.admission.active)
}

func TestRunLogCallerAndNamespaceShares(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	manager := resource.NewLogResourceManager(clients, nil, clients.SubjectAccessReviewClient(), clients.Authenticators())
	defer clients.Close()
	second := *run
	second.Namespace, second.UUID, second.K8SName = "other", "other", "second"
	_, err := clients.RunStore().CreateRun(&second)
	require.NoError(t, err)
	server := NewRunLogServer(manager)
	read := func(user, id string) int {
		req := httptest.NewRequest(http.MethodGet, "/log?archive_context=true", nil)
		req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+user)
		req = mux.SetURLVars(req, map[string]string{RunKey: id, NodeKey: "pod-a"})
		rec := httptest.NewRecorder()
		server.ReadRunLog(rec, req)
		return rec.Code
	}
	const caller = "user@google.com"
	for _, tc := range []struct {
		share *logShare
		key   string
		limit int
	}{
		{&server.admission.callers, caller, 8},
		{&server.admission.namespaces, run.Namespace, 16},
	} {
		var release []func()
		for i := range tc.limit {
			kind := "follow"
			if i >= tc.limit/2 {
				kind = "finite"
			}
			done, ok := tc.share.acquire(tc.key, kind, tc.limit)
			require.True(t, ok)
			release = append(release, done)
			if i == tc.limit/2-1 {
				_, ok := tc.share.acquire(tc.key, "follow", tc.limit)
				require.False(t, ok)
				require.Equal(t, http.StatusOK, read(caller, run.UUID))
			}
		}
		require.Equal(t, http.StatusTooManyRequests, read(caller, run.UUID))
		require.Equal(t, http.StatusOK, read("other@google.com", second.UUID))
		for _, done := range release {
			done()
		}
		require.Equal(t, http.StatusOK, read(caller, run.UUID))
		require.Empty(t, tc.share.used)
	}
}

type stalledLogTokenReview struct{ entered chan struct{} }

func (s stalledLogTokenReview) Create(ctx context.Context, _ *authv1.TokenReview, _ metav1.CreateOptions) (*authv1.TokenReview, error) {
	s.entered <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestLogTokenReviewHeadroom(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	tokens := stalledLogTokenReview{entered: make(chan struct{}, 9)}
	authenticators := []auth.Authenticator{
		auth.NewHTTPHeaderAuthenticator(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix),
		auth.NewTokenReviewAuthenticator(common.AuthorizationBearerTokenHeader, common.AuthorizationBearerTokenPrefix, []string{common.GetTokenReviewAudience()}, tokens),
	}
	server := NewRunLogServer(resource.NewLogResourceManager(clients, nil, clients.SubjectAccessReviewClient(), authenticators))
	read := func(ctx context.Context, header bool) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/log?archive_context=true", nil)
		req.Header.Set(common.AuthorizationBearerTokenHeader, common.AuthorizationBearerTokenPrefix+"fixture")
		if header {
			req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
		}
		rec := httptest.NewRecorder()
		server.ReadRunLog(rec, mux.SetURLVars(req, map[string]string{RunKey: run.UUID, NodeKey: "pod-a"}))
		return rec
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{}, 8)
	for range 8 {
		go func() { read(ctx, false); done <- struct{}{} }()
		select {
		case <-tokens.entered:
		case <-time.After(time.Second):
			t.Fatal("token review did not start")
		}
	}
	limited, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	rejected := read(limited, false)
	for _, identity := range []string{"", "malformed"} {
		req := httptest.NewRequestWithContext(limited, http.MethodGet, "/log?archive_context=true", nil)
		if identity != "" {
			req.Header.Set(common.GoogleIAPUserIdentityHeader, identity)
		}
		rec := httptest.NewRecorder()
		server.ReadRunLog(rec, mux.SetURLVars(req, map[string]string{RunKey: run.UUID, NodeKey: "pod-a"}))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, "Bearer", rec.Header().Get("WWW-Authenticate"))
		assert.Empty(t, rec.Header().Get("Retry-After"))
	}
	accepted := read(t.Context(), true)
	cancel()
	for range 8 {
		<-done
	}
	require.Equal(t, http.StatusTooManyRequests, rejected.Code)
	require.Equal(t, "2", rejected.Header().Get("Retry-After"))
	require.Empty(t, tokens.entered)
	require.Equal(t, http.StatusOK, accepted.Code)
	require.Zero(t, server.admission.active)
}

func TestLogAdmissionSettings(t *testing.T) {
	for _, tc := range []struct {
		active, follow         string
		wantActive, wantFollow int
	}{
		{"", "", 32, 16}, {"40", "", 40, 20}, {"", "8", 32, 8}, {"5", "2", 5, 2},
		{"-1", "", 0, 0}, {"1", "", 0, 0}, {"8", "8", 0, 0}, {"bad", "2", 0, 0}, {"5", "0", 0, 0},
	} {
		config := viper.New()
		if tc.active != "" {
			config.Set("KFP_LOG_MAX_ACTIVE", tc.active)
		}
		if tc.follow != "" {
			config.Set("KFP_LOG_MAX_FOLLOW", tc.follow)
		}
		s := NewRunLogServer(nil)
		err := s.ConfigureAdmission(config)
		if tc.wantActive == 0 {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tc.wantActive, s.admission.maxActive)
		require.Equal(t, tc.wantFollow, s.admission.maxFollows)
	}
}

func TestLogReadOverloadAndMetrics(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, false)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clients, _, run := initWithOneTimeRun(t)
	defer clients.Close()
	entered := make(chan struct{}, 1)
	clients.SetRunStore(logLookupFixture{clients.RunStore(), func(ctx context.Context) (*model.Run, error) {
		select {
		case entered <- struct{}{}:
		case <-ctx.Done():
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	manager := resource.NewLogResourceManager(clients, nil, nil, nil)
	manager.SetLogPoolBudget(2)
	s := NewRunLogServer(manager)
	config := viper.New()
	config.Set("KFP_LOG_MAX_FOLLOW", 1)
	require.NoError(t, s.ConfigureAdmission(config))
	read := func(ctx context.Context, follow bool) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/log?follow=%t", follow), nil)
		rec := httptest.NewRecorder()
		s.ReadRunLog(rec, mux.SetURLVars(req, map[string]string{RunKey: run.UUID, NodeKey: "pod-a"}))
		return rec
	}
	snapshot := func(metric prometheus.Metric) *dto.Metric {
		m := &dto.Metric{}
		require.NoError(t, metric.Write(m))
		return m
	}
	active := logActive.WithLabelValues("finite")
	rejected := logRejected.WithLabelValues("follow")
	canceled := logCanceled.WithLabelValues("finite")
	duration := logDuration.WithLabelValues("finite").(prometheus.Metric)
	baseline := snapshot(active).GetGauge().GetValue()
	rejectedBefore := snapshot(rejected).GetCounter().GetValue()
	canceledBefore := snapshot(canceled).GetCounter().GetValue()
	durationBefore := snapshot(duration).GetHistogram().GetSampleCount()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { read(ctx, false); close(done) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("lookup did not start")
	}
	require.Equal(t, baseline+1, snapshot(active).GetGauge().GetValue())
	limited, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	for _, follow := range []bool{false, true} {
		response := read(limited, follow)
		require.Equal(t, http.StatusTooManyRequests, response.Code)
		require.Equal(t, "2", response.Header().Get("Retry-After"))
	}
	cancel()
	<-done
	require.Equal(t, baseline, snapshot(active).GetGauge().GetValue())
	require.Equal(t, canceledBefore+1, snapshot(canceled).GetCounter().GetValue())
	require.Equal(t, durationBefore+2, snapshot(duration).GetHistogram().GetSampleCount())
	require.True(t, s.admission.acquire("follow"))
	defer s.admission.release("follow")
	require.Equal(t, http.StatusTooManyRequests, read(limited, true).Code)
	require.Equal(t, rejectedBefore+2, snapshot(rejected).GetCounter().GetValue())

	first := logFirstByte.WithLabelValues("finite").(prometheus.Metric)
	size := logBytes.WithLabelValues("finite")
	firstBefore := snapshot(first).GetHistogram().GetSampleCount()
	bytesBefore := snapshot(size).GetCounter().GetValue()
	writer := runLogResponseWriter{ResponseWriter: httptest.NewRecorder(), ctx: t.Context(), kind: "finite", started: time.Now()}
	for range 2 {
		_, err := writer.Write([]byte("log"))
		require.NoError(t, err)
	}
	writer.stop()
	require.Equal(t, firstBefore+1, snapshot(first).GetHistogram().GetSampleCount())
	require.Equal(t, bytesBefore+6, snapshot(size).GetCounter().GetValue())
}

func TestRunLogPoolExhaustion(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })

	for _, tc := range []struct {
		name  string
		query string
	}{
		{name: "finite", query: ""},
		{name: "context", query: "?archive_context=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clients, _, run := initWithOneTimeRun(t)
			defer clients.Close()

			db := clients.DB()
			db.SetMaxOpenConns(1)
			manager := resource.NewLogResourceManager(clients, nil, clients.SubjectAccessReviewClient(), clients.Authenticators())
			manager.SetLogPoolBudget(1)
			server := NewRunLogServer(manager)

			var readerCalls atomic.Int32
			if tc.name == "finite" {
				server.ReadFrom(func(_ context.Context, _, _ string, _ bool, dst io.Writer) error {
					readerCalls.Add(1)
					_, err := io.WriteString(dst, "recovered log")
					return err
				})
			}

			var requestTimeout atomic.Int64
			requestTimeout.Store(int64(5 * time.Second))
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx, cancel := context.WithTimeout(r.Context(), time.Duration(requestTimeout.Load()))
				defer cancel()
				req := mux.SetURLVars(r.WithContext(ctx), map[string]string{RunKey: run.UUID, NodeKey: "pod-a"})
				server.ReadRunLog(w, req)
			}))
			defer ts.Close()

			doRequest := func(ctx context.Context, caller string) (*http.Response, string, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+tc.query, nil)
				if err != nil {
					return nil, "", err
				}
				req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+caller)
				res, err := ts.Client().Do(req)
				if err != nil {
					return nil, "", err
				}
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				return res, string(body), err
			}
			assertNoLeakOrFallback := func(res *http.Response, body string) {
				t.Helper()
				require.Empty(t, res.Header.Get("X-KFP-Log-Source"))
				require.Equal(t, "private, no-store", res.Header.Get("Cache-Control"))
				lower := strings.ToLower(body)
				for _, leaked := range []string{"sql", "sqlite", "mysql", "database", "run_details", "deadline exceeded", "connection"} {
					assert.NotContains(t, lower, leaked)
				}
				assert.Zero(t, readerCalls.Load())
			}

			// Hold the only SQL pool connection open so run-context lookups block.
			conn, err := db.Conn(t.Context())
			require.NoError(t, err)
			held := true
			defer func() {
				if held {
					_ = conn.Close()
				}
			}()

			// 1 & 2: Admitted lookup expires with 504 while a concurrent request is rejected with 429.
			requestTimeout.Store(int64(500 * time.Millisecond))
			waitBefore := db.Stats().WaitCount
			type httpOutcome struct {
				res  *http.Response
				body string
				err  error
			}
			timedOutCh := make(chan httpOutcome, 1)
			go func() {
				res, body, err := doRequest(t.Context(), "caller-timeout@google.com")
				timedOutCh <- httpOutcome{res: res, body: body, err: err}
			}()
			require.Eventually(t, func() bool { return db.Stats().WaitCount > waitBefore }, 5*time.Second, time.Millisecond)

			rejectedRes, rejectedBody, err := doRequest(t.Context(), "caller-rejected@google.com")
			require.NoError(t, err)
			require.Equal(t, http.StatusTooManyRequests, rejectedRes.StatusCode)
			require.NotEmpty(t, rejectedRes.Header.Get("Retry-After"))
			assertNoLeakOrFallback(rejectedRes, rejectedBody)

			timedOut := <-timedOutCh
			require.NoError(t, timedOut.err)
			require.Equal(t, http.StatusGatewayTimeout, timedOut.res.StatusCode)
			require.Contains(t, timedOut.body, "log read timed out")
			assertNoLeakOrFallback(timedOut.res, timedOut.body)
			require.Eventually(t, func() bool {
				server.admission.mu.Lock()
				defer server.admission.mu.Unlock()
				return server.admission.active == 0
			}, 5*time.Second, time.Millisecond)

			// 3 & 4: Cancel a blocked request, confirm its slot is released, then release the connection and recover.
			requestTimeout.Store(int64(5 * time.Second))
			waitBeforeCancel := db.Stats().WaitCount
			cancelCtx, cancelReq := context.WithCancel(t.Context())
			canceledDone := make(chan error, 1)
			go func() {
				_, _, err := doRequest(cancelCtx, "caller-cancel@google.com")
				canceledDone <- err
			}()
			require.Eventually(t, func() bool { return db.Stats().WaitCount > waitBeforeCancel }, 5*time.Second, time.Millisecond)
			cancelReq()
			select {
			case err := <-canceledDone:
				require.Error(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("canceled request did not return")
			}
			require.Eventually(t, func() bool {
				server.admission.mu.Lock()
				defer server.admission.mu.Unlock()
				return server.admission.active == 0
			}, 5*time.Second, time.Millisecond)

			require.NoError(t, conn.Close())
			held = false

			recoveredRes, recoveredBody, err := doRequest(t.Context(), "caller-recover@google.com")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, recoveredRes.StatusCode)
			require.Empty(t, recoveredRes.Header.Get("X-KFP-Log-Source"))
			if tc.name == "finite" {
				require.Equal(t, "recovered log", recoveredBody)
				require.Equal(t, int32(1), readerCalls.Load())
			} else {
				require.Contains(t, recoveredBody, run.UUID)
			}
			require.Zero(t, server.admission.active)
		})
	}
}
