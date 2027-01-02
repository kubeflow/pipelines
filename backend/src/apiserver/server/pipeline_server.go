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

package server

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/validation"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	authorizationv1 "k8s.io/api/authorization/v1"
)

// Metric variables. Please prefix the metric names with pipeline_server_.
var (
	// Used to calculate the request rate.
	createPipelineRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_create_requests",
		Help: "The total number of CreatePipeline requests",
	})

	getPipelineRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_get_requests",
		Help: "The total number of GetPipeline requests",
	})

	listPipelineRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_list_requests",
		Help: "The total number of ListPipelines requests",
	})

	deletePipelineRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_delete_requests",
		Help: "The total number of DeletePipeline requests",
	})

	createPipelineVersionRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_create_version_requests",
		Help: "The total number of CreatePipelineVersion requests",
	})

	getPipelineVersionRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_get_version_requests",
		Help: "The total number of GetPipelineVersion requests",
	})

	listPipelineVersionRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_list_version_requests",
		Help: "The total number of ListPipelineVersions requests",
	})

	deletePipelineVersionRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_delete_version_requests",
		Help: "The total number of DeletePipelineVersion requests",
	})

	// Note: Request success and error counts per method are tracked via gRPC middleware metrics (grpc_server_handled_total). See api-server-metrics.md.
	pipelineCount = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pipeline_server_pipeline_count",
		Help: "The current number of pipelines in Kubeflow Pipelines instance",
	})

	pipelineVersionCount = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pipeline_server_pipeline_version_count",
		Help: "The current number of pipeline versions in Kubeflow Pipelines instance",
	})

	updatePipelineRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_update_requests",
		Help: "The total number of UpdatePipeline requests",
	})

	updatePipelineVersionRequests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pipeline_server_update_version_requests",
		Help: "The total number of UpdatePipelineVersion requests",
	})
)

type PipelineServerOptions struct {
	CollectMetrics bool `json:"collect_metrics,omitempty"`
}

type BasePipelineServer struct {
	resourceManager *resource.ResourceManager
	httpClient      *http.Client
	options         *PipelineServerOptions
}

type PipelineServer struct {
	*BasePipelineServer
	apiv2.UnimplementedPipelineServiceServer
}

func normalizePipelineCreate(r *resource.ResourceManager, p *model.Pipeline) error {
	p.Namespace = r.ReplaceNamespace(p.Namespace)
	if err := validation.ValidateNamespaceRequired(p.Namespace); err != nil {
		return err
	}
	var err error
	p.SharedNamespaces, err = model.NormalizeSharedNamespaces(p.Namespace, p.SharedNamespaces)
	return err
}

// Creates a pipeline. Not exported.
func (s *BasePipelineServer) createPipeline(ctx context.Context, pipeline *model.Pipeline) (*model.Pipeline, error) {
	err := normalizePipelineCreate(s.resourceManager, pipeline)
	if err != nil {
		return nil, err
	}

	if pipeline.Name == "" {
		return nil, util.NewInvalidInputError("name is required")
	}

	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: pipeline.Namespace,
		Name:      pipeline.Name,
		Verb:      common.RbacResourceVerbCreate,
	}
	err = s.canAccessPipeline(ctx, "", resourceAttributes)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to create a pipeline due to authorization error. Check if you have write permissions to namespace %s", pipeline.Namespace)
	}
	return s.resourceManager.CreatePipeline(pipeline)
}

// Creates a pipeline and a pipeline version in a single transaction.
func (s *BasePipelineServer) createPipelineAndPipelineVersion(ctx context.Context, pipeline *model.Pipeline, pipelineURLStr string, versionTags map[string]string) (*model.Pipeline, *model.PipelineVersion, error) {
	// Resolve name and namespace
	source, err := parsePipelineURL(pipelineURLStr)
	if err != nil {
		return nil, nil, err
	}
	pipelineFileName := path.Base(source.Path)
	if pipelineFileName == "." || pipelineFileName == "/" {
		pipelineFileName = source.Hostname()
	}

	pipeline.Name = buildPipelineName(pipeline.Name, pipeline.DisplayName, pipelineFileName)
	if pipeline.DisplayName == "" {
		pipeline.DisplayName = pipeline.Name
	}

	err = normalizePipelineCreate(s.resourceManager, pipeline)
	if err != nil {
		return nil, nil, err
	}

	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: pipeline.Namespace,
		Name:      pipeline.Name,
		Verb:      common.RbacResourceVerbCreate,
	}
	err = s.canAccessPipeline(ctx, "", resourceAttributes)
	if err != nil {
		return nil, nil, err
	}

	// Create a pipeline version with the same name and description
	pipelineVersion := &model.PipelineVersion{
		Name:        pipeline.Name,
		DisplayName: pipeline.DisplayName,
		Description: pipeline.Description,
		Status:      model.PipelineVersionCreating,
		Tags:        versionTags,
	}

	if err := s.downloadPipelineSpec(ctx, source, pipelineVersion); err != nil {
		return nil, nil, err
	}

	// Create both pipeline and pipeline version is a single transaction
	return s.resourceManager.CreatePipelineAndPipelineVersion(pipeline, pipelineVersion)
}

