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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/rest/fake"
	"k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestControllerCacheSkipsRecoveryWithoutRequestScope(t *testing.T) {
	// A custom lister/watcher can return before sending any HTTP request.
	// No recovery request is safe when the effective scope is unknown.
	listErr := errors.New(depthError)
	events := watch.NewRaceFreeFake()
	defer events.Stop()
	lw := resource{}.wrap(&cache.ListWatch{
		ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
			return nil, listErr
		},
		WatchFuncWithContext: func(context.Context, metav1.ListOptions) (watch.Interface, error) {
			return events, nil
		},
	})
	_, err := lw.ListWithContext(t.Context(), metav1.ListOptions{})
	require.ErrorIs(t, err, listErr)
	stream, err := lw.WatchWithContext(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Same(t, events, stream)
}

func TestControllerCacheListRecovery(t *testing.T) {
	t.Run("single namespace", func(t *testing.T) {
		checkCacheRecovery(t, ctrlcache.Options{
			DefaultNamespaces: map[string]ctrlcache.Config{"tenant-b": {}},
		}, "/apis/apps/v1/namespaces/tenant-b/deployments", "", "")
	})
	t.Run("all namespaces", func(t *testing.T) {
		checkCacheRecovery(t, ctrlcache.Options{}, "/apis/apps/v1/deployments", "", "")
	})
}

func TestControllerCacheRecoveryPreservesSelectors(t *testing.T) {
	const endpoint = "/apis/apps/v1/namespaces/tenant-b/deployments"
	team := labels.SelectorFromSet(labels.Set{"team": "b"})
	job := fields.OneTermEqualSelector("metadata.name", "job")
	t.Run("namespace and default selectors", func(t *testing.T) {
		checkCacheRecovery(t, ctrlcache.Options{
			DefaultNamespaces:    map[string]ctrlcache.Config{"tenant-b": {FieldSelector: job}},
			DefaultLabelSelector: team,
		}, endpoint, "team=b", "metadata.name=job")
	})
	t.Run("object overrides and shared client", func(t *testing.T) {
		checkCacheRecovery(t, ctrlcache.Options{
			HTTPClient:           &http.Client{},
			DefaultLabelSelector: labels.SelectorFromSet(labels.Set{"team": "other"}),
			DefaultFieldSelector: fields.OneTermEqualSelector("metadata.name", "other"),
			ByObject: map[client.Object]ctrlcache.ByObject{
				&appsv1.Deployment{}: {Namespaces: map[string]ctrlcache.Config{"tenant-b": {}}, Label: team, Field: job},
			},
		}, endpoint, "team=b", "metadata.name=job")
	})
	t.Run("namespace selected by field", func(t *testing.T) {
		checkCacheRecovery(t, ctrlcache.Options{
			DefaultFieldSelector: fields.OneTermEqualSelector("metadata.namespace", "tenant-b"),
		}, endpoint, "", "metadata.namespace=tenant-b")
	})
}

// Use the real controller-runtime cache so its private ListOptions copy,
// selector precedence and namespace selection are part of the test.
func checkCacheRecovery(t *testing.T, options ctrlcache.Options, endpoint, label, field string) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	gvk := appsv1.SchemeGroupVersion.WithKind("Deployment")
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gvk.GroupVersion()})
	mapper.Add(gvk, meta.RESTScopeNamespace)
	mapper.Add(appsv1.SchemeGroupVersion.WithKind("DeploymentList"), meta.RESTScopeNamespace)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var lists atomic.Int32
	deleteJob := make(chan struct{})
	replayed := make(chan struct{}, 1)
	transport := fake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}}
		query := req.URL.Query()
		assert.Equal(t, endpoint, req.URL.Path)
		assert.Equal(t, label, query.Get("labelSelector"), "request %s", req.URL)
		assert.Equal(t, field, query.Get("fieldSelector"), "request %s", req.URL)
		switch {
		case query.Get("sendInitialEvents") == "true":
			resp.StatusCode = http.StatusBadRequest
			resp.Body = io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"BadRequest","code":400}`))
		case query.Get("watch") != "true":
			// Fail the normal list once, then serve the fallback page.
			if lists.Add(1) == 1 {
				return nil, errors.New(depthError)
			}
			resp.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"apps/v1","kind":"DeploymentList","metadata":{"resourceVersion":"10"},"items":[{"metadata":{"name":"job","namespace":"tenant-b","uid":"uid-1","resourceVersion":"9","labels":{"team":"b"}}}]}`))
		case strings.Contains(req.Header.Get("Accept"), "PartialObjectMetadata"):
			assert.Equal(t, "10", query.Get("resourceVersion"))
			select {
			case <-deleteJob:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			resp.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(metadataFrame, "DELETED", "11")))
		case query.Get("resourceVersion") == "10":
			// End the full watch without a frame to trigger metadata recovery.
			resp.Body = http.NoBody
		default:
			assert.Equal(t, "11", query.Get("resourceVersion"))
			select {
			case replayed <- struct{}{}:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return resp, nil
	}).Transport
	cfg := &rest.Config{Host: "https://example.invalid", Transport: transport, QPS: -1}
	resources := map[schema.GroupVersionKind]string{gvk: "deployments"}
	options.Scheme, options.Mapper = scheme, mapper
	if options.HTTPClient != nil {
		options.HTTPClient.Transport = transport
		cfg.Transport = fake.CreateHTTPClient(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("cache did not use the supplied HTTP client")
		}).Transport
	}
	controllerCache, err := NewCacheFunc(resources)(cfg, options)
	require.NoError(t, err)
	if options.HTTPClient != nil {
		require.IsType(t, transport, options.HTTPClient.Transport, "cache mutated the manager's HTTP client")
	}
	_, err = controllerCache.GetInformer(ctx, &appsv1.Deployment{})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- controllerCache.Start(ctx) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	require.True(t, controllerCache.WaitForCacheSync(ctx))
	var page appsv1.DeploymentList
	require.NoError(t, controllerCache.List(ctx, &page, client.InNamespace("tenant-b")))
	require.Len(t, page.Items, 1)
	require.Equal(t, "job", page.Items[0].Name)
	close(deleteJob)
	select {
	case <-replayed:
	case <-ctx.Done():
		t.Fatal("cache did not resume after metadata replay")
	}
	require.Equal(t, int32(2), lists.Load())
	require.Eventually(t, func() bool {
		var remaining appsv1.DeploymentList
		return controllerCache.List(ctx, &remaining) == nil && len(remaining.Items) == 0
	}, 5*time.Second, 10*time.Millisecond)
}
