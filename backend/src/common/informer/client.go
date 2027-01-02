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

// Package informer recovers Kubernetes list and watch streams that stop
// before client-go can deliver individual custom resources to the cache.
package informer

import (
	"context"
	"net/http"
	"path"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
)

// Both clients use the same transport, credentials and API server as the
// original informer. Normal list and watch calls still use client-go.
type clients struct {
	raw      *rest.RESTClient
	metadata metadata.Interface
}

func newClients(cfg *rest.Config) (*clients, error) {
	return clientsForHTTP(cfg, nil)
}

func clientsForHTTP(cfg *rest.Config, httpClient *http.Client) (*clients, error) {
	config := dynamic.ConfigFor(cfg)
	if httpClient == nil {
		var err error
		httpClient, err = rest.HTTPClientFor(config)
		if err != nil {
			return nil, err
		}
	}
	raw, err := rest.UnversionedRESTClientForConfigAndClient(config, httpClient)
	if err != nil {
		return nil, err
	}
	metaClient, err := metadata.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, err
	}
	return &clients{raw: raw, metadata: metaClient}, nil
}

type resource struct {
	*clients
	gvr          schema.GroupVersionResource
	kind         string
	namespace    string
	object, list runtime.Object
}

func (r resource) request(namespace string) *rest.Request {
	return r.raw.Get().AbsPath("apis", r.gvr.Group, r.gvr.Version).
		NamespaceIfScoped(namespace, namespace != "").Resource(r.gvr.Resource).
		SetHeader("Accept", runtime.ContentTypeJSON)
}

// NewDynamicClient returns a dynamic client for the workflow informers.
// Each item still goes through the informer's existing typed conversion.
func NewDynamicClient(config *rest.Config) (dynamic.Interface, error) {
	c, err := newClients(config)
	if err != nil {
		return nil, err
	}
	return &dynamicClient{c}, nil
}

type dynamicClient struct{ *clients }

func (c *dynamicClient) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	original := dynamic.New(c.raw).Resource(gvr)
	r := resource{clients: c.clients, gvr: gvr, object: &unstructured.Unstructured{}, list: &unstructured.UnstructuredList{}}
	return &namespaceableResource{dynamicResource{original, r}, original}
}

type namespaceableResource struct {
	dynamicResource
	original dynamic.NamespaceableResourceInterface
}

func (r *namespaceableResource) Namespace(ns string) dynamic.ResourceInterface {
	scoped := r.dynamicResource
	scoped.resource.namespace = ns
	scoped.ResourceInterface = r.original.Namespace(ns)
	return &scoped
}

type dynamicResource struct {
	dynamic.ResourceInterface
	resource resource
}

func (r *dynamicResource) List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	list, err := r.ResourceInterface.List(ctx, opts)
	if !isDepthError(err) {
		return list, err
	}
	result, err := r.resource.listItems(ctx, opts)
	if err != nil {
		return nil, err
	}
	return result.(*unstructured.UnstructuredList), nil
}

func (r *dynamicResource) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	stream, err := r.ResourceInterface.Watch(ctx, opts)
	if err != nil {
		return nil, err
	}
	return r.resource.guard(ctx, opts, stream), nil
}

// NewCacheFunc adds list and watch recovery for the specified namespaced
// custom resources to a controller-runtime cache.
func NewCacheFunc(resources map[schema.GroupVersionKind]string) ctrlcache.NewCacheFunc {
	return func(cfg *rest.Config, opts ctrlcache.Options) (ctrlcache.Cache, error) {
		c, err := clientsForHTTP(cfg, opts.HTTPClient)
		if err != nil {
			return nil, err
		}
		if err := c.wrapInformers(&opts, resources); err != nil {
			return nil, err
		}

		// The manager may share its HTTP client with other controllers.
		cacheClient := *c.raw.Client
		if cacheClient.Transport == nil {
			cacheClient.Transport = http.DefaultTransport
		}
		cacheClient.Transport = selectorTransport{cacheClient.Transport}
		opts.HTTPClient = &cacheClient
		return ctrlcache.New(cfg, opts)
	}
}

type cacheRequestKey struct{}

type cacheRequest struct {
	resource
	opts     metav1.ListOptions
	captured bool
}

type selectorTransport struct{ http.RoundTripper }

// Controller-runtime applies selectors to a private copy of ListOptions.
// Capture the effective scope on the synchronous request, after namespace
// and object overrides. Each list or watch owns its own copy. If the request
// never reaches this transport, skip recovery to avoid widening the scope.
func (t selectorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if r, ok := req.Context().Value(cacheRequestKey{}).(*cacheRequest); ok {
		query := req.URL.Query()
		r.opts.LabelSelector = query.Get("labelSelector")
		r.opts.FieldSelector = query.Get("fieldSelector")
		r.opts.AllowWatchBookmarks = query.Get("allowWatchBookmarks") == "true"
		// An exact metadata.namespace selector can narrow the request
		// path even when the cache itself spans all namespaces.
		parent := path.Dir(req.URL.Path)
		r.namespace = ""
		if path.Base(path.Dir(parent)) == "namespaces" {
			r.namespace = path.Base(parent)
		}
		r.captured = true
	}
	return t.RoundTripper.RoundTrip(req)
}

func (c *clients) wrapInformers(opts *ctrlcache.Options, resources map[schema.GroupVersionKind]string) error {
	if opts.Scheme == nil {
		opts.Scheme = scheme.Scheme
	}
	types := make(map[reflect.Type]resource)
	for kind, name := range resources {
		obj, err := opts.Scheme.New(kind)
		if err != nil {
			return err
		}
		list, err := opts.Scheme.New(kind.GroupVersion().WithKind(kind.Kind + "List"))
		if err != nil {
			return err
		}
		types[reflect.TypeOf(obj)] = resource{
			clients: c, gvr: kind.GroupVersion().WithResource(name), kind: kind.Kind,
			object: obj, list: list,
		}
	}
	newInformer := opts.NewInformer
	if newInformer == nil {
		newInformer = cache.NewSharedIndexInformer
	}
	opts.NewInformer = func(lw cache.ListerWatcher, obj runtime.Object, period time.Duration, indexers cache.Indexers) cache.SharedIndexInformer {
		if r, ok := types[reflect.TypeOf(obj)]; ok {
			lw = r.wrap(cache.ToListerWatcherWithContext(lw))
		}
		return newInformer(lw, obj, period, indexers)
	}
	return nil
}

func (r resource) wrap(original cache.ListerWatcherWithContext) *cache.ListWatch {
	return &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			req := cacheRequest{resource: r, opts: opts}
			list, err := original.ListWithContext(context.WithValue(ctx, cacheRequestKey{}, &req), opts)
			if !req.captured || !isDepthError(err) {
				return list, err
			}
			return req.listItems(ctx, req.opts)
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			req := cacheRequest{resource: r, opts: opts}
			stream, err := original.WatchWithContext(context.WithValue(ctx, cacheRequestKey{}, &req), opts)
			if err != nil || !req.captured {
				return stream, err
			}
			return req.guard(ctx, req.opts, stream), nil
		},
	}
}