// Some download endpoints put the filename in a query parameter. Use this
// only as a format hint, never as the pipeline name or stored URI.
func queryNamesPipelineSpec(source *url.URL) bool {
	switch path.Ext(source.Path) {
	case ".yaml", ".yml", ".json", ".zip", ".tgz", ".gz":
		return false
	}
	for key, values := range source.Query() {
		// A bare query such as ?spec.yaml parses as a key with an empty value.
		if (isYamlFile(key) || isJSONFile(key)) && slices.Contains(values, "") {
			return true
		}
		for _, value := range values {
			if isYamlFile(value) || isJSONFile(value) {
				return true
			}
		}
	}
	return false
}

// Both create routes fetch a user-supplied package. A failure to retrieve
// the bytes is distinct from a complete but invalid package.
func (s *BasePipelineServer) downloadPipelineFile(ctx context.Context, source *url.URL) ([]byte, error) {
	if err := validation.ValidatePipelineURLWithContext(ctx, source.String()); err != nil {
		return nil, pipelineDownloadError(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source.String(), nil)
	if err != nil {
		return nil, util.NewInvalidInputError("Specify a valid URL for the pipeline spec")
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, pipelineDownloadError(err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		return readPipelineFileWithConfiguredLimits(path.Base(source.Path), resp.Body, queryNamesPipelineSpec(source))
	case resp.StatusCode == http.StatusServiceUnavailable:
		return nil, util.NewUnavailableError("Pipeline source is unavailable. Retry later")
	case resp.StatusCode == http.StatusGatewayTimeout:
		return nil, util.NewPublicStatusError(codes.DeadlineExceeded, "Pipeline source timed out. Retry later")
	case resp.StatusCode >= 500:
		return nil, util.NewPublicStatusError(codes.Internal, "Pipeline source returned a server error. Retry later")
	default:
		return nil, util.NewInvalidInputError("Pipeline download returned HTTP %d. Check the source URL and access permissions", resp.StatusCode)
	}
}

func pipelineDownloadError(err error) error {
	// net/http wraps redirect checks in a URL error that can contain the full URL.
	var validationErr *util.UserError
	if errors.As(err, &validationErr) {
		if validationErr.ExternalStatusCode() == codes.InvalidArgument {
			return util.NewInvalidInputError("Pipeline URL validation failed. Check the source URL")
		}
		return validationErr
	}
	return pipelineIOError(err)
}

// Creates a pipeline, but does not create a pipeline version.
// Supports v2 behavior.
func (s *PipelineServer) CreatePipeline(ctx context.Context, request *apiv2.CreatePipelineRequest) (*apiv2.Pipeline, error) {
	if s.options.CollectMetrics {
		createPipelineRequests.Inc()
	}

	// Convert the input request. Fail fast if pipeline is corrupted.
	pipeline, err := toModelPipeline(request.GetPipeline())
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline as pipeline conversion failed")
	}

	// Create pipeline
	createdPipeline, err := s.createPipeline(ctx, pipeline)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline due to server error")
	}

	if s.options.CollectMetrics {
		pipelineCount.Inc()
	}
	return toAPIPipeline(createdPipeline), nil
}

// Fetches a pipeline.
func (s *BasePipelineServer) getPipeline(ctx context.Context, pipelineId string) (*model.Pipeline, error) {
	if pipelineId == "" {
		return nil, util.NewInvalidInputError("Failed to get a pipeline. Pipeline id cannot be empty")
	}
	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Verb: common.RbacResourceVerbGet,
	}
	pipeline, access, err := authorizePipelineAccessAndGet(ctx, s.resourceManager, pipelineId, resourceAttributes)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to get a pipeline due authorization error for pipeline id %v", pipelineId)
	}
	if pipeline != nil {
		if access == consumerAccess {
			pipeline.SharedNamespaces = nil
		}
		return pipeline, nil
	}

	return s.resourceManager.GetPipeline(pipelineId)
}

// Returns a pipeline.
// Supports v2beta behavior.
func (s *PipelineServer) GetPipeline(ctx context.Context, request *apiv2.GetPipelineRequest) (*apiv2.Pipeline, error) {
	if s.options.CollectMetrics {
		getPipelineRequests.Inc()
	}
	pipelineId := request.GetPipelineId()
	pipeline, err := s.getPipeline(ctx, pipelineId)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to get a pipeline %s. Check error stack", pipelineId)
	}
	return toAPIPipeline(pipeline), nil
}

// Fetches a pipeline for a given name and namespace.
func (s *BasePipelineServer) getPipelineByName(ctx context.Context, name string, namespace string) (*model.Pipeline, error) {
	namespace = s.resourceManager.ReplaceNamespace(namespace)
	if err := validation.ValidateNamespaceRequired(namespace); err != nil {
		return nil, err
	}
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Name:      name,
		Verb:      common.RbacResourceVerbGet,
	}
	if err := s.canAccessPipeline(ctx, "", resourceAttributes); err != nil {
		return nil, util.Wrapf(err, "Failed to fetch a pipeline due to authorization error. Check if you have read permission to namespace %v", namespace)
	}
	pipeline, err := s.resourceManager.GetPipelineByNameAndNamespace(name, namespace)
	if err == nil && len(pipeline.SharedNamespaces) > 0 && common.IsMultiUserSharedReadMode() && s.resourceManager.IsAuthorizedWithoutSharedRead(ctx, resourceAttributes) != nil {
		pipeline.SharedNamespaces = nil
	}
	return pipeline, err
}

