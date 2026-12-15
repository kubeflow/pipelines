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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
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
	server := NewRunLogServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	read := func(ctx context.Context, id string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/log?archive_context=true", nil)
		req.Header.Set(common.GoogleIAPUserIdentityHeader, common.GoogleIAPUserIdentityPrefix+"user@google.com")
		req = mux.SetURLVars(req, map[string]string{RunKey: id, NodeKey: "pod-a"})
		rec := httptest.NewRecorder()
		server.ReadRunLog(rec, req)
		return rec
	}
	done := make(chan struct{}, 32)
	for range 32 {
		go func() {
			read(ctx, run.UUID)
			done <- struct{}{}
		}()
		select {
		case <-sar.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("request did not reach authorization")
		}
	}
	response := read(ctx, "missing")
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
	require.Equal(t, http.StatusForbidden, read(t.Context(), "missing").Code)
}

func TestLogAdmissionReservesFiniteReads(t *testing.T) {
	var gate logAdmission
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

type stalledLogWriter struct {
	*httptest.ResponseRecorder
	expired chan struct{}
}

func (w *stalledLogWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.After(time.Now()) {
		close(w.expired)
	}
	return nil
}

func TestInterruptLogWrites(t *testing.T) {
	for _, cancelFirst := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		w := &stalledLogWriter{httptest.NewRecorder(), make(chan struct{})}
		stop := interruptLogWrites(ctx, w)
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
