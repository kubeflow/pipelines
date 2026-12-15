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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/structpb"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	sharingOwnerNamespace = "dev-ns"
	sharingOwner          = "dev@example.com"
	sharingConsumer       = "ba@example.com"
	sharingOutsider       = "outsider@example.com"
	sharingSystemNS       = "kfp-system-test"
)

// namespaceRBACReviewClient answers SubjectAccessReviews from a per-user,
// per-namespace verb table, like namespace-scoped RBAC, and records requests.
type namespaceRBACReviewClient struct {
	onReview func(*authorizationv1.ResourceAttributes)
	grants   map[string]map[string][]string // user -> namespace -> verbs
	requests []authorizationv1.SubjectAccessReviewSpec
	// unavailable makes reviews in these namespaces fail, like an outage.
	unavailable map[string]bool
}

func (c *namespaceRBACReviewClient) Create(_ context.Context, review *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	c.requests = append(c.requests, *review.Spec.DeepCopy())
	attributes := review.Spec.ResourceAttributes
	if c.onReview != nil {
		c.onReview(attributes)
	}
	if c.unavailable[attributes.Namespace] {
		return nil, errors.New("authorization service unavailable")
	}
	user := strings.TrimPrefix(review.Spec.User, common.GetKubeflowUserIDPrefix())
	allowed := false
	for _, verb := range c.grants[user][attributes.Namespace] {
		allowed = allowed || verb == attributes.Verb
	}
	return &authorizationv1.SubjectAccessReview{
		Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed, Reason: "namespace RBAC test table"},
	}, nil
}

func (c *namespaceRBACReviewClient) namespacesReviewedFor(user string) []string {
	var namespaces []string
	for _, request := range c.requests {
		if strings.TrimPrefix(request.User, common.GetKubeflowUserIDPrefix()) == user {
			namespaces = append(namespaces, request.ResourceAttributes.Namespace)
		}
	}
	return namespaces
}

// sharingFixture is a multi-user deployment where:
//   - dev owns dev-ns and has no permission in prod, analytics or the KFP namespace;
//   - ba has every pipeline verb, but only in analytics;
//   - outsider can read pipelines only in other.
type sharingFixture struct {
	clients        *resource.FakeClientManager
	uploadServer   PipelineUploadServer
	pipelineServer *PipelineServer
	reviews        *namespaceRBACReviewClient
}

func newSharingFixture(t *testing.T) *sharingFixture {
	t.Helper()
	for _, key := range []string{common.MultiUserMode, common.RequireNamespaceForPipelines, common.KubeflowUserIDHeader, common.PodNamespace} {
		previous := viper.Get(key)
		t.Cleanup(func() { viper.Set(key, previous) })
	}
	viper.Set(common.PodNamespace, sharingSystemNS)
	viper.Set(common.KubeflowUserIDHeader, "kubeflow-userid")
	viper.Set(common.RequireNamespaceForPipelines, false)
	viper.Set(common.MultiUserMode, false)

	clients, _ := setupClientManagerAndServer()
	t.Cleanup(func() { clients.Close() })
	reviews := &namespaceRBACReviewClient{grants: map[string]map[string][]string{
		sharingOwner: {sharingOwnerNamespace: {"create", "get", "list", "update", "delete"}},
		// Consumers are full members of their own namespace. Sharing must still
		// give them no write access to the owner's pipeline.
		sharingConsumer: {"analytics": {"create", "get", "list", "update", "delete"}},
		sharingOutsider: {"other": {"get", "list"}},
	}}
	clients.SubjectAccessReviewClientFake = reviews
	uploadServer := updateClientManager(clients, util.NewUUIDGenerator())
	viper.Set(common.MultiUserMode, true)
	return &sharingFixture{
		clients:        clients,
		uploadServer:   uploadServer,
		pipelineServer: createPipelineServer(uploadServer.resourceManager, nil),
		reviews:        reviews,
	}
}