// Returns a pipeline given name and namespace.
// Supports v2beta behavior.
func (s *PipelineServer) GetPipelineByName(ctx context.Context, request *apiv2.GetPipelineByNameRequest) (*apiv2.Pipeline, error) {
	if s.options.CollectMetrics {
		getPipelineRequests.Inc()
	}

	namespace := request.GetNamespace()
	name := request.GetName()

	pipeline, err := s.getPipelineByName(ctx, name, namespace)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to get a pipeline with name %s and namespace %s. Check error stack.", name, namespace)
	}
	return toAPIPipeline(pipeline), nil
}

// Fetches pipelines for the given search query parameters.
func (s *BasePipelineServer) listPipelines(ctx context.Context, namespace string, includeSharedWithNamespace bool, opts *list.Options, tagFilters map[string]string) ([]*model.Pipeline, int, string, error) {
	// Fill in the default namespace
	namespace = s.resourceManager.ReplaceNamespace(namespace)
	if err := validation.ValidateNamespaceRequired(namespace); err != nil {
		return nil, 0, "", err
	}
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Verb:      common.RbacResourceVerbList,
	}
	if err := s.canAccessPipeline(ctx, "", resourceAttributes); err != nil {
		return nil, 0, "", util.Wrapf(err, "Failed to list pipelines due to authorization error. Check if you have read permission to namespace %v", namespace)
	}
	filterContext := &model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: namespace}}
	rows, total, next, err := s.resourceManager.ListPipelines(filterContext, opts, &model.PipelineListOptions{TagFilters: tagFilters, IncludeSharedWithNamespace: includeSharedWithNamespace})
	// Deployment-wide reads do not grant access to the owner's sharing policy.
	ownerChecked := !common.IsMultiUserSharedReadMode()
	ownerAllowed := ownerChecked
	for _, p := range rows {
		if len(p.SharedNamespaces) == 0 {
			continue
		}
		if p.Namespace == namespace && !ownerChecked {
			ownerAllowed = s.resourceManager.IsAuthorizedWithoutSharedRead(ctx, resourceAttributes) == nil
			ownerChecked = true
		}
		if p.Namespace != namespace || !ownerAllowed {
			p.SharedNamespaces = nil
		}
	}
	return rows, total, next, err
}

// Returns pipelines for a given query.
// Supports v2 behavior.
func (s *PipelineServer) ListPipelines(ctx context.Context, request *apiv2.ListPipelinesRequest) (*apiv2.ListPipelinesResponse, error) {
	if s.options.CollectMetrics {
		listPipelineRequests.Inc()
	}

	namespace := request.GetNamespace()
	pageToken := request.GetPageToken()
	pageSize := request.GetPageSize()
	sortBy := request.GetSortBy()
	filterSpec := request.GetFilter()

	// Extract tag filter predicates (keys prefixed with "tags.") from the filter spec.
	// Tag predicates are handled separately via subqueries and must not be passed to
	// the standard filter/list options which map keys to DB columns.
	cleanedFilterSpec, tagFilters, err := extractTagFiltersFromFilterSpec(filterSpec)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to list pipelines due to invalid tag filter in filter spec")
	}

	// Validate list options with the cleaned filter (tag predicates removed)
	opts, err := validatedListOptions(&model.Pipeline{}, pageToken, int(pageSize), sortBy, cleanedFilterSpec)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to list pipelines due invalid list options: pageToken: %v, pageSize: %v, sortBy: %v, filter: %v", pageToken, int(pageSize), sortBy, cleanedFilterSpec)
	}

	tagFilters, err = applyTagFiltersToListOptions(opts, pageToken, filterSpec, cleanedFilterSpec, tagFilters)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to list pipelines due invalid list options")
	}

	pipelines, totalSize, nextPageToken, err := s.listPipelines(ctx, namespace, request.GetIncludeSharedWithNamespace(), opts, tagFilters)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to list pipelines in namespace %s. Check error stack", namespace)
	}
	return &apiv2.ListPipelinesResponse{Pipelines: toAPIPipelines(pipelines), TotalSize: int32(totalSize), NextPageToken: nextPageToken}, nil
}

// applyTagFiltersToListOptions reconciles the tag filters a client supplied
// with the ones recorded in its page token, and records the agreed set in opts
// so the next page token carries it.
//
// Tag filters are stripped from the filter spec before validatedListOptions
// sees it, because they are applied through tag-table subqueries rather than
// mapped to columns. That leaves them out of opts.Filter, so the page-token
// check in validatedListOptions cannot compare them and this function has to.
//
// filterSpec is the filter exactly as the client sent it, before tag predicates
// were stripped, and cleanedFilterSpec is what remained afterwards. Together
// they distinguish a client that omitted the filter, which the page-token
// mismatch error tells clients to do, from one that supplied a filter holding
// only tag predicates: both leave the cleaned spec empty, but only the former
// may inherit anything from the token.
func applyTagFiltersToListOptions(opts *list.Options, pageToken, filterSpec, cleanedFilterSpec string, requested map[string]string) (map[string]string, error) {
	// A token issued before TagFilters existed carries no tag metadata, so
	// there is nothing to reconcile against. Resending the filter was the only
	// way to paginate a tag-filtered query then, so honor what was requested.
	if pageToken == "" || !opts.TagFiltersRecorded {
		opts.TagFilters = requested
		return requested, nil
	}

	// The client paginated with the token alone, so restore the stored filters.
	if filterSpec == "" {
		return opts.TagFilters, nil
	}

	// The client supplied a filter, so it must reproduce the complete predicate
	// set. validatedListOptions compares the non-tag predicates, but only when
	// the cleaned spec is non-empty. A filter holding nothing but tag predicates
	// leaves it empty, so that comparison never runs and the token's non-tag
	// predicates would be inherited unchecked.
	if cleanedFilterSpec == "" && opts.Filter.HasPredicates() {
		return nil, util.NewInvalidInputError("page token does not match the supplied filtering criteria. Either specify the same criteria or leave the latter empty if page token is specified")
	}

	if !maps.Equal(requested, opts.TagFilters) {
		return nil, util.NewInvalidInputError("page token does not match the supplied tag filtering criteria. Either specify the same criteria or leave the latter empty if page token is specified")
	}
	return opts.TagFilters, nil
}

