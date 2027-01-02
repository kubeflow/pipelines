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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

var testGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

const deploymentPage = `{
    "items":[{"metadata":{"namespace":"tenant-b","name":"job","resourceVersion":"9"},
              "spec":{"replicas":3},"counter":9007199254740993}],
    "metadata":{"resourceVersion":"10","continue":"next","remainingItemCount":2},
    "apiVersion":"apps/v1","kind":"DeploymentList"
}`

type failingList struct {
	dynamic.ResourceInterface
	err error
}

func (l failingList) List(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return nil, l.err
}

func TestListRecoveryPreservesPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/apis/apps/v1/namespaces/tenant-b/deployments", r.URL.Path)
		assert.Equal(t, "previous", r.URL.Query().Get("continue"))
		assert.Equal(t, "7", r.URL.Query().Get("limit"))
		assert.Equal(t, "team=b", r.URL.Query().Get("labelSelector"))
		assert.Equal(t, "metadata.name=job", r.URL.Query().Get("fieldSelector"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, deploymentPage)
	}))
	defer server.Close()
	client, err := NewDynamicClient(&rest.Config{Host: server.URL})
	require.NoError(t, err)
	target := client.Resource(testGVR).Namespace("tenant-b").(*dynamicResource)
	opts := metav1.ListOptions{Limit: 7, Continue: "previous", LabelSelector: "team=b", FieldSelector: "metadata.name=job"}
	for _, err := range []error{apierrors.NewResourceExpired("old page"), apierrors.NewForbidden(testGVR.GroupResource(), "", errors.New(depthError)), io.ErrUnexpectedEOF} {
		target.ResourceInterface = failingList{err: err}
		_, got := target.List(t.Context(), opts)
		require.ErrorIs(t, got, err)
	}
	target.ResourceInterface = failingList{err: errors.New("decoding list: " + depthError)}
	result, err := target.List(t.Context(), opts)
	require.NoError(t, err)
	require.Len(t, result.Items, 1)
	assert.Equal(t, "10", result.GetResourceVersion())
	assert.Equal(t, "next", result.GetContinue())
	require.NotNil(t, result.GetRemainingItemCount())
	assert.Equal(t, int64(2), *result.GetRemainingItemCount())
	assert.Equal(t, "Deployment", result.Items[0].GetKind())
	assert.Equal(t, "apps/v1", result.Items[0].GetAPIVersion())
	assert.Equal(t, int64(9007199254740993), result.Items[0].Object["counter"])
}

func TestDecodeListIsAtomic(t *testing.T) {
	r := resource{gvr: testGVR, kind: "Deployment", namespace: "tenant-b", object: &appsv1.Deployment{}, list: &appsv1.DeploymentList{}}
	got, err := r.decodeList(strings.NewReader(deploymentPage))
	require.NoError(t, err)
	page := got.(*appsv1.DeploymentList)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Items[0].Spec.Replicas)
	assert.Equal(t, int32(3), *page.Items[0].Spec.Replicas)
	assert.Equal(t, "9", page.Items[0].ResourceVersion)
	assert.Equal(t, "10", page.ResourceVersion)
	assert.Equal(t, "next", page.Continue)
	for _, bad := range []string{
		deploymentPage[:len(deploymentPage)-1], deploymentPage + "{}",
		strings.Replace(deploymentPage, `"replicas":3`, `"replicas":"bad"`, 1),
		strings.Replace(deploymentPage, `"items":[`, `"items":[],"items":[`, 1),
		strings.Replace(deploymentPage, `"items":[`, `"items":[null,`, 1),
		strings.Replace(deploymentPage, "apps/v1", "apps/v2", 1),
		strings.Replace(deploymentPage, "DeploymentList", "ReplicaSetList", 1),
		strings.Replace(deploymentPage, "tenant-b", "tenant-a", 1),
		strings.Replace(deploymentPage, `"spec"`, `"kind":"ReplicaSet","spec"`, 1),
	} {
		got, err := r.decodeList(strings.NewReader(bad))
		assert.Error(t, err)
		assert.Nil(t, got)
	}
}

func TestControllerCacheListRecovery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/apis/apps/v1/namespaces/tenant-b/deployments", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, strings.Replace(deploymentPage, `"continue":"next","remainingItemCount":2`, `"continue":""`, 1))
	}))
	defer server.Close()
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	newInformer, err := NewInformerFunc(&rest.Config{Host: server.URL}, "tenant-b", scheme, map[schema.GroupVersionKind]string{
		appsv1.SchemeGroupVersion.WithKind("Deployment"): "deployments",
	})
	require.NoError(t, err)
	events := watch.NewRaceFreeFake()
	lw := &cache.ListWatch{
		ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
			return nil, errors.New(depthError)
		},
		WatchFuncWithContext: func(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			if opts.SendInitialEvents != nil && *opts.SendInitialEvents {
				return nil, apierrors.NewBadRequest("streaming lists unavailable")
			}
			assert.Equal(t, "10", opts.ResourceVersion)
			return events, nil
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	index := newInformer(lw, &appsv1.Deployment{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	done := make(chan struct{})
	go func() {
		defer close(done)
		index.RunWithContext(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	require.Eventually(t, index.HasSynced, 5*time.Second, 10*time.Millisecond)
	items, err := index.GetIndexer().ByIndex(cache.NamespaceIndex, "tenant-b")
	require.NoError(t, err)
	require.Len(t, items, 1)
	item := items[0].(*appsv1.Deployment)
	assert.Equal(t, "job", item.Name)
	events.Delete(item.DeepCopy())
	require.Eventually(t, func() bool { return len(index.GetStore().List()) == 0 }, 5*time.Second, 10*time.Millisecond)
}
