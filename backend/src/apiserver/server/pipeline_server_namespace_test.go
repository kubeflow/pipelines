// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/crd/kubernetes/v2beta1"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	installationNamespace = "kubeflow"
	tenantPipelineID      = "00000000-0000-0000-0000-00000000000b"
	tenantVersionID       = "00000000-0000-0000-0000-0000000000b1"
)

// k8sPipelineClient returns a Kubernetes-backed store holding one pipeline in
// the installation namespace and one in a tenant namespace, so a lookup that
// omits the namespace can be distinguished from one that names it. The tenant
// pipeline owns the only pipeline version.
func k8sPipelineClient(t *testing.T) (ctrlclient.Client, ctrlclient.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v2beta1.AddToScheme(scheme))

	installPipeline := &v2beta1.Pipeline{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "00000000-0000-0000-0000-00000000000a",
			Name:      "shared-name",
			Namespace: installationNamespace,
		},
	}
	tenantPipeline := &v2beta1.Pipeline{
		ObjectMeta: metav1.ObjectMeta{
			UID:       tenantPipelineID,
			Name:      "shared-name",
			Namespace: "tenant-a",
		},
	}
	tenantVersion := &v2beta1.PipelineVersion{
		ObjectMeta: metav1.ObjectMeta{
			UID:       tenantVersionID,
			Name:      "shared-name-v1",
			Namespace: "tenant-a",
			Labels:    map[string]string{"pipelines.kubeflow.org/pipeline-id": tenantPipelineID},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v2beta1.GroupVersion.String(),
				Kind:       "Pipeline",
				Name:       "shared-name",
				UID:        tenantPipelineID,
			}},
		},
		Spec: v2beta1.PipelineVersionSpec{
			PipelineName: "shared-name",
			VersionName:  "v1",
			PipelineSpec: v2beta1.IRSpec{Value: map[string]interface{}{
				"pipelineInfo":  map[string]interface{}{"name": "shared-name"},
				"root":          map[string]interface{}{"dag": map[string]interface{}{}},
				"schemaVersion": "2.1.0",
				"sdkVersion":    "kfp-2.13.0",
			}},
		},
	}

	c := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(installPipeline, tenantPipeline, tenantVersion).
		Build()
	return c, c
}

func multiUserPipelineServer(t *testing.T, authorized bool) (*PipelineServer, func()) {
	t.Helper()
	initEnvVars()
	// initEnvVars pins POD_NAMESPACE to ns1. Point it back at the namespace the
	// fixture pipeline actually lives in, so an omitted-namespace lookup would
	// reach a real installation-namespace pipeline if the guard were removed,
	// rather than simply missing.
	viper.Set(common.PodNamespace, installationNamespace)

	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	if !authorized {
		clientManager.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	}
	k8sClient, k8sClientNoCache := k8sPipelineClient(t)
	clientManager.SetPipelineStore(storage.NewPipelineStoreKubernetes(k8sClient, k8sClientNoCache))

	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	return createPipelineServer(resourceManager, nil), func() { clientManager.Close() }
}

func userContext() context.Context {
	md := metadata.New(map[string]string{
		common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com",
	})
	return metadata.NewIncomingContext(context.Background(), md)
}

// With REQUIRE_NAMESPACE_FOR_PIPELINES unset (the default), an omitted namespace
// clears ValidateNamespaceRequired and is authorized as the shared-read path. The
// store must then refuse to fall back to the installation namespace, otherwise a
// caller receives a pipeline in a namespace they were never authorized for.
func TestGetPipelineByName_MultiUser_OmittedNamespaceIsRejected(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.RequireNamespaceForPipelines, "false")
	defer viper.Set(common.RequireNamespaceForPipelines, "false")
	viper.Set("POD_NAMESPACE", installationNamespace)
	defer viper.Set("POD_NAMESPACE", "")

	pipelineServer, cleanup := multiUserPipelineServer(t, true)
	defer cleanup()

	pipeline, err := pipelineServer.GetPipelineByName(userContext(),
		&apiv2.GetPipelineByNameRequest{Name: "shared-name", Namespace: ""})

	require.Error(t, err, "an omitted namespace must not resolve to the installation namespace")
	assert.Nil(t, pipeline)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
}

