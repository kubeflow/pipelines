// Copyright 2026 The Kubeflow Authors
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

package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

func (f *sharingFixture) uploadShared(t *testing.T, sharedNamespaces string) string {
	t.Helper()
	uploaded := decodeUploadedPipeline(t, f.upload(t, sharingOwner,
		"name=training&namespace="+sharingOwnerNamespace+"&shared_namespaces="+sharedNamespaces))
	pipelineID, _ := uploaded["pipeline_id"].(string)
	require.NotEmpty(t, pipelineID)
	return pipelineID
}

func (f *sharingFixture) storedSharing(t *testing.T, pipelineID string) []string {
	t.Helper()
	pipeline, err := f.clients.PipelineStore().GetPipeline(pipelineID)
	require.NoError(t, err)
	return pipeline.SharedNamespaces
}

// Consumers have read access only: every write stays bound to the owner
// namespace, so a consumer cannot inject versions, change sharing, or delete.
func TestPipelineSharingConsumersCannotWrite(t *testing.T) {
	f := newSharingFixture(t)
	pipelineID := f.uploadShared(t, "analytics")
	consumerContext := sharingUserContext(sharingConsumer)

	injected := f.uploadVersion(t, sharingConsumer, pipelineID, "name=injected")
	assert.Equal(t, http.StatusForbidden, injected.Code, injected.Body.String())
	assert.Contains(t, injected.Body.String(), "parent pipeline's namespace")
	assert.NotContains(t, injected.Body.String(), sharingOwnerNamespace)

	_, err := f.pipelineServer.CreatePipelineVersion(consumerContext, &apiv2.CreatePipelineVersionRequest{
		PipelineId: pipelineID,
		PipelineVersion: &apiv2.PipelineVersion{
			PipelineId: pipelineID, Name: "injected-grpc",
			PackageUrl: &apiv2.Url{PipelineUrl: "https://example.com/pipeline.yaml"},
		},
	})
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied), "got %v", err)

	_, err = f.pipelineServer.UpdatePipeline(consumerContext, &apiv2.UpdatePipelineRequest{Pipeline: &apiv2.Pipeline{
		PipelineId: pipelineID, Sharing: &apiv2.PipelineSharing{Namespaces: []string{"analytics", "other"}},
	}})
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied), "got %v", err)

	_, err = f.pipelineServer.DeletePipeline(consumerContext, &apiv2.DeletePipelineRequest{PipelineId: pipelineID})
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied), "got %v", err)

	assert.Equal(t, []string{"analytics"}, f.storedSharing(t, pipelineID))
	versions, _, _, err := f.uploadServer.resourceManager.ListPipelineVersions(pipelineID, list.EmptyOptions())
	require.NoError(t, err)
	assert.Len(t, versions, 1, "no consumer-created version was stored")
}

// The owner namespace, not an individual, owns the pipeline: its members
// publish new versions that consumers pick up as "latest", and they can change
// or revoke sharing. Revocation takes effect on the next run, because the
// consumer list is re-read on every run, including recurring-run triggers.
func TestPipelineSharingOwnerNamespaceManagesVersionsAndSharing(t *testing.T) {
	f := newSharingFixture(t)
	pipelineID := f.uploadShared(t, "analytics,prod")
	ownerContext := sharingUserContext(sharingOwner)
	consumerContext := sharingUserContext(sharingConsumer)
	resourceManager := f.uploadServer.resourceManager

	newVersion := f.uploadVersion(t, sharingOwner, pipelineID, "name=v2")
	require.Equal(t, http.StatusOK, newVersion.Code, newVersion.Body.String())
	latest, err := resourceManager.GetDefaultPipelineVersion(pipelineID)
	require.NoError(t, err)
	assert.Equal(t, "v2", latest.Name, "consumers following latest get the owner's new version")
	assert.NoError(t, canAccessReferencedPipeline(consumerContext, resourceManager,
		&model.PipelineSpec{PipelineId: pipelineID}, "analytics"))

	// Versions inherit sharing; the version upload cannot change it.
	rejected := f.uploadVersion(t, sharingOwner, pipelineID, "name=v3&shared_namespaces=other")
	assert.Equal(t, http.StatusBadRequest, rejected.Code, rejected.Body.String())
	assert.Contains(t, rejected.Body.String(), "Versions inherit their pipeline's sharing")

	// Updates that omit sharing keep it.
	updated, err := f.pipelineServer.UpdatePipeline(ownerContext, &apiv2.UpdatePipelineRequest{Pipeline: &apiv2.Pipeline{
		PipelineId: pipelineID, DisplayName: "Training",
	}})
	require.NoError(t, err)
	assert.Equal(t, []string{"analytics", "prod"}, updated.GetSharing().GetNamespaces())

	// Revoking analytics stops its reads and future runs immediately.
	updated, err = f.pipelineServer.UpdatePipeline(ownerContext, &apiv2.UpdatePipelineRequest{Pipeline: &apiv2.Pipeline{
		PipelineId: pipelineID, Sharing: &apiv2.PipelineSharing{Namespaces: []string{"prod"}},
	}})
	require.NoError(t, err)
	assert.Equal(t, []string{"prod"}, updated.GetSharing().GetNamespaces())
	_, err = f.pipelineServer.GetPipeline(consumerContext, &apiv2.GetPipelineRequest{PipelineId: pipelineID})
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied), "got %v", err)
	assert.Error(t, canAccessReferencedPipeline(consumerContext, resourceManager,
		&model.PipelineSpec{PipelineId: pipelineID}, "analytics"))

	// An empty sharing message unshares completely.
	updated, err = f.pipelineServer.UpdatePipeline(ownerContext, &apiv2.UpdatePipelineRequest{Pipeline: &apiv2.Pipeline{
		PipelineId: pipelineID, Sharing: &apiv2.PipelineSharing{},
	}})
	require.NoError(t, err)
	assert.Nil(t, updated.GetSharing())
	assert.Empty(t, f.storedSharing(t, pipelineID))
}

