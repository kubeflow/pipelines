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
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/golang/glog"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"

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
	FormFileKey               = "uploadfile"
	NameQueryStringKey        = "name"
	DisplayNameQueryStringKey = "display_name"
	DescriptionQueryStringKey = "description"
	NamespaceStringQuery      = "namespace"
	TagsQueryStringKey        = "tags"
	// SharedNamespacesQueryStringKey lists consumer namespaces for a new private
	// pipeline: repeat the parameter or separate namespaces with commas.
	SharedNamespacesQueryStringKey = "shared_namespaces"
	CodeSourceURLQueryStringKey    = "code_source_url"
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
	pipelineNamespace := r.URL.Query().Get(NamespaceStringQuery)
	if err := validation.ValidateFieldLength("Pipeline", "Namespace", pipelineNamespace); err != nil {
		discardRejectedUpload(w, r)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	pipeline := &model.Pipeline{Namespace: pipelineNamespace, SharedNamespaces: sharedNamespacesFromQuery(r)}
	err := normalizePipelineCreate(s.resourceManager, pipeline)
	pipelineNamespace = pipeline.Namespace
	if err != nil {
		discardRejectedUpload(w, r)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: pipelineNamespace,
		Verb:      common.RbacResourceVerbCreate,
	}
	err = s.canUploadVersionedPipeline(r, resourceAttributes)
	if err != nil {
		glog.Errorf("Failed to create a pipeline due to authorization error: %v", err)
		discardRejectedUpload(w, r)
		status, publicErr := pipelineUploadAuthorizationError(err, resourceAttributes.Namespace, s.resourceManager.IsEmptyNamespace(pipelineNamespace))
		s.writeErrorToResponse(w, status, publicErr)
		return
	}

	filename, pipelineFile, err := readPipelineUpload(r)
	if err != nil {
		s.writePipelineReadError(w, err, "Failed to read pipeline from file")
		return
	}
	fileNameQueryString := r.URL.Query().Get(NameQueryStringKey)
	displayNameQueryString := r.URL.Query().Get(DisplayNameQueryStringKey)
	pipelineName := buildPipelineName(fileNameQueryString, displayNameQueryString, filename)
	displayName := displayNameQueryString
	if displayName == "" {
		displayName = pipelineName
	}

	pipeline.Name = pipelineName
	pipeline.DisplayName = displayName
	pipeline.Description = model.LargeText(r.URL.Query().Get(DescriptionQueryStringKey))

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
	pipelineID := r.URL.Query().Get(PipelineKey)
	if pipelineID == "" {
		glog.Errorf("Failed to create a pipeline version. Error reading pipeline id")
		discardRejectedUpload(w, r)
		s.writeErrorToResponse(w, http.StatusBadRequest, errors.New("Failed to create a pipeline version"))
		return
	}

	if sharedNamespacesFromQuery(r) != nil {
		discardRejectedUpload(w, r)
		s.writeErrorToResponse(w, http.StatusBadRequest, errors.New("Failed to create a pipeline version. Versions inherit their pipeline's sharing; update the pipeline to change it"))
		return
	}

	parent, err := s.resourceManager.GetPipeline(pipelineID)
	if err != nil {
		discardRejectedUpload(w, r)
		publicErr := parentLookupError("pipeline", err)
		s.writeErrorToResponse(w, runtime.HTTPStatusFromCode(publicErr.ExternalStatusCode()), publicErr)
		return
	}

	err = validation.ValidateNamespaceRequired(parent.Namespace)
	if err != nil {
		discardRejectedUpload(w, r)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: parent.Namespace,
		Name:      parent.Name,
		Verb:      common.RbacResourceVerbCreate,
	}
	err = s.canUploadVersionedPipeline(r, resourceAttributes)
	if err != nil {
		glog.Errorf("Failed to create a pipeline version. Authorization error: %v", err)
		discardRejectedUpload(w, r)
		status, publicErr := pipelineUploadAuthorizationError(err, "", false)
		s.writeErrorToResponse(w, status, publicErr)
		return
	}

	filename, pipelineFile, err := readPipelineUpload(r)
	if err != nil {
		s.writePipelineReadError(w, err, "Failed to create a pipeline version")
		return
	}
	versionNameQueryString := r.URL.Query().Get(NameQueryStringKey)
	versionDisplayNameQueryString := r.URL.Query().Get(DisplayNameQueryStringKey)
	pipelineVersionName := buildPipelineName(versionNameQueryString, versionDisplayNameQueryString, filename)

	displayName := versionDisplayNameQueryString
	if displayName == "" {
		displayName = pipelineVersionName
	}

	// Validate PipelineVersion name length
	if err := validation.ValidateFieldLength("PipelineVersion", "Name", pipelineVersionName); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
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

// Some HTTP/1 clients finish writing the request before reading the response.
// Closing early can give them a broken pipe instead of the API error. Discard
// fixed-length bodies without parsing or spooling the form. Never prompt a
// client waiting for 100 Continue to start sending, or wait on an open stream.
func discardRejectedUpload(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor != 1 || r.ContentLength <= 0 || r.Header.Get("Expect") != "" {
		return
	}
	// FormFile rejects these requests from the headers alone.
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return
	}
	// Draining is best effort. Never delay the denial indefinitely or let
	// net/http attempt another drain when we cannot finish this one.
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		w.Header().Set("Connection", "close")
		return
	}
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		w.Header().Set("Connection", "close")
		return
	}
	// A completed upload can reuse the connection.
	if err := controller.SetReadDeadline(time.Time{}); err != nil {
		w.Header().Set("Connection", "close")
	}
}