func (f *sharingFixture) upload(t *testing.T, user string, query string) *httptest.ResponseRecorder {
	t.Helper()
	buffer, writer := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello-world.yaml", v2SpecHelloWorld, writer)
	request := httptest.NewRequest(http.MethodPost, "/apis/v2beta1/pipelines/upload?"+query, bytes.NewReader(buffer.Bytes()))
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("kubeflow-userid", common.GetKubeflowUserIDPrefix()+user)
	response := httptest.NewRecorder()
	f.uploadServer.UploadPipeline(response, request)
	return response
}

func (f *sharingFixture) uploadVersion(t *testing.T, user string, pipelineID string, query string) *httptest.ResponseRecorder {
	t.Helper()
	buffer, writer := setupWriter("")
	setWriterWithBuffer("uploadfile", "hello-world.yaml", v2SpecHelloWorld, writer)
	request := httptest.NewRequest(http.MethodPost, "/apis/v2beta1/pipelines/upload_version?pipelineid="+pipelineID+"&"+query, bytes.NewReader(buffer.Bytes()))
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("kubeflow-userid", common.GetKubeflowUserIDPrefix()+user)
	response := httptest.NewRecorder()
	f.uploadServer.UploadPipelineVersion(response, request)
	return response
}

func sharingUserContext(user string) context.Context {
	return metadata.NewIncomingContext(context.Background(),
		metadata.New(map[string]string{"kubeflow-userid": common.GetKubeflowUserIDPrefix() + user}))
}

func decodeUploadedPipeline(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var uploaded map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &uploaded))
	return uploaded
}

// TestUploadPipelineSharedWithConsumerNamespacesWithoutAdmin is the regression
// test for shared-pipeline authoring after #14352. A developer who can only
// create pipelines in their own namespace must be able to publish a pipeline to
// selected consumer namespaces without any administrator-granted permission in
// the KFP system namespace or in the consumer namespaces. Consumers read and run
// it; the global (all-namespace) path stays gated by the KFP system namespace.
func TestUploadPipelineSharedWithConsumerNamespacesWithoutAdmin(t *testing.T) {
	f := newSharingFixture(t)

	// The security fix stays intact: a global shared upload still needs
	// permission in the KFP system namespace, which dev does not have.
	global := f.upload(t, sharingOwner, "name=global-pipeline")
	assert.Equal(t, http.StatusForbidden, global.Code, global.Body.String())
	assert.Contains(t, global.Body.String(), `namespace \"`+sharingSystemNS+`\"`)

	uploaded := decodeUploadedPipeline(t, f.upload(t, sharingOwner,
		"name=training&namespace="+sharingOwnerNamespace+"&shared_namespaces=prod,analytics"))
	pipelineID, _ := uploaded["pipeline_id"].(string)
	require.NotEmpty(t, pipelineID)
	assert.Equal(t, map[string]any{"namespaces": []any{"analytics", "prod"}}, uploaded["sharing"],
		"the upload response reports the normalized consumer namespaces")
	// The uploader is authorized only against the owner namespace: publishing
	// requires no permission in the consumer namespaces.
	ownerReviews := f.reviews.namespacesReviewedFor(sharingOwner)
	assert.NotContains(t, ownerReviews, "prod")
	assert.NotContains(t, ownerReviews, "analytics")

	// A consumer with read access only in analytics can see the pipeline...
	consumerContext := sharingUserContext(sharingConsumer)
	got, err := f.pipelineServer.GetPipeline(consumerContext, &apiv2.GetPipelineRequest{PipelineId: pipelineID})
	require.NoError(t, err)
	assert.Equal(t, sharingOwnerNamespace, got.GetNamespace(), "the owner namespace is unchanged by sharing")

	// ...and run its latest version (recurring runs reference the pipeline ID),
	// or a pinned version, in analytics.
	version, err := f.uploadServer.resourceManager.GetDefaultPipelineVersion(pipelineID)
	require.NoError(t, err)
	versionID := version.UUID
	assert.NoError(t, canAccessReferencedPipeline(consumerContext, f.uploadServer.resourceManager,
		&model.PipelineSpec{PipelineId: pipelineID}, "analytics"))
	assert.NoError(t, canAccessReferencedPipeline(consumerContext, f.uploadServer.resourceManager,
		&model.PipelineSpec{PipelineId: pipelineID, PipelineVersionId: versionID}, "analytics"))

	// A namespace the pipeline is not shared with can neither read nor run it.
	outsiderContext := sharingUserContext(sharingOutsider)
	_, err = f.pipelineServer.GetPipeline(outsiderContext, &apiv2.GetPipelineRequest{PipelineId: pipelineID})
	assertRefusalOmits(t, err, codes.PermissionDenied, sharingOwnerNamespace)
	assert.Error(t, canAccessReferencedPipeline(outsiderContext, f.uploadServer.resourceManager,
		&model.PipelineSpec{PipelineId: pipelineID}, "other"))
}

