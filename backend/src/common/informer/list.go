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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kjson "sigs.k8s.io/json"
)

const depthError = "exceeded max depth"

func isDepthError(err error) bool {
	// client-go can flatten the parser error to text. Never retry an API
	// status such as Forbidden or Expired as a local decoding error.
	var status apierrors.APIStatus
	return err != nil && !errors.As(err, &status) && strings.Contains(err.Error(), depthError)
}

func (r resource) listItems(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
	response, err := r.request(r.namespace).
		SpecificallyVersionedParams(&opts, metav1.ParameterCodec, metav1.SchemeGroupVersion).
		Stream(ctx)
	if err != nil {
		return nil, err
	}
	defer response.Close()
	return r.decodeList(response)
}

// A resource that decodes on its own may exceed the decoder's nesting depth
// inside a List. Consume the envelope separately so every item starts at
// depth zero. Never publish a partial page or lose its continuation token.
func (r resource) decodeList(body io.Reader) (runtime.Object, error) {
	dec := kjson.NewDecoderCaseSensitivePreserveInts(body)
	if err := expect(dec, '{'); err != nil {
		return nil, err
	}
	var header metav1.TypeMeta
	var metadata metav1.ListMeta
	var objects []runtime.Object
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch key {
		case "kind":
			err = dec.Decode(&header.Kind)
		case "apiVersion":
			err = dec.Decode(&header.APIVersion)
		case "metadata":
			err = dec.Decode(&metadata)
		case "items":
			if objects != nil {
				return nil, errors.New("duplicate items field in Kubernetes list")
			}
			if err := expect(dec, '['); err != nil {
				return nil, err
			}
			objects = []runtime.Object{}
			for dec.More() {
				item := r.object.DeepCopyObject()
				if raw, ok := item.(*unstructured.Unstructured); ok {
					err = dec.Decode(&raw.Object)
				} else {
					err = dec.Decode(item)
				}
				if err != nil {
					return nil, err
				}
				objects = append(objects, item)
			}
			err = expect(dec, ']')
		default:
			var unknown json.RawMessage
			err = dec.Decode(&unknown)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := expect(dec, '}'); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected content after Kubernetes list")
	}
	kind, isList := strings.CutSuffix(header.Kind, "List")
	if !isList || kind == "" || (r.kind != "" && r.kind != kind) || objects == nil ||
		header.APIVersion != r.gvr.GroupVersion().String() || metadata.ResourceVersion == "" {
		return nil, fmt.Errorf("invalid %s list response", r.gvr.Resource)
	}
	for _, item := range objects {
		id, err := meta.Accessor(item)
		if err != nil || id.GetName() == "" || id.GetNamespace() == "" || (r.namespace != "" && id.GetNamespace() != r.namespace) {
			return nil, fmt.Errorf("invalid object identity in %s list", r.gvr.Resource)
		}
		gvk := item.GetObjectKind().GroupVersionKind()
		if (gvk.Kind != "" && gvk.Kind != kind) || (!gvk.GroupVersion().Empty() && gvk.GroupVersion() != r.gvr.GroupVersion()) {
			return nil, fmt.Errorf("unexpected object type in %s list", r.gvr.Resource)
		}
		if raw, ok := item.(*unstructured.Unstructured); ok {
			raw.SetGroupVersionKind(r.gvr.GroupVersion().WithKind(kind))
		}
	}
	list := r.list.DeepCopyObject()
	list.GetObjectKind().SetGroupVersionKind(header.GroupVersionKind())
	if err := meta.SetList(list, objects); err != nil {
		return nil, err
	}
	fields, err := meta.ListAccessor(list)
	if err != nil {
		return nil, err
	}
	fields.SetResourceVersion(metadata.ResourceVersion)
	fields.SetSelfLink(metadata.GetSelfLink())
	fields.SetContinue(metadata.Continue)
	fields.SetRemainingItemCount(metadata.RemainingItemCount)
	if sharded, ok := list.(metav1.ShardedListInterface); ok {
		sharded.SetShardInfo(metadata.ShardInfo)
	}
	return list, nil
}

func expect(dec kjson.Decoder, delim json.Delim) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if t != delim {
		return fmt.Errorf("expected %q in Kubernetes list", delim)
	}
	return nil
}