// extractTagFiltersFromFilterSpec parses a filter spec string, extracts any predicates
// with keys prefixed by "tags." (e.g., "tags.team"), and returns:
//   - cleanedFilterSpec: the filter spec with tag predicates removed (re-serialized)
//   - tagFilters: a map of tag key -> tag value extracted from EQUALS predicates
//   - err: any parsing error
//
// Only EQUALS predicates are supported for tag filtering. Non-tag predicates are
// preserved in the cleaned filter spec for standard filter/list processing.
func extractTagFiltersFromFilterSpec(filterSpec string) (string, map[string]string, error) {
	if filterSpec == "" {
		return "", nil, nil
	}

	f, err := parseAPIFilter(filterSpec)
	if err != nil {
		return filterSpec, nil, err
	}

	var remainingPredicates []*apiv2.Predicate
	tagFilters := make(map[string]string)

	for _, p := range f.GetPredicates() {
		key := p.GetKey()
		if strings.HasPrefix(key, "tags.") {
			tagKey := strings.TrimPrefix(key, "tags.")
			if p.GetOperation() != apiv2.Predicate_EQUALS {
				return "", nil, util.NewInvalidInputError("only EQUALS operation is supported for tag filtering, got %v for key %q", p.GetOperation(), key)
			}
			sv, ok := p.GetValue().(*apiv2.Predicate_StringValue)
			if !ok {
				return "", nil, util.NewInvalidInputError("tag filter value must be a string for key %q", key)
			}
			tagFilters[tagKey] = sv.StringValue
		} else {
			remainingPredicates = append(remainingPredicates, p)
		}
	}

	if len(tagFilters) == 0 {
		return filterSpec, nil, nil
	}

	// Reconstruct the filter spec without tag predicates
	if len(remainingPredicates) == 0 {
		return "", tagFilters, nil
	}
	remainingFilter := &apiv2.Filter{Predicates: remainingPredicates}
	marshaler := &protojson.MarshalOptions{UseProtoNames: true}
	data, err := marshaler.Marshal(remainingFilter)
	if err != nil {
		return "", nil, util.NewInternalServerError(err, "failed to re-serialize filter after extracting tag predicates")
	}
	return url.QueryEscape(string(data)), tagFilters, nil
}

// Removes a pipeline.
func (s *BasePipelineServer) deletePipeline(ctx context.Context, pipelineId string, cascade bool) error {
	// Fail fast
	if pipelineId == "" {
		return util.NewInvalidInputError("Failed to delete a pipeline due missing pipeline id")
	}

	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Verb: common.RbacResourceVerbDelete,
	}
	err := s.canAccessPipeline(ctx, pipelineId, resourceAttributes)
	if err != nil {
		return util.Wrapf(err, "Failed to delete a pipeline due authorization error for pipeline id %v", pipelineId)
	}

	return s.resourceManager.DeletePipeline(pipelineId, cascade)
}

// Deletes a pipeline.
// Supports v2 behavior.
func (s *PipelineServer) DeletePipeline(ctx context.Context, request *apiv2.DeletePipelineRequest) (*emptypb.Empty, error) {
	if s.options.CollectMetrics {
		deletePipelineRequests.Inc()
	}

	if err := s.deletePipeline(ctx, request.GetPipelineId(), request.GetCascade()); err != nil {
		return nil, util.Wrapf(err, "Failed to delete pipeline %s. Check error stack", request.GetPipelineId())
	}

	if s.options.CollectMetrics {
		pipelineCount.Dec()
	}

	return &emptypb.Empty{}, nil
}

func parsePipelineURL(raw string) (*url.URL, error) {
	source, err := url.Parse(raw)
	if err != nil || source.Hostname() == "" || source.Scheme == "" {
		return nil, util.NewInvalidInputError("Specify a valid absolute URL for the pipeline spec")
	}
	return source, nil
}

// Download with the original URL, but keep user info, signed query parameters
// and fragments out of errors, object store keys and persisted metadata.
func (s *BasePipelineServer) downloadPipelineSpec(ctx context.Context, source *url.URL, version *model.PipelineVersion) error {
	if version.Name == "" {
		return util.NewInvalidInputError("name is required")
	}
	data, err := s.downloadPipelineFile(ctx, source)
	if err != nil {
		return util.Wrap(err, "Failed to read the downloaded pipeline spec")
	}
	if len(data) == 0 {
		// An empty spec would cause a fallback lookup by URI in the object store.
		return util.NewInvalidInputError("Downloaded pipeline spec is empty. Specify a nonempty pipeline file")
	}
	publicURL := url.URL{Scheme: source.Scheme, Host: source.Host, Path: source.Path, RawPath: source.RawPath}
	version.PipelineSpecURI = model.LargeText(publicURL.String())
	version.PipelineSpec = model.LargeText(data)
	return nil
}