func TestSharingVersionAccess(t *testing.T) {
	f := newSharingFixture(t)
	id := f.uploadShared(t, "analytics,prod")
	v, err := f.uploadServer.resourceManager.GetDefaultPipelineVersion(id)
	require.NoError(t, err)
	check := func(user string, allowed bool) {
		t.Helper()
		ctx := sharingUserContext(user)
		_, getErr := f.pipelineServer.GetPipelineVersion(ctx, &apiv2.GetPipelineVersionRequest{PipelineVersionId: v.UUID})
		versions, listErr := f.pipelineServer.ListPipelineVersions(ctx, &apiv2.ListPipelineVersionsRequest{PipelineId: id})
		if allowed {
			assert.NoError(t, getErr)
			assert.NoError(t, listErr)
			assert.Len(t, versions.GetPipelineVersions(), 1)
		} else {
			assert.Error(t, getErr)
			assert.Error(t, listErr)
		}
	}
	check(sharingConsumer, true)
	check(sharingOutsider, false)
	_, err = f.uploadServer.resourceManager.UpdatePipeline(id, "", nil, []string{})
	require.NoError(t, err)
	check(sharingConsumer, false)
}

func TestSharingOwnerLookup(t *testing.T) {
	f := newSharingFixture(t)
	foreign := f.uploadShared(t, "analytics,prod")
	ctx := sharingUserContext(sharingConsumer)
	got, err := f.pipelineServer.GetPipeline(ctx, &apiv2.GetPipelineRequest{PipelineId: foreign})
	require.NoError(t, err)
	assert.Nil(t, got.Sharing)
	local := decodeUploadedPipeline(t, f.upload(t, sharingConsumer, "name=training&namespace=analytics"))
	byName, err := f.pipelineServer.GetPipelineByName(ctx, &apiv2.GetPipelineByNameRequest{Name: "training", Namespace: "analytics"})
	require.NoError(t, err)
	assert.Equal(t, local["pipeline_id"], byName.PipelineId)
	page, err := f.pipelineServer.ListPipelines(ctx, &apiv2.ListPipelinesRequest{Namespace: "analytics"})
	require.NoError(t, err)
	require.Len(t, page.Pipelines, 1)
	assert.Equal(t, byName.PipelineId, page.Pipelines[0].PipelineId)
}

func TestSharingEmptyMultipart(t *testing.T) {
	f := newSharingFixture(t)
	for _, value := range []string{"", "analytics,", ",prod", "analytics,,prod"} {
		resp := f.upload(t, sharingOwner, "namespace=dev-ns&name=training&shared_namespaces="+value)
		assert.Equal(t, http.StatusBadRequest, resp.Code)
		assert.Contains(t, resp.Body.String(), "invalid consumer namespace")
	}
}