func TestGetPipelineByName_MultiUser_AuthorizedNamespaceSucceeds(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.RequireNamespaceForPipelines, "false")
	defer viper.Set(common.RequireNamespaceForPipelines, "false")
	viper.Set("POD_NAMESPACE", installationNamespace)
	defer viper.Set("POD_NAMESPACE", "")

	pipelineServer, cleanup := multiUserPipelineServer(t, true)
	defer cleanup()

	pipeline, err := pipelineServer.GetPipelineByName(userContext(),
		&apiv2.GetPipelineByNameRequest{Name: "shared-name", Namespace: "tenant-a"})

	require.NoError(t, err)
	require.NotNil(t, pipeline)
	assert.Equal(t, "shared-name", pipeline.GetDisplayName())
}

func TestGetPipelineByName_MultiUser_UnauthorizedNamespaceIsDenied(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.RequireNamespaceForPipelines, "false")
	defer viper.Set(common.RequireNamespaceForPipelines, "false")
	viper.Set("POD_NAMESPACE", installationNamespace)
	defer viper.Set("POD_NAMESPACE", "")

	pipelineServer, cleanup := multiUserPipelineServer(t, false)
	defer cleanup()

	_, err := pipelineServer.GetPipelineByName(userContext(),
		&apiv2.GetPipelineByNameRequest{Name: "shared-name", Namespace: "tenant-a"})

	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, err.(*util.UserError).ExternalStatusCode())
}

// GetPipelineVersion authorizes against the namespace of the version it looks
// up. An empty version ID resolves no namespace and would be authorized as the
// shared-read path, so it must be rejected instead of being answered with
// whichever pipeline version the store lists first.
func TestGetPipelineVersion_MultiUser_EmptyVersionIDIsRejected(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set("POD_NAMESPACE", installationNamespace)
	defer viper.Set("POD_NAMESPACE", "")

	pipelineServer, cleanup := multiUserPipelineServer(t, false)
	defer cleanup()

	_, err := pipelineServer.GetPipelineVersion(userContext(),
		&apiv2.GetPipelineVersionRequest{PipelineId: tenantPipelineID, PipelineVersionId: tenantVersionID})
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, err.(*util.UserError).ExternalStatusCode())

	pipelineVersion, err := pipelineServer.GetPipelineVersion(userContext(),
		&apiv2.GetPipelineVersionRequest{PipelineId: tenantPipelineID, PipelineVersionId: ""})
	require.Error(t, err, "an empty pipeline version id must not resolve to a pipeline version")
	assert.Nil(t, pipelineVersion)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
}

func TestGetPipelineVersion_MultiUser_AuthorizedVersionSucceeds(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set("POD_NAMESPACE", installationNamespace)
	defer viper.Set("POD_NAMESPACE", "")

	pipelineServer, cleanup := multiUserPipelineServer(t, true)
	defer cleanup()

	pipelineVersion, err := pipelineServer.GetPipelineVersion(userContext(),
		&apiv2.GetPipelineVersionRequest{PipelineId: tenantPipelineID, PipelineVersionId: tenantVersionID})

	require.NoError(t, err)
	require.NotNil(t, pipelineVersion)
	assert.Equal(t, tenantVersionID, pipelineVersion.GetPipelineVersionId())
}