func NewPipelineServer(resourceManager *resource.ResourceManager, options *PipelineServerOptions) *PipelineServer {
	return &PipelineServer{
		BasePipelineServer: &BasePipelineServer{
			resourceManager: resourceManager,
			httpClient:      validation.SafePipelineHTTPClient(),
			options:         options,
		},
	}
}

// Creates a pipeline and a pipeline version in a single transaction.
// Supports v2 behavior.
func (s *PipelineServer) CreatePipelineAndVersion(ctx context.Context, request *apiv2.CreatePipelineAndVersionRequest) (*apiv2.Pipeline, error) {
	if s.options.CollectMetrics {
		createPipelineRequests.Inc()
		createPipelineVersionRequests.Inc()
	}

	// Convert the input request
	pipeline, err := toModelPipeline(request.GetPipeline())
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline due to pipeline conversion error")
	}

	// Create both pipeline and pipeline version in a single transaction
	newPipeline, _, err := s.createPipelineAndPipelineVersion(ctx, pipeline, request.GetPipelineVersion().GetPackageUrl().GetPipelineUrl(), request.GetPipelineVersion().GetTags())
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline")
	}

	if s.options.CollectMetrics {
		pipelineCount.Inc()
		pipelineVersionCount.Inc()
	}
	return toAPIPipeline(newPipeline), nil
}

// Creates a pipeline version from a package URL.
func (s *BasePipelineServer) createPipelineVersion(ctx context.Context, pv *model.PipelineVersion) (*model.PipelineVersion, error) {
	// Fail if pipeline URL is missing
	if pv.PipelineSpecURI == "" {
		return nil, util.NewInvalidInputError("Failed to create a pipeline version due to missing pipeline URL")
	}

	// Fail if parent pipeline id is missing
	if pv.PipelineId == "" {
		return nil, util.NewInvalidInputError("Failed to create a pipeline version due empty parent pipeline id")
	}

	if pv.Name == "" {
		return nil, util.NewInvalidInputError("name is required")
	}

	// Check authorization. A version is authorized against its parent pipeline,
	// so the namespace and the name come from the stored pipeline and not from
	// the version name chosen by the caller.
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Verb: common.RbacResourceVerbCreate,
	}
	if err := s.canAccessPipeline(ctx, pv.PipelineId, resourceAttributes); err != nil {
		return nil, util.Wrapf(err, "Failed to create a pipeline version due authorization error for pipeline id %v", pv.PipelineId)
	}

	source, err := parsePipelineURL(string(pv.PipelineSpecURI))
	if err != nil {
		return nil, err
	}
	if err := s.downloadPipelineSpec(ctx, source, pv); err != nil {
		return nil, err
	}
	return s.resourceManager.CreatePipelineVersion(pv)
}

// Creates a pipeline version.
// Supports v2 behavior.
func (s *PipelineServer) CreatePipelineVersion(ctx context.Context, request *apiv2.CreatePipelineVersionRequest) (*apiv2.PipelineVersion, error) {
	if s.options.CollectMetrics {
		createPipelineVersionRequests.Inc()
	}

	// Fail fast
	if request.GetPipelineVersion() == nil {
		return nil, util.NewInvalidInputError("Failed to create a pipeline version. Pipeline version is nil")
	} else if request.GetPipelineVersion().GetPackageUrl() == nil {
		return nil, util.NewInvalidInputError("Failed to create a pipeline version. Package URL is nil")
	} else if request.GetPipelineVersion().GetPackageUrl().GetPipelineUrl() == "" {
		return nil, util.NewInvalidInputError("Failed to create a pipeline version. Package URL is empty")
	} else if request.GetPipelineId() == "" || request.GetPipelineVersion().GetPipelineId() == "" {
		return nil, util.NewInvalidInputError("Failed to create a pipeline version. Parent pipeline id is empty")
	}

	// Convert to pipeline
	pv, err := toModelPipelineVersion(request.GetPipelineVersion())
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline version due to conversion error")
	}

	// Extract pipeline id
	if request.GetPipelineId() != "" {
		pv.PipelineId = request.GetPipelineId()
	}
	if pv.PipelineId == "" {
		return nil, util.Wrap(err, "Failed to create a pipeline version due to missing pipeline id")
	}

	newPipelineVersion, err := s.createPipelineVersion(ctx, pv)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline version. Check error stack")
	}

	if s.options.CollectMetrics {
		pipelineVersionCount.Inc()
	}
	return toAPIPipelineVersion(newPipelineVersion), nil
}

// Fetches a pipeline version for given pipeline id.
func (s *BasePipelineServer) getPipelineVersion(ctx context.Context, pipelineVersionId string) (*model.PipelineVersion, error) {
	// Fail fast. An empty version id must not reach authorization, which would
	// resolve no parent pipeline and treat the request as a shared-pipeline read.
	if pipelineVersionId == "" {
		return nil, util.NewInvalidInputError("Failed to get a pipeline version. Pipeline version id cannot be empty")
	}
	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Verb: common.RbacResourceVerbGet,
	}
	pipelineVersion, err := authorizePipelineVersionAccessAndGet(ctx, s.resourceManager, pipelineVersionId, resourceAttributes)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to get a pipeline version due to authorization error for pipeline version id %v", pipelineVersionId)
	}
	if pipelineVersion != nil {
		return pipelineVersion, nil
	}
	return s.resourceManager.GetPipelineVersion(pipelineVersionId)
}

