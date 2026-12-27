// Copyright 2018 The Kubeflow Authors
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

/*
Package server contains the implementation of the pipeline upload server.
*/
package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/golang/glog"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/validation"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	authorizationv1 "k8s.io/api/authorization/v1"
)

const (
	FormFileKey                 = "uploadfile"
	NameQueryStringKey          = "name"
	DisplayNameQueryStringKey   = "display_name"
	DescriptionQueryStringKey   = "description"
	NamespaceStringQuery        = "namespace"
	TagsQueryStringKey          = "tags"
	CodeSourceURLQueryStringKey = "code_source_url"
	// Pipeline Id in the query string specifies a pipeline when creating versions.
	PipelineKey = "pipelineid"
)

// Metric variables. Please prefix the metric names with pipeline_upload_ or pipeline_version_upload_.
var (
	uploadPipelineRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_upload_requests",
		Help: "The number of pipeline upload requests",
	})

	uploadPipelineVersionRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_version_upload_requests",
		Help: "The number of pipeline version upload requests",
	})

	// TODO(jingzhang36): error count and success count.
)

type PipelineUploadServerOptions struct {
	CollectMetrics bool `json:"collect_metrics,omitempty"`
	// DefaultNamespace string `default:"" json:"default_namespace,omitempty"`
}

type PipelineUploadServer struct {
	resourceManager *resource.ResourceManager
	options         *PipelineUploadServerOptions
}