func TestSharingRollback(t *testing.T) {
	f := newSharingFixture(t)
	id := f.uploadShared(t, "analytics")
	before, err := f.clients.PipelineStore().GetPipeline(id)
	require.NoError(t, err)
	_, err = f.clients.DB().Exec("CREATE TRIGGER fail_grants BEFORE INSERT ON pipeline_shared_namespaces BEGIN SELECT RAISE(ABORT, 'injected grant failure'); END")
	require.NoError(t, err)
	_, err = f.uploadServer.resourceManager.UpdatePipeline(id, "changed", map[string]string{"env": "prod"}, []string{"prod"})
	require.ErrorContains(t, err, "injected grant failure")
	after, err := f.clients.PipelineStore().GetPipeline(id)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestSharingLatestResolvedBeforeReview(t *testing.T) {
	f := newSharingFixture(t)
	id := f.uploadShared(t, "analytics")
	rm := f.uploadServer.resourceManager
	v, err := rm.GetDefaultPipelineVersion(id)
	require.NoError(t, err)
	run := &model.Run{DisplayName: "training", Namespace: "analytics", PipelineSpec: model.PipelineSpec{PipelineId: id}}
	reviewed := false
	f.reviews.onReview = func(a *authorizationv1.ResourceAttributes) {
		if a.Resource == common.RbacResourceTypePipelines && a.Verb == "get" {
			reviewed = true
			assert.Equal(t, v.UUID, run.PipelineVersionId)
		}
	}
	f.reviews.grants[sharingConsumer]["analytics"] = []string{"create"}
	_, err = NewRunServer(rm, &RunServerOptions{}).createRun(sharingUserContext(sharingConsumer), run)
	require.Error(t, err)
	require.True(t, reviewed, err)
}

func TestSharingMetadataWithDeploymentWideReads(t *testing.T) {
	f := newSharingFixture(t)
	id := f.uploadShared(t, "analytics,prod")
	old := viper.Get(common.MultiUserModeSharedReadAccess)
	viper.Set(common.MultiUserModeSharedReadAccess, true)
	t.Cleanup(func() { viper.Set(common.MultiUserModeSharedReadAccess, old) })
	for _, user := range []string{sharingOwner, sharingConsumer, sharingOutsider} {
		ctx := sharingUserContext(user)
		got, err := f.pipelineServer.GetPipeline(ctx, &apiv2.GetPipelineRequest{PipelineId: id})
		require.NoError(t, err)
		named, err := f.pipelineServer.GetPipelineByName(ctx, &apiv2.GetPipelineByNameRequest{Namespace: sharingOwnerNamespace, Name: "training"})
		require.NoError(t, err)
		page, err := f.pipelineServer.ListPipelines(ctx, &apiv2.ListPipelinesRequest{Namespace: sharingOwnerNamespace})
		require.NoError(t, err)
		require.Len(t, page.Pipelines, 1)
		for _, p := range []*apiv2.Pipeline{got, named, page.Pipelines[0]} {
			if user == sharingOwner {
				assert.Equal(t, []string{"analytics", "prod"}, p.GetSharing().GetNamespaces())
			} else {
				assert.Nil(t, p.Sharing)
			}
		}
	}
}

func TestSharingConsumerExecutions(t *testing.T) {
	initEnvVars()
	f := newSharingFixture(t)
	// The scheduled workflow fake always returns ns1.
	f.reviews.grants[sharingConsumer]["ns1"] = []string{"create", "get", "list"}
	id := f.uploadShared(t, "aaa,ns1,prod")
	ctx := sharingUserContext(sharingConsumer)
	rm := f.uploadServer.resourceManager
	exp, err := rm.CreateExperiment(&model.Experiment{Name: "team", Namespace: "ns1"})
	require.NoError(t, err)
	var reviews []string
	f.reviews.onReview = func(a *authorizationv1.ResourceAttributes) {
		if a.Resource == common.RbacResourceTypePipelines && a.Verb == "get" {
			reviews = append(reviews, a.Namespace)
		}
	}
	ref := &apiv2.PipelineVersionReference{PipelineId: id}
	config := &apiv2.RuntimeConfig{PipelineRoot: "s3://bucket/root", Parameters: map[string]*structpb.Value{"param1": structpb.NewStringValue("world")}}
	runs := createRunServer(rm)
	run, err := runs.CreateRun(ctx, &apiv2.CreateRunRequest{Run: &apiv2.Run{DisplayName: "consumer", ExperimentId: exp.UUID, Namespace: "ns1", PipelineSource: &apiv2.Run_PipelineVersionReference{PipelineVersionReference: ref}, RuntimeConfig: config}})
	require.NoError(t, err)
	require.NotEmpty(t, run.RunId)
	assert.Equal(t, []string{"ns1"}, reviews)
	reviews = nil
	job, err := createJobServer(rm).CreateRecurringRun(ctx, &apiv2.CreateRecurringRunRequest{RecurringRun: &apiv2.RecurringRun{
		DisplayName: "daily", Namespace: "ns1", ExperimentId: exp.UUID, Mode: apiv2.RecurringRun_ENABLE, MaxConcurrency: 1,
		Trigger:        &apiv2.Trigger{Trigger: &apiv2.Trigger_PeriodicSchedule{PeriodicSchedule: &apiv2.PeriodicSchedule{IntervalSecond: 3600}}},
		PipelineSource: &apiv2.RecurringRun_PipelineVersionReference{PipelineVersionReference: ref}, RuntimeConfig: config}})
	require.NoError(t, err)
	require.NotEmpty(t, job.RecurringRunId)
	assert.Equal(t, []string{"ns1"}, reviews)
	_, err = rm.UpdatePipeline(id, "", nil, []string{"aaa", "prod"})
	require.NoError(t, err)
	reviews = nil
	before := f.clients.ExecClientFake.GetWorkflowCount()
	_, err = runs.CreateRun(ctx, &apiv2.CreateRunRequest{Run: &apiv2.Run{DisplayName: "revoked-tick", RecurringRunId: job.RecurringRunId}})
	require.ErrorContains(t, err, "referenced pipeline")
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied), err)
	assert.LessOrEqual(t, len(reviews), 1)
	assert.Equal(t, before, f.clients.ExecClientFake.GetWorkflowCount())

	t.Run("cluster-wide reader after revocation", func(t *testing.T) {
		const controller = "controller@example.com"
		f.reviews.grants[controller] = map[string][]string{
			"ns1": {"create", "get", "list"}, sharingOwnerNamespace: {"get"},
		}
		reviews = nil
		_, err := runs.CreateRun(sharingUserContext(controller), &apiv2.CreateRunRequest{Run: &apiv2.Run{
			DisplayName: "controller-tick", RecurringRunId: job.RecurringRunId,
		}})
		assert.Equal(t, []string{sharingOwnerNamespace}, reviews)
		require.ErrorContains(t, err, "A private pipeline can only be referenced")
		assert.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied), err)
		assert.Equal(t, before, f.clients.ExecClientFake.GetWorkflowCount())
	})
}

func TestSharingListRedactsWithoutOwnerReviews(t *testing.T) {
	f := newSharingFixture(t)
	f.uploadShared(t, "analytics,prod")
	f.reviews.grants[sharingConsumer][sharingOwnerNamespace] = []string{"list"}
	page, err := f.pipelineServer.ListPipelines(sharingUserContext(sharingConsumer), &apiv2.ListPipelinesRequest{Namespace: "analytics", IncludeSharedWithNamespace: true})
	require.NoError(t, err)
	require.Len(t, page.Pipelines, 1)
	assert.Nil(t, page.Pipelines[0].Sharing)
	assert.Equal(t, []string{"analytics"}, f.reviews.namespacesReviewedFor(sharingConsumer))
}

func TestSharingUploadRequiresNamespace(t *testing.T) {
	f := newSharingFixture(t)
	viper.Set(common.RequireNamespaceForPipelines, true)
	resp := f.upload(t, sharingOwner, "name=training")
	require.Equal(t, http.StatusBadRequest, resp.Code)
	assert.Contains(t, resp.Header().Get("Content-Type"), "text/plain")
	assert.Contains(t, resp.Body.String(), "Namespace is required")
}