func TestListPipelines_KubernetesMultiUserNamespace(t *testing.T) {
	for _, key := range []string{common.MultiUserMode, common.RequireNamespaceForPipelines, common.PodNamespace} {
		previous := viper.Get(key)
		t.Cleanup(func() { viper.Set(key, previous) })
	}
	viper.Set(common.MultiUserMode, true)
	viper.Set(common.RequireNamespaceForPipelines, false)
	server, cleanup := multiUserPipelineServer(t, true)
	defer cleanup()
	// Omitted namespace means shared pipelines only, including for the
	// SDK's get_pipeline_id(name). Kubernetes has no namespace-less rows.
	shared, err := server.ListPipelines(t.Context(), &apiv2.ListPipelinesRequest{})
	require.NoError(t, err)
	require.Empty(t, shared.GetPipelines())
	require.Zero(t, shared.GetTotalSize())
	require.Empty(t, shared.GetNextPageToken())

	viper.Set(common.RequireNamespaceForPipelines, true)
	for _, namespace := range []string{"", "-"} {
		page, err := server.ListPipelines(t.Context(), &apiv2.ListPipelinesRequest{Namespace: namespace})
		require.Error(t, err)
		require.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument))
		require.Nil(t, page)
	}
	page, err := server.ListPipelines(userContext(), &apiv2.ListPipelinesRequest{Namespace: "tenant-a"})
	require.NoError(t, err)
	require.Len(t, page.Pipelines, 1)
	require.Equal(t, tenantPipelineID, page.Pipelines[0].GetPipelineId())
}

func TestListPipelines_MultiUserClientFilters(t *testing.T) {
	for _, key := range []string{common.MultiUserMode, common.MultiUserModeSharedReadAccess, common.RequireNamespaceForPipelines, common.PodNamespace} {
		previous := viper.Get(key)
		t.Cleanup(func() { viper.Set(key, previous) })
	}
	initEnvVars()
	viper.Set(common.MultiUserMode, true)
	viper.Set(common.RequireNamespaceForPipelines, false)
	viper.Set(common.MultiUserModeSharedReadAccess, false)
	for _, backend := range []string{"database", "kubernetes"} {
		t.Run(backend, func(t *testing.T) {
			clients := resource.NewFakeClientManagerOrFatalV2()
			t.Cleanup(func() { require.NoError(t, clients.Close()) })
			if backend == "kubernetes" {
				cached, uncached := k8sPipelineClient(t)
				require.NoError(t, cached.Create(t.Context(), &v2beta1.Pipeline{
					ObjectMeta: metav1.ObjectMeta{UID: "00000000-0000-0000-0000-00000000000c", Name: "other", Namespace: "tenant-a"},
				}))
				clients.SetPipelineStore(storage.NewPipelineStoreKubernetes(cached, uncached))
			} else {
				for _, ns := range []string{"", "tenant-a"} {
					for _, name := range []string{"shared-name", "other"} {
						_, err := clients.PipelineStore().CreatePipeline(&model.Pipeline{
							Name: name, DisplayName: name, Namespace: ns, Status: model.PipelineReady,
						})
						require.NoError(t, err)
					}
				}
			}
			manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
			server := createPipelineServer(manager, nil)
			unfiltered, err := server.ListPipelines(userContext(), &apiv2.ListPipelinesRequest{Namespace: "tenant-a"})
			require.NoError(t, err)
			require.Len(t, unfiltered.Pipelines, 2, "the filter must exclude a pipeline in the requested namespace")
			clients.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
			denied := createPipelineServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}), nil)
			for clientName, filter := range map[string]string{
				"SDK": `{"predicates":[{"operation":1,"key":"display_name","stringValue":"shared-name"}]}`,
				"UI":  `{"predicates":[{"operation":"EQUALS","key":"name","string_value":"shared-name"}]}`,
			} {
				t.Run(clientName, func(t *testing.T) {
					refused, err := denied.ListPipelines(userContext(), &apiv2.ListPipelinesRequest{Namespace: "tenant-a", Filter: filter})
					require.Error(t, err)
					require.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied))
					require.Nil(t, refused)

					for _, ns := range []string{"tenant-a", ""} {
						page, err := server.ListPipelines(userContext(), &apiv2.ListPipelinesRequest{Namespace: ns, Filter: filter})
						require.NoError(t, err)
						if ns == "" && backend == "kubernetes" {
							require.Empty(t, page.Pipelines)
							continue
						}
						require.Len(t, page.Pipelines, 1)
						require.Equal(t, ns, page.Pipelines[0].Namespace)
						require.Equal(t, "shared-name", page.Pipelines[0].DisplayName)
					}
				})
			}
		})
	}
}
