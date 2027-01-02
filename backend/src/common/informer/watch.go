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
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/watch"
)

type stream struct {
	cancel context.CancelFunc
	events chan watch.Event
}

func (s *stream) Stop()                          { s.cancel() }
func (s *stream) ResultChan() <-chan watch.Event { return s.events }

func (s *stream) send(ctx context.Context, event watch.Event) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case s.events <- event:
		return true
	}
}

func (s *stream) fail(ctx context.Context, err error) {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		status = apierrors.NewInternalError(err)
	}
	obj := status.Status()
	s.send(ctx, watch.Event{Type: watch.Error, Object: &obj})
}

func (r resource) guard(ctx context.Context, opts metav1.ListOptions, original watch.Interface) watch.Interface {
	ctx, cancel := context.WithCancel(ctx)
	out := &stream{cancel: cancel, events: make(chan watch.Event)}
	go func() {
		defer cancel()
		defer close(out.events)
		if forward(ctx, original, out, &opts) && ctx.Err() == nil {
			r.resume(ctx, opts, out)
		}
	}()
	return out
}

// A watch-list is a snapshot only after the initial-events-end bookmark.
// An error before that point lets the reflector discard the incomplete
// snapshot and switch to List. After it, resume at the last delivered RV.
func forward(ctx context.Context, src watch.Interface, out *stream, opts *metav1.ListOptions) bool {
	defer src.Stop()
	initial := opts.SendInitialEvents != nil && *opts.SendInitialEvents
	progressed := false
	for {
		select {
		case <-ctx.Done():
			return false
		case event, ok := <-src.ResultChan():
			if !ok {
				if initial {
					out.fail(ctx, errors.New("initial watch ended before its bookmark"))
					return false
				}
				// The server can close a stream without writing a frame.
				// After progress the reflector already reconnects at the new RV.
				return !progressed
			}
			if event.Type == watch.Error {
				cause, found := apierrors.StatusCause(apierrors.FromObject(event.Object), "ClientWatchDecoding")
				if !initial && found && strings.Contains(cause.Message, depthError) {
					return true
				}
				out.send(ctx, event)
				return false
			}
			// Read the cursor before handing ownership to the consumer.
			if obj, err := meta.Accessor(event.Object); err == nil {
				rv := obj.GetResourceVersion()
				if initial {
					if event.Type == watch.Bookmark && obj.GetAnnotations()[metav1.InitialEventsAnnotationKey] == "true" {
						initial = false
						opts.SendInitialEvents = nil
						opts.ResourceVersionMatch = ""
						opts.ResourceVersion = rv
					}
				} else if rv != "" && rv != opts.ResourceVersion {
					progressed = true
					opts.ResourceVersion = rv
				}
			}
			if !out.send(ctx, event) {
				return false
			}
		}
	}
}

// Replay one change through the metadata watch on the same result channel.
// This avoids a relist (which also resets the reflector's resync timer).
// Once the cursor advances, client-go can resume the normal full watch.
func (r resource) resume(ctx context.Context, opts metav1.ListOptions, out *stream) {
	if opts.ResourceVersion == "" || opts.ResourceVersion == "0" {
		return
	}
	events, err := r.metadata.Resource(r.gvr).Namespace(r.namespace).Watch(ctx, opts)
	if err != nil {
		out.fail(ctx, err)
		return
	}
	defer events.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events.ResultChan():
			if !ok {
				return
			}
			if event.Type == watch.Error {
				out.send(ctx, event)
				return
			}
			recovered, err := r.materialize(ctx, event)
			if err != nil {
				out.fail(ctx, err)
				return
			}
			if !out.send(ctx, recovered) || recovered.Type != watch.Bookmark || event.Type == watch.Bookmark {
				return
			}
		}
	}
}

// A GET can race an update, deletion, or recreation under the same name.
// Never attach a later value to this event or advance past other objects.
// A bookmark preserves this position until the later change arrives.
func (r resource) materialize(ctx context.Context, event watch.Event) (watch.Event, error) {
	record, ok := event.Object.(*metav1.PartialObjectMetadata)
	if !ok || record.ResourceVersion == "" {
		return watch.Event{}, fmt.Errorf("expected versioned metadata for %s watch", r.gvr.Resource)
	}
	if event.Type != watch.Bookmark && (record.Name == "" || record.Namespace == "" || (r.namespace != "" && record.Namespace != r.namespace)) {
		return watch.Event{}, fmt.Errorf("invalid metadata scope for %s watch", r.gvr.Resource)
	}
	obj := r.object.DeepCopyObject()
	if event.Type == watch.Added || event.Type == watch.Modified {
		data, err := r.request(record.Namespace).Name(record.Name).DoRaw(ctx)
		if err == nil {
			if err := json.Unmarshal(data, obj); err != nil {
				return watch.Event{}, err
			}
			current, err := meta.Accessor(obj)
			if err != nil {
				return watch.Event{}, err
			}
			if current.GetName() != record.Name || current.GetNamespace() != record.Namespace {
				return watch.Event{}, fmt.Errorf("unexpected object identity for %s watch", r.gvr.Resource)
			}
			if current.GetUID() == record.UID && current.GetResourceVersion() == record.ResourceVersion {
				return watch.Event{Type: event.Type, Object: obj}, nil
			}
			obj = r.object.DeepCopyObject()
		} else if !apierrors.IsNotFound(err) {
			return watch.Event{}, err
		}
		event.Type = watch.Bookmark
	}
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return watch.Event{}, err
	}
	accessor.SetResourceVersion(record.ResourceVersion)
	if event.Type == watch.Deleted {
		accessor.SetNamespace(record.Namespace)
		accessor.SetName(record.Name)
		accessor.SetUID(record.UID)
		accessor.SetLabels(record.Labels)
		accessor.SetAnnotations(record.Annotations)
		accessor.SetOwnerReferences(record.OwnerReferences)
	}
	return watch.Event{Type: event.Type, Object: obj}, nil
}