// Returns a pipeline version.
// Supports v2 behavior.
func (s *PipelineServer) GetPipelineVersion(ctx context.Context, request *apiv2.GetPipelineVersionRequest) (*apiv2.PipelineVersion, error) {
	if s.options.CollectMetrics {
		getPipelineVersionRequests.Inc()
	}

	pipelineVersion, err := s.getPipelineVersion(ctx, request.GetPipelineVersionId())
	if err != nil {
		return nil, util.Wrapf(err, "Failed to get a pipeline version %s", request.GetPipelineVersionId())
	}
	return toAPIPipelineVersion(pipelineVersion), nil
}

// Fetches an array of pipeline versions for given search query parameters.
func (s *BasePipelineServer) listPipelineVersions(ctx context.Context, pipelineID string, opts *list.Options, tagFilters map[string]string) ([]*model.PipelineVersion, int, string, error) {
	// Fail fast if pipeline id is missing
	if pipelineID == "" {
		return nil, 0, "", util.NewInvalidInputError("Failed to list pipeline versions. Pipeline id cannot be empty")
	}

	// Check authorization
	attrs := &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbList}
	if err := s.canAccessPipeline(ctx, pipelineID, attrs); err != nil {
		return nil, 0, "", util.Wrapf(err, "Failed to list pipeline versions. Check if you have read permission for pipeline %s", pipelineID)
	}

	// Get pipeline versions
	return s.resourceManager.ListPipelineVersions(pipelineID, opts, tagFilters)
}

// Returns an array of pipeline versions for a given query.
// Supports v2 behavior.
func (s *PipelineServer) ListPipelineVersions(ctx context.Context, request *apiv2.ListPipelineVersionsRequest) (*apiv2.ListPipelineVersionsResponse, error) {
	if s.options.CollectMetrics {
		listPipelineVersionRequests.Inc()
	}

	pipelineId := request.GetPipelineId()
	pageToken := request.GetPageToken()
	pageSize := request.GetPageSize()
	sortBy := request.GetSortBy()
	filterSpec := request.GetFilter()

	// Extract tag filter predicates (keys prefixed with "tags.") from the filter spec.
	// Tag predicates are handled separately via subqueries and must not be passed to
	// the standard filter/list options which map keys to DB columns.
	cleanedFilterSpec, tagFilters, err := extractTagFiltersFromFilterSpec(filterSpec)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to list pipeline versions due to invalid tag filter in filter spec")
	}

	// Validate query parameters with the cleaned filter (tag predicates removed)
	opts, err := validatedListOptions(&model.PipelineVersion{}, pageToken, int(pageSize), sortBy, cleanedFilterSpec)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to list pipeline versions due invalid list options: pageToken: %v, pageSize: %v, sortBy: %v, filter: %v", pageToken, int(pageSize), sortBy, cleanedFilterSpec)
	}

	tagFilters, err = applyTagFiltersToListOptions(opts, pageToken, filterSpec, cleanedFilterSpec, tagFilters)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to list pipeline versions due invalid list options")
	}

	pipelineVersions, totalSize, nextPageToken, err := s.listPipelineVersions(ctx, pipelineId, opts, tagFilters)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to list pipeline versions for pipeline %s", pipelineId)
	}
	return &apiv2.ListPipelineVersionsResponse{
		PipelineVersions: toAPIPipelineVersions(pipelineVersions),
		NextPageToken:    nextPageToken,
		TotalSize:        int32(totalSize),
	}, nil
}

// Removes a pipeline version.
func (s *BasePipelineServer) deletePipelineVersion(ctx context.Context, pipelineId string, pipelineVersionId string) error {
	// Fail fast
	if pipelineId == "" {
		return util.NewInvalidInputError("Failed to delete a pipeline version id %v due missing pipeline id", pipelineVersionId)
	}
	if pipelineVersionId == "" {
		return util.NewInvalidInputError("Failed to delete a pipeline version due missing pipeline version id")
	}

	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Verb: common.RbacResourceVerbDelete,
	}
	err := s.canAccessPipelineVersion(ctx, pipelineVersionId, resourceAttributes)
	if err != nil {
		return util.Wrapf(err, "Failed to delete a pipeline version id %v due to authorization error for pipeline id %v", pipelineVersionId, pipelineId)
	}

	return s.resourceManager.DeletePipelineVersion(pipelineVersionId)
}

// Deletes a pipeline version.
// Supports v2 behavior.
func (s *PipelineServer) DeletePipelineVersion(ctx context.Context, request *apiv2.DeletePipelineVersionRequest) (*emptypb.Empty, error) {
	if s.options.CollectMetrics {
		deletePipelineVersionRequests.Inc()
	}

	pipelineVersionId := request.GetPipelineVersionId()
	if pipelineVersionId == "" {
		return nil, util.NewInvalidInputError("Failed to delete a pipeline version due missing pipeline version id")
	}

	pipelineId := request.GetPipelineId()
	if pipelineId == "" {
		return nil, util.NewInvalidInputError("Failed to delete a pipeline version %s due missing pipeline id", pipelineVersionId)
	}

	err := s.deletePipelineVersion(ctx, pipelineId, pipelineVersionId)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to delete a pipeline version id %v under pipeline id %v. Check error stack", pipelineVersionId, pipelineId)
	}

	if s.options.CollectMetrics {
		pipelineVersionCount.Dec()
	}
	return &emptypb.Empty{}, nil
}

