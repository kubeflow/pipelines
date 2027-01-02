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
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kjson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/yaml"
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
	src := yaml.NewStreamReader(body, 0)
	dec := listReader{src: src, value: jsontext.NewDecoder(src)}
	var header metav1.TypeMeta
	var metadata metav1.ListMeta
	var objects []runtime.Object
	err := dec.collection('{', '}', func() error {
		var key *string
		if err := dec.decode(&key); err != nil {
			return err
		}
		if key == nil {
			return errors.New("expected a string key in Kubernetes list")
		}
		if err := dec.expect(':'); err != nil {
			return err
		}
		switch *key {
		case "kind":
			return dec.decode(&header.Kind)
		case "apiVersion":
			return dec.decode(&header.APIVersion)
		case "metadata":
			return dec.decode(&metadata)
		case "items":
			if objects != nil {
				return errors.New("duplicate items field in Kubernetes list")
			}
			objects = []runtime.Object{}
			return dec.collection('[', ']', func() error {
				item := r.object.DeepCopyObject()
				var target any = item
				if raw, ok := item.(*unstructured.Unstructured); ok {
					target = &raw.Object
				}
				if err := dec.decode(target); err != nil {
					return err
				}
				objects = append(objects, item)
				return nil
			})
		default:
			return dec.decode(nil)
		}
	})
	if err != nil {
		return nil, err
	}
	if _, err := dec.next(); !errors.Is(err, io.EOF) {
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

// listReader handles only the two levels of list framing. The standard
// decoder reads a single JSON value, and Kubernetes decodes its fields
// with case-sensitive names and integer preservation.
type listReader struct {
	src   *yaml.StreamReader
	value *jsontext.Decoder
}

func (d *listReader) decode(target any) error {
	d.value.Reset(d.src, json.DefaultOptionsV1())
	data, err := d.value.ReadValue()
	if err != nil {
		return err
	}
	// Return any read-ahead to the stream for the delimiter or next value.
	d.src.Consume(int(d.value.InputOffset()))
	d.src.Rewind()
	if target == nil {
		return nil
	}
	return kjson.Unmarshal(data, target)
}

func (d *listReader) next() (byte, error) {
	var buf [1]byte
	for {
		if _, err := io.ReadFull(d.src, buf[:]); err != nil {
			return 0, err
		}
		switch buf[0] {
		case ' ', '\t', '\n', '\r':
			d.src.Consume(1)
		default:
			return buf[0], nil
		}
	}
}

func (d *listReader) expect(want byte) error {
	got, err := d.next()
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("expected %q in Kubernetes list", want)
	}
	d.src.Consume(1)
	return nil
}

func (d *listReader) collection(open, close byte, read func() error) error {
	if err := d.expect(open); err != nil {
		return err
	}
	first, err := d.next()
	if err != nil {
		return err
	}
	if first == close {
		d.src.Consume(1)
		return nil
	}
	d.src.Rewind()
	for {
		if err := read(); err != nil {
			return err
		}
		sep, err := d.next()
		if err != nil {
			return err
		}
		d.src.Consume(1)
		switch sep {
		case close:
			return nil
		case ',':
		default:
			return fmt.Errorf("expected comma or %q in Kubernetes list", close)
		}
	}
}
