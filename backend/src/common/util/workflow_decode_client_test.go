// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argofake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	argoinformer "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions"
	"github.com/cenkalti/backoff"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

func TestArgoExecutionClientRetriesOnlyConfigDiscovery(t *testing.T) {
	discoveryErr := errors.New("configuration unavailable")
	for _, tc := range []struct {
		name          string
		failDiscovery int
		burst         int
		wantAttempts  int
		wantError     string
	}{
		{name: "transient discovery failure", failDiscovery: 1, burst: 10, wantAttempts: 2},
		{name: "discovery retries exhausted", failDiscovery: 3, burst: 10, wantAttempts: 3, wantError: discoveryErr.Error()},
		{name: "invalid client settings", burst: 0, wantAttempts: 1, wantError: "positive Burst"},
		{name: "invalid settings after discovery retry", failDiscovery: 1, burst: 0, wantAttempts: 2, wantError: "positive Burst"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			getConfig := func() (*rest.Config, error) {
				attempts++
				if attempts <= tc.failDiscovery {
					return nil, discoveryErr
				}
				return &rest.Config{Host: "https://example.invalid"}, nil
			}

			client, err := newArgoExecutionClient(ClientParameters{QPS: 5, Burst: tc.burst}, getConfig,
				backoff.WithMaxRetries(&backoff.ZeroBackOff{}, 2))
			assert.Equal(t, tc.wantAttempts, attempts)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.Nil(t, client)
			} else {
				require.NoError(t, err)
				require.NotNil(t, client)
			}
		})
	}
}

func TestWorkflowDecodeClient(t *testing.T) {
	data := workflowDecodeFixture(t, 6, 1)
	expected, err := NewWorkflowFromBytesJSON(data)
	require.NoError(t, err)
	// WithoutVersionDecoder clears only the outer object type.
	listItem := NewWorkflow(expected.DeepCopy())
	expected.TypeMeta = metav1.TypeMeta{}
	const base = "/apis/argoproj.io/v1alpha1/namespaces/training/workflows"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.Equal(t, "my-client", r.UserAgent())
		switch r.URL.Path {
		case base + "/missing":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
		case base + "/invalid":
			fmt.Fprint(w, `{"kind":"Workflow","apiVersion":"argoproj.io/v1alpha1","spec":{"templates":[{"steps":[[{"unknown":1}]]}]}}`)
		case base + "/hello":
			_, _ = w.Write(data)
		case base:
			if r.Method == http.MethodPost {
				_, _ = w.Write(data)
				return
			}
			fmt.Fprintf(w, `{"kind":"WorkflowList","apiVersion":"argoproj.io/v1alpha1","metadata":{"resourceVersion":"5"},"items":[%s]}`, data)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	cfg := &rest.Config{Host: server.URL, UserAgent: "my-client", QPS: -1}
	client, err := NewExecutionClientFromConfig(ArgoWorkflow, cfg)
	require.NoError(t, err)
	require.Nil(t, cfg.NegotiatedSerializer)
	workflows := client.Execution("training")
	ctx := t.Context()
	got, err := workflows.Get(ctx, "hello", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, expected, got)
	list, err := workflows.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Equal(t, ExecutionSpecList{listItem}, *list)
	got, err = workflows.Create(ctx, expected, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Equal(t, expected, got)
	got, err = workflows.Update(ctx, expected, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Equal(t, expected, got)
	got, err = workflows.Patch(ctx, "hello", types.MergePatchType, []byte("{}"), metav1.PatchOptions{})
	require.NoError(t, err)
	require.Equal(t, expected, got)
	_, err = workflows.Get(ctx, "missing", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "got %v", err)
	_, err = workflows.Get(ctx, "invalid", metav1.GetOptions{})
	require.ErrorContains(t, err, "unknown field")
	// The stock Argo decoder rejects the key too, but omits the path.
	require.ErrorContains(t, err, "/spec/templates/0/steps")
}

func TestWorkflowDecodeInformer(t *testing.T) {
	object := func(data []byte, ns string) *unstructured.Unstructured {
		t.Helper()
		u := &unstructured.Unstructured{}
		require.NoError(t, u.UnmarshalJSON(data))
		u.SetNamespace(ns)
		u.SetName("hello")
		return u
	}
	good := object(workflowDecodeFixture(t, 12, 1), "training")
	invalid := object([]byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","spec":{"templates":[{"steps":[[{"unknown":true}]]}]}}`), "other")
	gvr := workflowapi.SchemeGroupVersion.WithResource("workflows")
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: "WorkflowList"}, invalid, good)
	factory := argoinformer.NewSharedInformerFactory(&argofake.Clientset{}, 0)
	require.NoError(t, registerWorkflowInformer(factory, client, ""))
	informer := factory.Argoproj().V1alpha1().Workflows().Informer()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	factory.Start(ctx.Done())
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))
	require.Equal(t, []string{"training/hello"}, informer.GetStore().ListKeys())

	good.SetResourceVersion("2")
	_, err := client.Resource(gvr).Namespace("training").Update(ctx, good, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		obj, ok, err := informer.GetStore().GetByKey("training/hello")
		return err == nil && ok && obj.(*workflowapi.Workflow).ResourceVersion == "2"
	}, 5*time.Second, 10*time.Millisecond)
}