// recoverClearTagsIntent checks whether the client intended to clear all tags.
// Protobuf binary encoding collapses an empty map to nil during the HTTP→gRPC
// proxy roundtrip. The clearTagsMiddleware detects an empty tags map in the
// JSON body and sets the x-clear-tags gRPC metadata header. When tags is nil
// and that header is present, this function returns a non-nil empty map so the
// store layer deletes all existing tags.
func recoverClearTagsIntent(ctx context.Context, tags map[string]string) map[string]string {
	if tags != nil {
		return tags
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get(common.ClearTagsMetadataKey); len(vals) > 0 && vals[0] == "true" {
			return map[string]string{}
		}
	}
	return nil
}

// UpdatePipeline updates a pipeline's mutable fields (display_name, tags, sharing).
// Supports v2 behavior.
func (s *PipelineServer) UpdatePipeline(ctx context.Context, request *apiv2.UpdatePipelineRequest) (*apiv2.Pipeline, error) {
	if s.options.CollectMetrics {
		updatePipelineRequests.Inc()
	}

	pipeline := request.GetPipeline()
	pipelineID := pipeline.GetPipelineId()
	if pipelineID == "" {
		return nil, util.NewInvalidInputError("Failed to update a pipeline. Pipeline id cannot be empty")
	}

	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Verb: common.RbacResourceVerbUpdate,
	}
	if err := s.canAccessPipeline(ctx, pipelineID, resourceAttributes); err != nil {
		return nil, util.Wrapf(err, "Failed to update pipeline %v due to authorization error", pipelineID)
	}

	// Sharing is a write on the owner namespace, authorized above. Consumer
	// namespaces only ever get read access, so they cannot change it. A present
	// sharing message replaces the consumer list, even when it is empty.
	var sharedNamespaces []string
	if sharing := pipeline.GetSharing(); sharing != nil {
		sharedNamespaces = append([]string{}, sharing.GetNamespaces()...)
	}

	tags := recoverClearTagsIntent(ctx, pipeline.GetTags())
	updatedPipeline, err := s.resourceManager.UpdatePipeline(pipelineID, pipeline.GetDisplayName(), tags, sharedNamespaces)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to update pipeline %v. Check error stack", pipelineID)
	}
	return toAPIPipeline(updatedPipeline), nil
}

// UpdatePipelineVersion updates a pipeline version's mutable fields (display_name, tags).
// Supports v2 behavior.
func (s *PipelineServer) UpdatePipelineVersion(ctx context.Context, request *apiv2.UpdatePipelineVersionRequest) (*apiv2.PipelineVersion, error) {
	if s.options.CollectMetrics {
		updatePipelineVersionRequests.Inc()
	}

	pipelineVersion := request.GetPipelineVersion()
	pipelineVersionID := pipelineVersion.GetPipelineVersionId()
	if pipelineVersionID == "" {
		return nil, util.NewInvalidInputError("Failed to update a pipeline version. Pipeline version id cannot be empty")
	}

	pipelineID := pipelineVersion.GetPipelineId()
	if pipelineID == "" {
		return nil, util.NewInvalidInputError("Failed to update pipeline version %v. Pipeline id cannot be empty", pipelineVersionID)
	}

	// Check authorization
	resourceAttributes := &authorizationv1.ResourceAttributes{
		Verb: common.RbacResourceVerbUpdate,
	}
	if err := s.canAccessPipelineVersion(ctx, pipelineVersionID, resourceAttributes); err != nil {
		return nil, util.Wrapf(err, "Failed to update pipeline version %v due to authorization error", pipelineVersionID)
	}

	tags := recoverClearTagsIntent(ctx, pipelineVersion.GetTags())
	updatedVersion, err := s.resourceManager.UpdatePipelineVersion(pipelineVersionID, pipelineVersion.GetDisplayName(), tags)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to update pipeline version %v. Check error stack", pipelineVersionID)
	}
	return toAPIPipelineVersion(updatedVersion), nil
}

// Checks if a user can access a pipeline version.
// Adds namespace of the parent pipeline if version id is not empty,
// API group, version, and resource type.
func (s *BasePipelineServer) canAccessPipelineVersion(ctx context.Context, versionId string, resourceAttributes *authorizationv1.ResourceAttributes) error {
	return authorizePipelineVersionAccess(ctx, s.resourceManager, versionId, resourceAttributes)
}

func authorizePipelineVersionAccess(ctx context.Context, resourceManager *resource.ResourceManager, versionID string, resourceAttributes *authorizationv1.ResourceAttributes) error {
	_, err := authorizePipelineVersionAccessAndGet(ctx, resourceManager, versionID, resourceAttributes)
	return err
}

