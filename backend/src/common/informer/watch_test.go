// Copyright 2027 The Kubeflow Authors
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

package informer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
)

func nextEvent(t *testing.T, w watch.Interface) watch.Event {
	t.Helper()
	select {
	case e, ok := <-w.ResultChan():
		require.True(t, ok, "watch ended before the event was delivered")
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event")
	}
	return watch.Event{}
}

const metadataFrame = `{"type":"%s","object":{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata","metadata":{"namespace":"tenant-b","name":"job","uid":"uid-1","resourceVersion":"%s"}}}`

func TestWatchWithProgressClosesNormally(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected recovery request after progress: %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	clients, err := newClients(&rest.Config{Host: server.URL})
	require.NoError(t, err)
	target := resource{clients: clients, gvr: testGVR, object: &appsv1.Deployment{}}
	original := watch.NewRaceFreeFake()
	original.Add(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "9"}})
	original.Stop()
	w := target.guard(t.Context(), metav1.ListOptions{ResourceVersion: "8"}, original)
	defer w.Stop()
	event := nextEvent(t, w)
	require.Equal(t, watch.Added, event.Type)
	// Consumers own an event as soon as they receive it.
	event.Object.(*appsv1.Deployment).ResourceVersion = "8"
	select {
	case _, ok := <-w.ResultChan():
		require.False(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("completed watch did not close")
	}
}

func TestWatchRecovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		initial  bool
		first    string
		expectRV string
	}{
		{name: "empty", expectRV: "8"},
		{name: "after initial bookmark", initial: true, first: `{"type":"BOOKMARK","object":{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"resourceVersion":"8","annotations":{"k8s.io/initial-events-end":"true"}}}}`, expectRV: "8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			const collection = "/apis/apps/v1/namespaces/tenant-b/deployments"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == collection+"/job" {
					reads.Add(1)
					_, _ = io.WriteString(w, `{"kind":"Deployment","apiVersion":"apps/v1","metadata":{"namespace":"tenant-b","name":"job","uid":"uid-1","resourceVersion":"9"},"spec":{"replicas":2}}`)
					return
				}
				assert.Equal(t, collection, r.URL.Path)
				assert.Equal(t, "true", r.URL.Query().Get("watch"))
				assert.Equal(t, "team=b", r.URL.Query().Get("labelSelector"))
				if !strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadata") {
					_, _ = io.WriteString(w, tc.first)
					return
				}
				assert.Empty(t, r.URL.Query().Get("sendInitialEvents"))
				assert.Empty(t, r.URL.Query().Get("resourceVersionMatch"))
				assert.Equal(t, tc.expectRV, r.URL.Query().Get("resourceVersion"))
				_, _ = fmt.Fprintf(w, metadataFrame, watch.Modified, "9")
			}))
			defer server.Close()
			client, err := NewDynamicClient(&rest.Config{Host: server.URL})
			require.NoError(t, err)
			opts := metav1.ListOptions{ResourceVersion: "8", AllowWatchBookmarks: true, LabelSelector: "team=b"}
			if tc.initial {
				opts.ResourceVersion = ""
				opts.SendInitialEvents = &tc.initial
				opts.ResourceVersionMatch = metav1.ResourceVersionMatchNotOlderThan
			}
			w, err := client.Resource(testGVR).Namespace("tenant-b").Watch(t.Context(), opts)
			require.NoError(t, err)
			defer w.Stop()
			if tc.initial {
				require.Equal(t, watch.Bookmark, nextEvent(t, w).Type)
			}
			e := nextEvent(t, w)
			require.Equal(t, watch.Modified, e.Type, "%v", e.Object)
			obj := e.Object.(*unstructured.Unstructured)
			assert.Equal(t, "9", obj.GetResourceVersion())
			replicas, ok, err := unstructured.NestedInt64(obj.Object, "spec", "replicas")
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, int64(2), replicas)
			assert.Equal(t, int32(1), reads.Load())
		})
	}
}

func TestWatchRecoveryDoesNotSkipChanges(t *testing.T) {
	for _, mode := range []string{"updated", "recreated", "deleted"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Query().Get("watch") == "true" {
					assert.Equal(t, "23", r.URL.Query().Get("resourceVersion"))
					_, _ = fmt.Fprintf(w, metadataFrame+"\n"+metadataFrame, watch.Added, "24", watch.Deleted, "25")
					return
				}
				assert.Equal(t, "/apis/apps/v1/namespaces/tenant-b/deployments/job", r.URL.Path)
				if mode == "deleted" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				uid := "uid-1"
				if mode == "recreated" {
					uid = "uid-2"
				}
				_, _ = fmt.Fprintf(w, `{"metadata":{"namespace":"tenant-b","name":"job","uid":"%s","resourceVersion":"26"}}`, uid)
			}))
			defer server.Close()
			clients, err := newClients(&rest.Config{Host: server.URL})
			require.NoError(t, err)
			target := resource{clients: clients, gvr: testGVR, object: &appsv1.Deployment{}}
			original := watch.NewRaceFreeFake()
			original.Modify(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "23"}})
			original.Error(apierrors.NewClientErrorReporter(500, "GET", "ClientWatchDecoding").AsObject(errors.New(depthError)))
			w := target.guard(t.Context(), metav1.ListOptions{ResourceVersion: "22"}, original)
			defer w.Stop()
			for i, kind := range []watch.EventType{watch.Modified, watch.Bookmark, watch.Deleted} {
				event := nextEvent(t, w)
				require.Equal(t, kind, event.Type, "%v", event.Object)
				obj := event.Object.(*appsv1.Deployment)
				assert.Equal(t, fmt.Sprint(23+i), obj.ResourceVersion)
				if kind == watch.Deleted {
					assert.Equal(t, "tenant-b/job", obj.Namespace+"/"+obj.Name)
					assert.Equal(t, "uid-1", string(obj.UID))
				}
			}
		})
	}
}

func TestWatchStopCancelsRecovery(t *testing.T) {
	reading := make(chan struct{})
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "true" {
			_, _ = fmt.Fprintf(w, metadataFrame, watch.Modified, "12")
			return
		}
		close(reading)
		<-r.Context().Done()
		close(done)
	}))
	defer server.Close()
	defer server.CloseClientConnections()
	clients, err := newClients(&rest.Config{Host: server.URL})
	require.NoError(t, err)
	target := resource{clients: clients, gvr: testGVR, object: &appsv1.Deployment{}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w := target.guard(ctx, metav1.ListOptions{ResourceVersion: "11"}, watch.NewEmptyWatch())
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("recovery did not read object")
	}
	w.Stop()
	w.Stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("GET was not canceled")
	}
	_, open := <-w.ResultChan()
	assert.False(t, open)
}

func TestWatchPreservesServerErrors(t *testing.T) {
	w := watch.NewRaceFreeFake()
	expired := apierrors.NewResourceExpired("expired")
	w.Error(&expired.ErrStatus)
	r := resource{}
	guarded := r.guard(t.Context(), metav1.ListOptions{ResourceVersion: "3"}, w)
	defer guarded.Stop()
	event := nextEvent(t, guarded)
	require.Equal(t, watch.Error, event.Type)
	require.True(t, apierrors.IsResourceExpired(apierrors.FromObject(event.Object)))
}
