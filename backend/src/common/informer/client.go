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
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

// Both clients use the same transport, credentials and API server as the
// original informer. Normal list and watch calls still use client-go.
type clients struct {
	raw      rest.Interface
	metadata metadata.Interface
}

func newClients(cfg *rest.Config) (*clients, error) {
	config := dynamic.ConfigFor(cfg)
	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, err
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

// NewInformerFunc builds the controller-runtime cache hook for a single
// namespace (empty for all). Only the specified custom resources are wrapped.
func NewInformerFunc(cfg *rest.Config, namespace string, scheme *runtime.Scheme, resources map[schema.GroupVersionKind]string) (func(cache.ListerWatcher, runtime.Object, time.Duration, cache.Indexers) cache.SharedIndexInformer, error) {
	c, err := newClients(cfg)
	if err != nil {
		return nil, err
	}
	types := make(map[reflect.Type]resource)
	for kind, name := range resources {
		obj, err := scheme.New(kind)
		if err != nil {
			return nil, err
		}
		list, err := scheme.New(kind.GroupVersion().WithKind(kind.Kind + "List"))
		if err != nil {
			return nil, err
		}
		types[reflect.TypeOf(obj)] = resource{
			clients: c, gvr: kind.GroupVersion().WithResource(name), kind: kind.Kind,
			namespace: namespace, object: obj, list: list,
		}
	}
	return func(lw cache.ListerWatcher, obj runtime.Object, period time.Duration, indexers cache.Indexers) cache.SharedIndexInformer {
		if r, ok := types[reflect.TypeOf(obj)]; ok {
			original := cache.ToListerWatcherWithContext(lw)
			lw = &cache.ListWatch{
				ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
					list, err := original.ListWithContext(ctx, opts)
					if !isDepthError(err) {
						return list, err
					}
					return r.listItems(ctx, opts)
				},
				WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
					stream, err := original.WatchWithContext(ctx, opts)
					if err != nil {
						return nil, err
					}
					return r.guard(ctx, opts, stream), nil
				},
			}
		}
		return cache.NewSharedIndexInformer(lw, obj, period, indexers)
	}, nil
}