func readPipelineUpload(r *http.Request) (string, []byte, error) {
	file, header, err := r.FormFile(FormFileKey)
	if r.MultipartForm != nil {
		// The router passes a request copy. net/http cannot see or clean
		// temporary files created when that copy parses the multipart form.
		defer r.MultipartForm.RemoveAll()
	}
	if err != nil {
		// FormFile can fail before loadFile gets a chance to log the cause.
		logPipelineReadError(err)
		return "", nil, err
	}
	defer file.Close()
	data, err := ReadPipelineFileWithConfiguredLimits(header.Filename, file)
	return header.Filename, data, err
}

func (s *PipelineUploadServer) canUploadVersionedPipeline(r *http.Request, resourceAttributes *authorizationv1.ResourceAttributes) error {
	md := metadata.MD{}
	for key, values := range r.Header {
		md.Set(key, values...)
	}
	ctx := metadata.NewIncomingContext(r.Context(), md)

	err := authorizePipelineAccess(ctx, s.resourceManager, "", resourceAttributes)
	if err != nil {
		return util.Wrap(err, "Authorization Failure")
	}
	return nil
}

// Only an explicit denial means the caller lacks permission. Keep details of
// failed access reviews in the server logs.
func pipelineUploadAuthorizationError(err error, namespace string, shared bool) (int, error) {
	if util.IsUserErrorCodeMatch(err, codes.Unauthenticated) {
		return http.StatusUnauthorized, errors.New("Pipeline upload authentication failed. Authenticate the client and retry; ask your administrator to verify the authentication configuration if the problem persists")
	}
	if !util.IsUserErrorCodeMatch(err, codes.PermissionDenied) {
		status := http.StatusInternalServerError
		if util.IsUserErrorCodeMatch(err, codes.Unavailable) {
			status = http.StatusServiceUnavailable
		}
		return status, errors.New("Pipeline upload authorization could not be completed. Retry later; ask your administrator to check the API server authorization logs if the problem persists")
	}
	if namespace == "" {
		return http.StatusForbidden, errors.New("Pipeline version upload denied. Ask your administrator for permission to create pipelines.pipelines.kubeflow.org in the parent pipeline's namespace")
	}
	if shared {
		return http.StatusForbidden, fmt.Errorf("shared pipeline upload denied: permission to create pipelines.pipelines.kubeflow.org in namespace %q is required. For a private pipeline, specify your user namespace when uploading a new pipeline; version uploads inherit their parent pipeline's namespace", namespace)
	}
	return http.StatusForbidden, fmt.Errorf("pipeline upload denied: permission to create pipelines.pipelines.kubeflow.org in namespace %q is required. For a new pipeline, check the upload namespace; version uploads inherit their parent pipeline's namespace. Ask your administrator for permission in the applicable namespace", namespace)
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
	// Keep the legacy details field without sending the logged stack trace.
	message := err.Error()
	errorResponse := &apiError{ErrorMessage: message, ErrorDetails: message}
	errBytes, err := json.Marshal(errorResponse)
	if err != nil {
		w.Write([]byte("Error uploading pipeline"))
	}
	w.Write(errBytes)
}

func NewPipelineUploadServer(resourceManager *resource.ResourceManager, options *PipelineUploadServerOptions) *PipelineUploadServer {
	return &PipelineUploadServer{resourceManager: resourceManager, options: options}
}

// sharedNamespacesFromQuery returns nil when the parameter is absent. Kubernetes
// namespace names cannot contain commas, so comma-splitting is unambiguous.
func sharedNamespacesFromQuery(r *http.Request) []string {
	values, present := r.URL.Query()[SharedNamespacesQueryStringKey]
	if !present {
		return nil
	}
	namespaces := []string{}
	for _, value := range values {
		namespaces = append(namespaces, strings.Split(value, ",")...)
	}
	return namespaces
}
