// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"errors"
	"slices"

	workflowregister "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argoclient "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/scheme"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubejson "k8s.io/apimachinery/pkg/runtime/serializer/json"
	"k8s.io/client-go/rest"
)

// The generated NewForConfig replaces the negotiated serializer. Apply the
// same REST defaults here so Workflow responses use the shared decoder.
func newWorkflowClient(cfg *rest.Config) (*argoclient.Clientset, error) {
	config := *cfg
	if config.RateLimiter == nil && config.QPS > 0 && config.Burst <= 0 {
		return nil, errors.New("set a positive Burst when configuring workflow client QPS")
	}
	gv := workflowapi.SchemeGroupVersion
	config.GroupVersion = &gv
	config.APIPath = "/apis"
	if config.UserAgent == "" {
		config.UserAgent = rest.DefaultKubernetesUserAgent()
	}
	codecs := rest.CodecFactoryForGeneratedClient(scheme.Scheme, scheme.Codecs).WithoutConversion()
	config.NegotiatedSerializer = workflowCodecs{codecs}
	client, err := rest.RESTClientFor(&config)
	if err != nil {
		return nil, err
	}
	return argoclient.New(client), nil
}

type workflowCodecs struct{ runtime.NegotiatedSerializer }

func (c workflowCodecs) SupportedMediaTypes() []runtime.SerializerInfo {
	types := slices.Clone(c.NegotiatedSerializer.SupportedMediaTypes())
	for i := range types {
		if types[i].MediaType == runtime.ContentTypeJSON {
			types[i].Serializer = workflowSerializer{types[i].Serializer}
		}
	}
	return types
}

type workflowSerializer struct{ runtime.Serializer }

func (s workflowSerializer) Decode(data []byte, defaults *schema.GroupVersionKind, into runtime.Object) (runtime.Object, *schema.GroupVersionKind, error) {
	var kind string
	switch into.(type) {
	case *workflowapi.Workflow:
		kind = workflowregister.WorkflowKind
	case *workflowapi.WorkflowList:
		kind = workflowregister.WorkflowKind + "List"
	default:
		return s.Serializer.Decode(data, defaults, into)
	}

	// Delegate Status responses and type negotiation to Kubernetes. A
	// missing kind or version defaults to the typed client's target.
	actual, err := kubejson.DefaultMetaFactory.Interpret(data)
	if err != nil {
		return nil, nil, err
	}
	expected := workflowapi.SchemeGroupVersion.WithKind(kind)
	if defaults != nil || (actual.Kind != "" && actual.Kind != expected.Kind) ||
		(!actual.GroupVersion().Empty() && actual.GroupVersion() != expected.GroupVersion()) {
		return s.Serializer.Decode(data, defaults, into)
	}
	if err := unmarshalKubernetesWorkflow(data, into); err != nil {
		return nil, &expected, err
	}
	return into, &expected, nil
}