// Creates a pipeline and a pipeline version.
// HTTP multipart endpoint for uploading pipeline file.
// https://www.w3.org/Protocols/rfc1341/7_2_Multipart.html
// This endpoint is not exposed through grpc endpoint, since grpc-gateway can't convert the gRPC
// endpoint to the HTTP endpoint.
// See https://github.com/grpc-ecosystem/grpc-gateway/issues/500
// Thus we create the HTTP endpoint directly and using swagger to auto generate the HTTP client.
func (s *PipelineUploadServer) UploadPipeline(w http.ResponseWriter, r *http.Request) {
	if s.options.CollectMetrics {
		uploadPipelineRequests.Inc()
		uploadPipelineVersionRequests.Inc()
	}

	glog.Infof("Upload pipeline called")
	file, header, err := r.FormFile(FormFileKey)
	if err != nil {
		glog.Errorf("Failed to read pipeline from file: %v", err)
		s.writePipelineReadError(w, err, "Failed to read pipeline from file")
		return
	}
	defer file.Close()

	pipelineFile, err := ReadPipelineFileWithConfiguredLimits(header.Filename, file)
	if err != nil {
		glog.Errorf("Failed to read a pipeline spec file: %v", err)
		s.writePipelineReadError(w, err, "Failed to read a pipeline spec file")
		return
	}

	pipelineNamespace := r.URL.Query().Get(NamespaceStringQuery)
	if err := validation.ValidateFieldLength("Pipeline", "Namespace", pipelineNamespace); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	pipelineNamespace = s.resourceManager.ReplaceNamespace(pipelineNamespace)
	err = validation.ValidateNamespaceRequired(pipelineNamespace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: pipelineNamespace,
		Verb:      common.RbacResourceVerbCreate,
	}
	err = s.canUploadVersionedPipeline(r, "", resourceAttributes)
	if err != nil {
		glog.Errorf("Failed to create a pipeline due to authorization error: %v", err)
		s.writeErrorToResponse(w, http.StatusBadRequest, pipelineUploadAuthorizationError(err, resourceAttributes.Namespace, s.resourceManager.IsEmptyNamespace(pipelineNamespace)))
		return
	}

	fileNameQueryString := r.URL.Query().Get(NameQueryStringKey)
	displayNameQueryString := r.URL.Query().Get(DisplayNameQueryStringKey)
	pipelineName := buildPipelineName(fileNameQueryString, displayNameQueryString, header.Filename)
	displayName := displayNameQueryString
	if displayName == "" {
		displayName = pipelineName
	}

	pipeline := &model.Pipeline{
		Name:        pipelineName,
		DisplayName: displayName,
		Description: model.LargeText(r.URL.Query().Get(DescriptionQueryStringKey)),
		Namespace:   pipelineNamespace,
	}

	// Parse optional tags query parameter (JSON-encoded map, e.g., ?tags={"team":"ml-ops","env":"prod"})
	tagsParam := r.URL.Query().Get(TagsQueryStringKey)
	if tagsParam != "" {
		var tags map[string]string
		if err := json.Unmarshal([]byte(tagsParam), &tags); err != nil {
			glog.Errorf("Failed to parse tags query parameter: %v", err)
			s.writeErrorToResponse(w, http.StatusBadRequest, errors.New("Failed to parse tags query parameter. Expected JSON object with string keys and values"))
			return
		}
		pipeline.Tags = tags
	}

	pipelineVersion := &model.PipelineVersion{
		Name:          pipeline.Name,
		DisplayName:   pipeline.DisplayName,
		Description:   pipeline.Description,
		PipelineSpec:  model.LargeText(pipelineFile),
		CodeSourceUrl: r.URL.Query().Get(CodeSourceURLQueryStringKey),
	}

	if err := validation.ValidateFieldLength("Pipeline", "Name", pipeline.Name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	newPipeline, _, err := s.resourceManager.CreatePipelineAndPipelineVersion(pipeline, pipelineVersion)
	if err != nil {
		if util.IsUserErrorCodeMatch(err, codes.AlreadyExists) {
			glog.Errorf("Failed to create a pipeline and a pipeline version. The pipeline already exists: %v", err)
			s.writeErrorToResponse(w, http.StatusConflict, errors.New("Failed to create a pipeline and a pipeline version"))
			return
		}
		if util.IsUserErrorCodeMatch(err, codes.InvalidArgument) {
			glog.Errorf("Failed to create a pipeline and a pipeline version: %v", err)
			s.writeErrorToResponse(w, http.StatusBadRequest, errors.New(err.(*util.UserError).ExternalMessage()))
			return
		}
		glog.Errorf("Failed to create a pipeline and a pipeline version: %v", err)
		s.writeErrorToResponse(w, http.StatusInternalServerError, errors.New("Failed to create a pipeline and a pipeline version"))
		return
	}

	if s.options.CollectMetrics {
		pipelineCount.Inc()
		pipelineVersionCount.Inc()
	}

	messageToMarshal := toAPIPipeline(newPipeline)

	// Marshal the message to bytes
	marshaler := &protojson.MarshalOptions{
		UseProtoNames: true,
		// Note: Default behavior in protojson is to output enum names (strings).
	}
	data, err := marshaler.Marshal(messageToMarshal)
	if err != nil {
		glog.Errorf("Failed to create a pipeline. Marshaling error: %v", err)
		s.writeErrorToResponse(w, http.StatusInternalServerError, errors.New("Failed to create a pipeline"))
		return
	}
	_, err = w.Write(data)
	if err != nil {
		glog.Errorf("Failed to create a pipeline. Write error: %v", err)
		s.writeErrorToResponse(w, http.StatusInternalServerError, errors.New("Failed to create a pipeline"))
		return
	}
}

// Creates a pipeline version under an existing pipeline.
// HTTP multipart endpoint for uploading pipeline version file.
// https://www.w3.org/Protocols/rfc1341/7_2_Multipart.html
// This endpoint is not exposed through grpc endpoint, since grpc-gateway can't convert the gRPC
// endpoint to the HTTP endpoint.
// See https://github.com/grpc-ecosystem/grpc-gateway/issues/500
// Thus we create the HTTP endpoint directly and using swagger to auto generate the HTTP client.
func (s *PipelineUploadServer) UploadPipelineVersion(w http.ResponseWriter, r *http.Request) {
	if s.options.CollectMetrics {
		uploadPipelineVersionRequests.Inc()
	}

	glog.Infof("Upload pipeline version called")
	file, header, err := r.FormFile(FormFileKey)
	if err != nil {
		glog.Errorf("Failed to create a pipeline version. Error parsing pipeline spec filename: %v", err)
		s.writePipelineReadError(w, err, "Failed to create a pipeline version")
		return
	}
	defer file.Close()

	pipelineFile, err := ReadPipelineFileWithConfiguredLimits(header.Filename, file)
	if err != nil {
		glog.Errorf("Failed to create a pipeline version. Error reading pipeline spec file: %v", err)
		s.writePipelineReadError(w, err, "Failed to create a pipeline version")
		return
	}
	pipelineID := r.URL.Query().Get(PipelineKey)
	if pipelineID == "" {
		glog.Errorf("Failed to create a pipeline version. Error reading pipeline id")
		s.writeErrorToResponse(w, http.StatusBadRequest, errors.New("Failed to create a pipeline version"))
		return
	}

	versionNameQueryString := r.URL.Query().Get(NameQueryStringKey)
	versionDisplayNameQueryString := r.URL.Query().Get(DisplayNameQueryStringKey)
	pipelineVersionName := buildPipelineName(versionNameQueryString, versionDisplayNameQueryString, header.Filename)

	displayName := versionDisplayNameQueryString
	if displayName == "" {
		displayName = pipelineVersionName
	}

	// Validate PipelineVersion name length
	if err := validation.ValidateFieldLength("PipelineVersion", "Name", pipelineVersionName); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	namespace, err := s.resourceManager.FetchNamespaceFromPipelineId(pipelineID)
	if err != nil {
		glog.Errorf("Failed to create a pipeline version. Error reading namespace: %v", err)
		s.writeErrorToResponse(w, http.StatusBadRequest, errors.New("Failed to create a pipeline version"))
		return
	}

	err = validation.ValidateNamespaceRequired(namespace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Verb:      common.RbacResourceVerbCreate,
	}
	err = s.canUploadVersionedPipeline(r, pipelineID, resourceAttributes)
	if err != nil {
		glog.Errorf("Failed to create a pipeline version. Authorization error: %v", err)
		s.writeErrorToResponse(w, http.StatusBadRequest, pipelineUploadAuthorizationError(err, resourceAttributes.Namespace, s.resourceManager.IsEmptyNamespace(namespace)))
		return
	}

	// Parse optional tags query parameter (JSON-encoded map, e.g., ?tags={"team":"ml-ops","env":"prod"})
	var versionTags map[string]string
	tagsParam := r.URL.Query().Get(TagsQueryStringKey)
	if tagsParam != "" {
		if err := json.Unmarshal([]byte(tagsParam), &versionTags); err != nil {
			glog.Errorf("Failed to parse tags query parameter: %v", err)
			s.writeErrorToResponse(w, http.StatusBadRequest, errors.New("Failed to parse tags query parameter. Expected JSON object with string keys and values"))
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")

	newPipelineVersion, err := s.resourceManager.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:          pipelineVersionName,
			DisplayName:   displayName,
			Description:   model.LargeText(r.URL.Query().Get(DescriptionQueryStringKey)),
			PipelineId:    pipelineID,
			PipelineSpec:  model.LargeText(pipelineFile),
			CodeSourceUrl: r.URL.Query().Get(CodeSourceURLQueryStringKey),
			Tags:          versionTags,
		},
	)
	if err != nil {
		if util.IsUserErrorCodeMatch(err, codes.AlreadyExists) {
			glog.Errorf("Failed to create a pipeline version. The pipeline already exists: %v", err)
			s.writeErrorToResponse(w, http.StatusConflict, errors.New("Failed to create a pipeline version"))
			return
		}
		if util.IsUserErrorCodeMatch(err, codes.InvalidArgument) {
			glog.Errorf("Failed to create a pipeline version: %v", err)
			s.writeErrorToResponse(w, http.StatusBadRequest, errors.New(err.(*util.UserError).ExternalMessage()))
			return
		}
		glog.Errorf("Failed to create a pipeline version: %v", err)
		s.writeErrorToResponse(w, http.StatusInternalServerError, errors.New("Failed to create a pipeline version"))
		return
	}

	messageToMarshal := toAPIPipelineVersion(newPipelineVersion)
	// Marshal the message to bytes
	marshaler := &protojson.MarshalOptions{
		UseProtoNames: true,
		// Note: Default behavior in protojson is to output enum names (strings).
	}
	data, err := marshaler.Marshal(messageToMarshal)
	if err != nil {
		glog.Errorf("Failed to create a pipeline version. Marshaling error: %v", err)
		s.writeErrorToResponse(w, http.StatusInternalServerError, errors.New("Failed to create a pipeline version"))
		return
	}
	_, err = w.Write(data)
	if err != nil {
		glog.Errorf("Failed to create a pipeline version. Write error: %v", err)
		s.writeErrorToResponse(w, http.StatusInternalServerError, errors.New("Failed to create a pipeline version"))
		return
	}

	if s.options.CollectMetrics {
		pipelineVersionCount.Inc()
	}
}

func (s *PipelineUploadServer) canUploadVersionedPipeline(r *http.Request, pipelineID string, resourceAttributes *authorizationv1.ResourceAttributes) error {
	if !common.IsMultiUserMode() {
		// Skip authorization if not multi-user mode.
		return nil
	}
	if len(pipelineID) > 0 {
		namespace, err := s.resourceManager.FetchNamespaceFromPipelineId(pipelineID)
		if err != nil {
			return util.Wrap(err, "Failed to authorize with the Pipeline ID")
		}
		if len(resourceAttributes.Namespace) == 0 {
			resourceAttributes.Namespace = namespace
		}
	}
	if s.resourceManager.IsEmptyNamespace(resourceAttributes.Namespace) {
		// Shared-pipeline writes require authorization in the KFP system namespace.
		resourceAttributes.Namespace = common.GetPodNamespace()
	}

	resourceAttributes.Group = common.RbacPipelinesGroup
	resourceAttributes.Version = common.RbacPipelinesVersion
	resourceAttributes.Resource = common.RbacResourceTypePipelines

	md := metadata.MD{}
	for key, values := range r.Header {
		md.Set(key, values...)
	}
	ctx := metadata.NewIncomingContext(r.Context(), md)

	err := s.resourceManager.IsAuthorized(ctx, resourceAttributes)
	if err != nil {
		return util.Wrap(err, "Authorization Failure")
	}
	return nil
}

// Keep authentication and authorization infrastructure details in the server logs.
// The upload endpoints retain their existing HTTP status while providing a safe
// description of the permission or client configuration that needs attention.
func pipelineUploadAuthorizationError(err error, namespace string, shared bool) error {
	if util.IsUserErrorCodeMatch(err, codes.Unauthenticated) {
		return errors.New("Pipeline upload authentication failed. Authenticate the client and retry; ask your administrator to verify the authentication configuration if the problem persists")
	}
	if !util.IsUserErrorCodeMatch(err, codes.PermissionDenied) {
		return errors.New("Pipeline upload authorization could not be completed. Retry later; ask your administrator to check the API server authorization logs if the problem persists")
	}
	if shared {
		return fmt.Errorf("shared pipeline upload denied: permission to create pipelines.pipelines.kubeflow.org in namespace %q is required. For a private pipeline, specify your user namespace when uploading a new pipeline; version uploads inherit their parent pipeline's namespace", namespace)
	}
	return fmt.Errorf("pipeline upload denied: permission to create pipelines.pipelines.kubeflow.org in namespace %q is required. For a new pipeline, check the upload namespace; version uploads inherit their parent pipeline's namespace. Ask your administrator for permission in the applicable namespace", namespace)
}

// writePipelineReadError exposes only known size-limit details, never arbitrary
// parser, filesystem, or transport errors.
func (s *PipelineUploadServer) writePipelineReadError(w http.ResponseWriter, err error, fallback string) {
	var limitErr *common.SizeLimitError
	if errors.As(err, &limitErr) {
		s.writeErrorToResponse(w, http.StatusRequestEntityTooLarge, limitErr)
		return
	}
	// FormFile can fail while spooling or reopening the file on the server.
	var pathErr *os.PathError
	if errors.As(err, &pathErr) || util.IsUserErrorCodeMatch(err, codes.Internal) || util.IsUserErrorCodeMatch(err, codes.DeadlineExceeded) {
		s.writeErrorToResponse(w, http.StatusInternalServerError, fmt.Errorf("failed to read the uploaded pipeline. Retry later"))
		return
	}
	s.writeErrorToResponse(w, http.StatusBadRequest, errors.New(fallback))
}

func (s *PipelineUploadServer) writeErrorToResponse(w http.ResponseWriter, code int, err error) {
	glog.Errorf("Failed to upload pipelines. Error: %+v", err)
	w.WriteHeader(code)
	errorResponse := &apiError{ErrorMessage: err.Error(), ErrorDetails: fmt.Sprintf("%+v", err)}
	errBytes, err := json.Marshal(errorResponse)
	if err != nil {
		w.Write([]byte("Error uploading pipeline"))
	}
	w.Write(errBytes)
}

func NewPipelineUploadServer(resourceManager *resource.ResourceManager, options *PipelineUploadServerOptions) *PipelineUploadServer {
	return &PipelineUploadServer{resourceManager: resourceManager, options: options}
}