// authorizePipelineVersionAccessAndGet applies pipeline version authorization
// and returns the version loaded to resolve its parent pipeline. Callers that
// also need the version model can reuse the row instead of reading it twice.
func authorizePipelineVersionAccessAndGet(ctx context.Context, resourceManager *resource.ResourceManager, versionID string, resourceAttributes *authorizationv1.ResourceAttributes) (*model.PipelineVersion, error) {
	if !common.IsMultiUserMode() {
		// Skip authorization if not multi-user mode.
		return nil, nil
	}
	var pipelineVersion *model.PipelineVersion
	pipelineID := ""
	if versionID != "" {
		var err error
		pipelineVersion, err = resourceManager.GetPipelineVersion(versionID)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to access pipeline version %s. Check if it exists", versionID)
		}
		pipelineID = pipelineVersion.PipelineId
	}
	if err := authorizePipelineAccess(ctx, resourceManager, pipelineID, resourceAttributes); err != nil {
		return nil, err
	}
	return pipelineVersion, nil
}

// Checks if a user can access a pipeline.
// Adds parent namespace if pipeline id is not empty,
// API group, version, and resource type.
func (s *BasePipelineServer) canAccessPipeline(ctx context.Context, pipelineId string, resourceAttributes *authorizationv1.ResourceAttributes) error {
	return authorizePipelineAccess(ctx, s.resourceManager, pipelineId, resourceAttributes)
}

func authorizePipelineAccess(ctx context.Context, resourceManager *resource.ResourceManager, pipelineID string, resourceAttributes *authorizationv1.ResourceAttributes) error {
	_, _, err := authorizePipelineAccessAndGet(ctx, resourceManager, pipelineID, resourceAttributes)
	return err
}

type pipelineAccess int

const (
	consumerAccess pipelineAccess = iota
	ownerAccess
)

func authorizePipelineAccessAndGet(ctx context.Context, rm *resource.ResourceManager, id string, attrs *authorizationv1.ResourceAttributes) (*model.Pipeline, pipelineAccess, error) {
	if !common.IsMultiUserMode() {
		return nil, ownerAccess, nil
	}
	var p *model.Pipeline
	if id != "" {
		var err error
		p, err = rm.GetPipeline(id)
		if err != nil {
			return nil, consumerAccess, util.Wrapf(err, "Failed to access pipeline %s. Check if it exists and have a namespace assigned", id)
		}
		// A version's name may differ from the name of the pipeline being authorized.
		attrs.Namespace = p.Namespace
		attrs.Name = p.Name
	}
	attrs.Group = common.RbacPipelinesGroup
	attrs.Version = common.RbacPipelinesVersion
	attrs.Resource = common.RbacResourceTypePipelines
	if rm.IsEmptyNamespace(attrs.Namespace) {
		if isPipelineReadVerb(attrs.Verb) {
			return p, consumerAccess, nil
		}
		attrs.Namespace = common.GetPodNamespace()
		if err := rm.IsAuthorized(ctx, attrs); err != nil {
			return nil, consumerAccess, util.Wrapf(err, "Failed to access shared pipeline %s. Check if you have permission to %s shared pipelines", id, attrs.Verb)
		}
		return p, ownerAccess, nil
	}
	if common.IsMultiUserSharedReadMode() && isPipelineReadVerb(attrs.Verb) {
		if p == nil || len(p.SharedNamespaces) == 0 || rm.IsAuthorizedWithoutSharedRead(ctx, attrs) != nil {
			return p, consumerAccess, nil
		}
		return p, ownerAccess, nil
	}
	err := rm.IsAuthorized(ctx, attrs)
	if err == nil {
		return p, ownerAccess, nil
	}
	if p != nil && isPipelineReadVerb(attrs.Verb) && util.IsUserErrorCodeMatch(err, codes.PermissionDenied) {
		if consumerErr := authorizeConsumerNamespaceRead(ctx, rm, p, attrs); consumerErr == nil {
			return p, consumerAccess, nil
		} else if !util.IsUserErrorCodeMatch(consumerErr, codes.PermissionDenied) {
			err = consumerErr
		}
	}
	return nil, consumerAccess, util.Wrapf(err, "Failed to access pipeline %s. Check if you have access to the pipeline's namespace", id)
}

func isPipelineReadVerb(verb string) bool {
	return verb == common.RbacResourceVerbGet || verb == common.RbacResourceVerbList
}

// Only permission denials allow trying another consumer namespace.
func authorizeConsumerNamespaceRead(ctx context.Context, resourceManager *resource.ResourceManager, pipeline *model.Pipeline, resourceAttributes *authorizationv1.ResourceAttributes) error {
	consumerAttributes := *resourceAttributes
	for i, namespace := range pipeline.SharedNamespaces {
		if i >= model.MaxSharedNamespacesPerPipeline {
			break
		}
		consumerAttributes.Namespace = namespace
		err := resourceManager.IsAuthorized(ctx, &consumerAttributes)
		if err == nil || !util.IsUserErrorCodeMatch(err, codes.PermissionDenied) {
			return err
		}
	}
	return util.NewPermissionDeniedError(errors.New("pipeline is not shared with the caller"), "Failed to access pipeline %s", pipeline.UUID)
}

// buildPipelineName extracts the common logic of naming the pipeline.
// The API caller can either explicitly name the pipeline through query strings ?name=foobar and/or
// ?display_name=foobar, or the API server can use the file name by default.
func buildPipelineName(pipelineName string, pipelineDisplayName string, fileName string) string {
	if pipelineName != "" {
		return pipelineName
	}

	if pipelineDisplayName != "" {
		return pipelineDisplayName
	}

	return fileName
}