// ListPipelines with include_shared_with_namespace returns the pipelines it owns plus those shared
// with it, and nothing shared only with other namespaces.
func TestListPipelinesIncludesPipelinesSharedWithNamespace(t *testing.T) {
	f := newSharingFixture(t)
	pipelineID := f.uploadShared(t, "analytics")

	list := func(user, namespace string) []*apiv2.Pipeline {
		t.Helper()
		response, err := f.pipelineServer.ListPipelines(sharingUserContext(user), &apiv2.ListPipelinesRequest{Namespace: namespace, IncludeSharedWithNamespace: true})
		require.NoError(t, err)
		return response.GetPipelines()
	}

	consumerPipelines := list(sharingConsumer, "analytics")
	require.Len(t, consumerPipelines, 1)
	assert.Equal(t, pipelineID, consumerPipelines[0].GetPipelineId())
	assert.Equal(t, sharingOwnerNamespace, consumerPipelines[0].GetNamespace(), "consumers can tell where a pipeline comes from")
	assert.Nil(t, consumerPipelines[0].GetSharing())
	assert.Equal(t, []string{"analytics"}, f.reviews.namespacesReviewedFor(sharingConsumer))

	assert.Len(t, list(sharingOwner, sharingOwnerNamespace), 1)
	assert.Empty(t, list(sharingOutsider, "other"))
}

func TestPipelineSharingValidation(t *testing.T) {
	tooMany := make([]string, model.MaxSharedNamespacesPerPipeline+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("team-%d", i)
	}
	for _, tc := range []struct {
		name    string
		query   string
		message string
	}{
		{name: "global pipeline", query: "name=p&shared_namespaces=analytics", message: "only a pipeline that belongs to a namespace can be shared"},
		{name: "own namespace", query: "name=p&namespace=dev-ns&shared_namespaces=dev-ns", message: "is the pipeline's own namespace"},
		{name: "invalid name", query: "name=p&namespace=dev-ns&shared_namespaces=Prod_NS", message: `invalid consumer namespace "Prod_NS"`},
		{name: "too many", query: "name=p&namespace=dev-ns&shared_namespaces=" + strings.Join(tooMany, ","), message: "at most 20 namespaces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharingFixture(t)
			response := f.upload(t, sharingOwner, tc.query)
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), tc.message)
			assert.Contains(t, response.Header().Get("Content-Type"), "text/plain")
		})
	}

	t.Run("duplicates and repeated parameters are normalized", func(t *testing.T) {
		f := newSharingFixture(t)
		pipelineID := f.uploadShared(t, "prod&shared_namespaces=analytics,prod")
		assert.Equal(t, []string{"analytics", "prod"}, f.storedSharing(t, pipelineID))
	})
}

// The consumer fallback only absorbs permission denials. An authorization
// outage in a consumer namespace must surface, not be reported as "not shared".
func TestPipelineSharingConsumerFallbackSurfacesAuthorizationFailures(t *testing.T) {
	f := newSharingFixture(t)
	pipelineID := f.uploadShared(t, "analytics")
	f.reviews.unavailable = map[string]bool{"analytics": true}

	_, err := f.pipelineServer.GetPipeline(sharingUserContext(sharingConsumer), &apiv2.GetPipelineRequest{PipelineId: pipelineID})
	require.Error(t, err)
	assert.False(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied), "got %v", err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Internal), "got %v", err)
}

// UpdatePipeline validates every field before writing, so an invalid tag cannot
// leave a half-applied sharing change behind.
func TestUpdatePipelineSharingIsNotPartiallyApplied(t *testing.T) {
	f := newSharingFixture(t)
	pipelineID := f.uploadShared(t, "analytics")

	_, err := f.pipelineServer.UpdatePipeline(sharingUserContext(sharingOwner), &apiv2.UpdatePipelineRequest{Pipeline: &apiv2.Pipeline{
		PipelineId: pipelineID,
		Sharing:    &apiv2.PipelineSharing{Namespaces: []string{"prod"}},
		Tags:       map[string]string{"invalid.key": "value"},
	}})
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), "got %v", err)
	assert.Equal(t, []string{"analytics"}, f.storedSharing(t, pipelineID))
}
