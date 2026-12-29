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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authorizationv1 "k8s.io/api/authorization/v1"
)

type parentExperimentStore struct {
	storage.ExperimentStoreInterface
	err error
}

func (s parentExperimentStore) GetExperiment(string) (*model.Experiment, error) {
	return nil, s.err
}

type parentPipelineStore struct {
	storage.PipelineStoreInterface
	remainingReads int
	err            error
}

func (s *parentPipelineStore) GetPipeline(id string) (*model.Pipeline, error) {
	if s.remainingReads == 0 {
		return nil, s.err
	}
	s.remainingReads--
	return s.PipelineStoreInterface.GetPipeline(id)
}

func TestParentLookupErrors(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, true)
	cause := errors.New("private store details")
	for _, tc := range []struct {
		name     string
		err      error
		grpcCode codes.Code
		httpCode int
	}{
		{"query failed", util.NewInternalServerError(cause, "query failed"), codes.Internal, http.StatusInternalServerError},
		{"unavailable", util.NewUnavailableServerError(cause, "unavailable"), codes.Unavailable, http.StatusServiceUnavailable},
		{"missing", util.NewResourceNotFoundError("parent", DefaultFakeUUID), codes.InvalidArgument, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clients := resource.NewFakeClientManagerOrFatalV2()
			defer clients.Close()
			clients.SetExperimentStore(parentExperimentStore{clients.ExperimentStore(), tc.err})
			clients.SetPipelineStore(&parentPipelineStore{PipelineStoreInterface: clients.PipelineStore(), err: tc.err})
			manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})

			t.Run("legacy run", func(t *testing.T) {
				// A legacy run inherits its namespace from its parent experiment.
				run, err := clients.RunStore().CreateRun(&model.Run{
					UUID: DefaultFakeUUID, DisplayName: "legacy", ExperimentId: DefaultFakeUUID,
				})
				require.NoError(t, err)
				_, err = createRunServer(manager).GetRun(t.Context(), &apiv2.GetRunRequest{RunId: run.UUID})
				st := status.Convert(util.ToGRPCError(err))
				require.Equal(t, tc.grpcCode, st.Code())
				require.NotContains(t, st.Proto().String(), cause.Error())
			})

			t.Run("upload version", func(t *testing.T) {
				server := NewPipelineUploadServer(manager, &PipelineUploadServerOptions{})
				body, writer := setupWriter("")
				setWriterWithBuffer(FormFileKey, "pipeline.yaml", testIRPipeline, writer)
				resp := uploadPipeline("/apis/v2/pipelines/upload_version?pipelineid="+DefaultFakeUUID,
					bytes.NewReader(body.Bytes()), writer, server.UploadPipelineVersion)
				require.Equal(t, tc.httpCode, resp.Code)
				require.NotContains(t, resp.Body.String(), cause.Error())
			})
		})
	}
}

func TestUploadVersionAuthorizesWithOneParentRead(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, true)
	clients := resource.NewFakeClientManagerOrFatalV2()
	defer clients.Close()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
	parent, err := manager.CreatePipeline(&model.Pipeline{Name: "parent", Namespace: "team"})
	require.NoError(t, err)
	store := &parentPipelineStore{
		PipelineStoreInterface: clients.PipelineStore(), remainingReads: 1,
		err: util.NewUnavailableError("unexpected second parent read"),
	}
	clients.SetPipelineStore(store)
	reviews := &recordingSubjectAccessReviewClient{allowed: true}
	clients.SubjectAccessReviewClientFake = reviews
	response := uploadVersionForParent(clients, parent.UUID)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Zero(t, store.remainingReads)
	require.Len(t, reviews.requests, 1)
	require.Equal(t, "team", reviews.requests[0].Namespace)
	require.Equal(t, common.RbacResourceVerbCreate, reviews.requests[0].Verb)
}

func TestUploadVersionRejectsDeletingParent(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, true)
	clients := resource.NewFakeClientManagerOrFatalV2()
	defer clients.Close()
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
	parent, err := manager.CreatePipeline(&model.Pipeline{Name: "parent", Namespace: "team"})
	require.NoError(t, err)

	// Start deleting the parent after the namespace lookup, while authorization is in flight.
	reviews := &recordingSubjectAccessReviewClient{authorize: func(authorizationv1.ResourceAttributes) bool {
		require.NoError(t, clients.PipelineStore().UpdatePipelineStatus(parent.UUID, model.PipelineDeleting))
		return true
	}}
	clients.SubjectAccessReviewClientFake = reviews
	response := uploadVersionForParent(clients, parent.UUID)
	require.Len(t, reviews.requests, 1)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	versionID, err := clients.PipelineStore().GetAnyPipelineVersionID(parent.UUID)
	require.NoError(t, err)
	require.Empty(t, versionID)
}

func uploadVersionForParent(clients *resource.FakeClientManager, parentID string) *httptest.ResponseRecorder {
	manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
	server := NewPipelineUploadServer(manager, &PipelineUploadServerOptions{})
	body, writer := setupWriter("")
	setWriterWithBuffer(FormFileKey, "pipeline.yaml", v2SpecHelloWorld, writer)
	req := httptest.NewRequest(http.MethodPost, "/apis/v2/pipelines/upload_version?pipelineid="+parentID, body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set(common.GetKubeflowUserIDHeader(), common.GetKubeflowUserIDPrefix()+"user@example.com")
	response := httptest.NewRecorder()
	server.UploadPipelineVersion(response, req)
	return response
}
