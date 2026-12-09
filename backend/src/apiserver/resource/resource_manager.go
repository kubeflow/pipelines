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

package resource

import (
	containerlist "container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff"
	"github.com/golang/glog"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/archive"
	kfpauth "github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	apiserverPlugins "github.com/kubeflow/pipelines/backend/src/apiserver/plugins"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/apiserver/template"
	exec "github.com/kubeflow/pipelines/backend/src/common"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	scheduledworkflow "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	scheduledworkflowclient "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/typed/scheduledworkflow/v1beta1"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/codes"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/util/retry"
)

const (
	workflowReportRejectionIdentityMismatch    = "identity_mismatch"
	workflowReportRejectionNamespaceMismatch   = "namespace_mismatch"
	workflowReportRejectionOwnershipUnresolved = "ownership_unresolved"
	storedWorkflowIdentityCacheCapacity        = 10_000
)

// Metric variables. Please prefix the metric names with resource_manager_.
var (
	extraLabels = []string{
		// display in which Kubeflow namespace the runs were triggered
		"profile",

		// display workflow name
		"workflow",
	}

	// Count the removed workflows due to garbage collection.
	workflowGCCounter = promauto.NewCounter(prometheus.CounterOpts{
		Name: "resource_manager_workflow_gc",
		Help: "The number of garbage-collected workflows",
	})

	// Count reports rejected before they can mutate a run or delete a Workflow.
	// The reason label is restricted to constants so the metric has
	// bounded cardinality and can be used for operator alerts.
	workflowReportRejectedCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "resource_manager_workflow_reports_rejected_total",
		Help: "The number of workflow reports rejected before persistence or garbage collection",
	}, []string{"reason"})

	// Count the successful workflow runs
	workflowSuccessCounter = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "resource_manager_workflow_runs_success",
		Help: "The current number of successful workflow runs",
	}, extraLabels)

	// Count the failed workflow runs
	workflowFailedCounter = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "resource_manager_workflow_runs_failed",
		Help: "The current number of failed workflow runs",
	}, extraLabels)

	// Gap in seconds between creating an execution spec (Argo or other backend) for a recurring run and reporting it via the persistence agent.
	recurringPipelineRunReportGap = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "resource_manager_recurring_run_report_gap",
		Help:    "Recurring Run Report Delay",
		Buckets: prometheus.ExponentialBuckets(0.5, 2, 10), // 0.5s -> 4min
	})

	// Map API enum values to Kubernetes DeletionPropagation values
	propagationPolicyMap = map[apiv2.DeletePropagationPolicy]v1.DeletionPropagation{
		apiv2.DeletePropagationPolicy_FOREGROUND: v1.DeletePropagationForeground,
		apiv2.DeletePropagationPolicy_BACKGROUND: v1.DeletePropagationBackground,
		apiv2.DeletePropagationPolicy_ORPHAN:     v1.DeletePropagationOrphan,
	}
)

type ClientManagerInterface interface {
	ExperimentStore() storage.ExperimentStoreInterface
	PipelineStore() storage.PipelineStoreInterface
	JobStore() storage.JobStoreInterface
	RunStore() storage.RunStoreInterface
	TaskStore() storage.TaskStoreInterface
	ArtifactStore() storage.ArtifactStoreInterface
	ArtifactTaskStore() storage.ArtifactTaskStoreInterface
	ResourceReferenceStore() storage.ResourceReferenceStoreInterface
	DBStatusStore() storage.DBStatusStoreInterface
	DefaultExperimentStore() storage.DefaultExperimentStoreInterface
	ObjectStore() storage.ObjectStore
	ExecClient() util.ExecutionClient
	SwfClient() client.SwfClientInterface
	KubernetesCoreClient() client.KubernetesCoreInterface
	SubjectAccessReviewClient() client.SubjectAccessReviewInterface
	TokenReviewClient() client.TokenReviewInterface
	LogArchive() archive.LogArchiveInterface
	Time() util.TimeInterface
	UUID() util.UUIDGeneratorInterface
	Authenticators() []kfpauth.Authenticator
}

type ResourceManagerOptions struct {
	CollectMetrics         bool                              `json:"collect_metrics,omitempty"`
	CacheDisabled          bool                              `json:"cache_disabled,omitempty"`
	DefaultWorkspace       *corev1.PersistentVolumeClaimSpec `json:"default_workspace,omitempty"`
	MLPipelineTLSEnabled   bool                              `json:"ml_pipeline_tls_enabled,omitempty"`
	DefaultRunAsUser       *int64                            `json:"default_run_as_user,omitempty"`
	DefaultRunAsGroup      *int64                            `json:"default_run_as_group,omitempty"`
	DefaultRunAsNonRoot    *bool                             `json:"default_run_as_non_root,omitempty"`
	DefaultHostUsers       *bool                             `json:"default_host_users,omitempty"`
	DefaultPVCStorageClass *string                           `json:"default_pvc_storage_class,omitempty"`
}

type ResourceManager struct {
	experimentStore           storage.ExperimentStoreInterface
	pipelineStore             storage.PipelineStoreInterface
	jobStore                  storage.JobStoreInterface
	runStore                  storage.RunStoreInterface
	taskStore                 storage.TaskStoreInterface
	artifactStore             storage.ArtifactStoreInterface
	artifactTaskStore         storage.ArtifactTaskStoreInterface
	resourceReferenceStore    storage.ResourceReferenceStoreInterface
	dBStatusStore             storage.DBStatusStoreInterface
	defaultExperimentStore    storage.DefaultExperimentStoreInterface
	objectStore               storage.ObjectStore
	execClient                util.ExecutionClient
	swfClient                 client.SwfClientInterface
	k8sCoreClient             client.KubernetesCoreInterface
	subjectAccessReviewClient client.SubjectAccessReviewInterface
	tokenReviewClient         client.TokenReviewInterface
	logArchive                archive.LogArchiveInterface
	time                      util.TimeInterface
	uuid                      util.UUIDGeneratorInterface
	authenticators            []kfpauth.Authenticator
	options                   *ResourceManagerOptions
	pluginDispatcher          apiserverPlugins.RunPluginDispatcher
	storedWorkflowIdentities  storedWorkflowIdentityCache
}

type storedWorkflowIdentity struct {
	name            string
	namespace       string
	uid             types.UID
	retryGeneration int64
	manifestDigest  [sha256.Size]byte
}

type cachedStoredWorkflowIdentity struct {
	identity storedWorkflowIdentity
	element  *containerlist.Element
}

type storedWorkflowIdentityCache struct {
	mu      sync.Mutex
	entries map[string]cachedStoredWorkflowIdentity
	recency *containerlist.List
}

func (c *storedWorkflowIdentityCache) load(runID string) (storedWorkflowIdentity, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, found := c.entries[runID]
	if !found {
		return storedWorkflowIdentity{}, false
	}
	c.recency.MoveToBack(entry.element)
	return entry.identity, true
}

func (c *storedWorkflowIdentityCache) loadOrStore(
	runID string,
	identity storedWorkflowIdentity,
) storedWorkflowIdentity {
	c.mu.Lock()
	defer c.mu.Unlock()

	if entry, found := c.entries[runID]; found {
		c.recency.MoveToBack(entry.element)
		// Retry generations are monotonic. A report that loaded an older run
		// row must never replace the identity cached by a completed RetryRun.
		if entry.identity.retryGeneration > identity.retryGeneration {
			return entry.identity
		}
		// Cache entries are valid only for the exact persisted manifest they
		// were decoded from. Identity repairs can update that manifest without
		// incrementing the retry generation, including from another replica.
		if entry.identity.retryGeneration == identity.retryGeneration &&
			entry.identity.manifestDigest == identity.manifestDigest {
			return entry.identity
		}
		entry.identity = identity
		c.entries[runID] = entry
		return identity
	}
	if c.entries == nil {
		c.entries = make(map[string]cachedStoredWorkflowIdentity)
		c.recency = containerlist.New()
	}
	if len(c.entries) >= storedWorkflowIdentityCacheCapacity {
		oldest := c.recency.Front()
		delete(c.entries, oldest.Value.(string))
		c.recency.Remove(oldest)
	}
	element := c.recency.PushBack(runID)
	c.entries[runID] = cachedStoredWorkflowIdentity{identity: identity, element: element}
	return identity
}

func (c *storedWorkflowIdentityCache) replaceAfterPersist(
	runID string,
	expectedManifestDigest [sha256.Size]byte,
	identity storedWorkflowIdentity,
) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if entry, found := c.entries[runID]; found {
		if entry.identity.retryGeneration > identity.retryGeneration {
			c.recency.MoveToBack(entry.element)
			return
		}
		// A later report can commit and refresh the cache before an earlier
		// reporter resumes after its own commit. Only advance an entry from the
		// manifest this write replaced (or accept the exact new manifest), so
		// delayed post-commit work cannot restore an older cache digest.
		if entry.identity.retryGeneration == identity.retryGeneration &&
			entry.identity.manifestDigest != expectedManifestDigest &&
			entry.identity.manifestDigest != identity.manifestDigest {
			c.recency.MoveToBack(entry.element)
			return
		}
		entry.identity = identity
		c.entries[runID] = entry
		c.recency.MoveToBack(entry.element)
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]cachedStoredWorkflowIdentity)
		c.recency = containerlist.New()
	}
	if len(c.entries) >= storedWorkflowIdentityCacheCapacity {
		oldest := c.recency.Front()
		delete(c.entries, oldest.Value.(string))
		c.recency.Remove(oldest)
	}
	element := c.recency.PushBack(runID)
	c.entries[runID] = cachedStoredWorkflowIdentity{identity: identity, element: element}
}

func (c *storedWorkflowIdentityCache) delete(runID string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, found := c.entries[runID]
	if !found {
		return
	}
	delete(c.entries, runID)
	c.recency.Remove(entry.element)
}

func NewResourceManager(clientManager ClientManagerInterface, options *ResourceManagerOptions) *ResourceManager {
	rm := &ResourceManager{
		experimentStore:           clientManager.ExperimentStore(),
		pipelineStore:             clientManager.PipelineStore(),
		jobStore:                  clientManager.JobStore(),
		runStore:                  clientManager.RunStore(),
		taskStore:                 clientManager.TaskStore(),
		artifactStore:             clientManager.ArtifactStore(),
		artifactTaskStore:         clientManager.ArtifactTaskStore(),
		resourceReferenceStore:    clientManager.ResourceReferenceStore(),
		dBStatusStore:             clientManager.DBStatusStore(),
		defaultExperimentStore:    clientManager.DefaultExperimentStore(),
		objectStore:               clientManager.ObjectStore(),
		execClient:                clientManager.ExecClient(),
		swfClient:                 clientManager.SwfClient(),
		k8sCoreClient:             clientManager.KubernetesCoreClient(),
		subjectAccessReviewClient: clientManager.SubjectAccessReviewClient(),
		tokenReviewClient:         clientManager.TokenReviewClient(),
		logArchive:                clientManager.LogArchive(),
		time:                      clientManager.Time(),
		uuid:                      clientManager.UUID(),
		authenticators:            clientManager.Authenticators(),
		options:                   options,
	}
	dispatcher, err := apiserverPlugins.GetPluginDispatcher(rm.k8sCoreClient, rm.runStore)
	if err != nil {
		glog.Errorf("failed to create plugin dispatcher: %s", err)
	}
	rm.pluginDispatcher = dispatcher
	return rm
}

func (r *ResourceManager) getWorkflowClient(namespace string) util.ExecutionInterface {
	return r.execClient.Execution(namespace)
}

func (r *ResourceManager) getScheduledWorkflowClient(namespace string) scheduledworkflowclient.ScheduledWorkflowInterface {
	return r.swfClient.ScheduledWorkflow(namespace)
}

// Creates a new experiment.
func (r *ResourceManager) CreateExperiment(experiment *model.Experiment) (*model.Experiment, error) {
	if common.IsMultiUserMode() {
		if experiment.Namespace == "" {
			return nil, util.NewInvalidInputError("Namespace cannot be empty")
		}
	}
	return r.experimentStore.CreateExperiment(experiment)
}

// Fetches an experiment with the given id.
func (r *ResourceManager) GetExperiment(experimentId string) (*model.Experiment, error) {
	return r.experimentStore.GetExperiment(experimentId)
}

// Fetches experiments with the given filtering and listing options.
func (r *ResourceManager) ListExperiments(filterContext *model.FilterContext, opts *list.Options) ([]*model.Experiment, int, string, error) {
	return r.experimentStore.ListExperiments(filterContext, opts)
}

// Deletes the experiment with the given id.
func (r *ResourceManager) DeleteExperiment(experimentId string) error {
	defaultExperimentId, err := r.GetDefaultExperimentId()
	if err != nil {
		return util.Wrapf(err, "Failed to delete experiment %v due to error fetching the default experiment id", experimentId)
	}
	if defaultExperimentId != "" && experimentId == defaultExperimentId {
		return util.NewBadRequestError(util.NewInvalidInputError("Experiment id cannot be equal to the default id %v", defaultExperimentId), "Failed to delete experiment %v. The default experiment cannot be deleted", experimentId)
	}
	if _, err := r.experimentStore.GetExperiment(experimentId); err != nil {
		return util.Wrapf(err, "Failed to delete experiment %v due to error fetching it", experimentId)
	}
	return r.experimentStore.DeleteExperiment(experimentId)
}

// Archives the experiment with the given id.
func (r *ResourceManager) ArchiveExperiment(ctx context.Context, experimentId string) error {
	// To archive an experiment
	// (1) update our persistent agent to disable CRDs of jobs in experiment
	// (2) update database to
	// (2.1) archive experiments
	// (2.2) archive runs
	// (2.3) disable jobs
	opts, err := list.NewOptions(&model.Job{}, 50, "name", nil)
	if err != nil {
		return util.NewInternalServerError(err,
			"Failed to archive experiment %v", experimentId)
	}
	for {
		jobs, _, newToken, err := r.jobStore.ListJobs(&model.FilterContext{
			ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: experimentId},
		}, opts)
		if err != nil {
			return util.NewInternalServerError(err,
				"Failed to list jobs of to-be-archived experiment %v", experimentId)
		}
		for _, job := range jobs {
			k8sNamespace := job.Namespace
			if k8sNamespace == "" {
				k8sNamespace = common.GetPodNamespace()
			}
			_, err = r.getScheduledWorkflowClient(k8sNamespace).Patch(
				ctx,
				job.K8SName,
				types.MergePatchType,
				[]byte(fmt.Sprintf(`{"spec":{"enabled":%s}}`, strconv.FormatBool(false))))
			if err != nil {
				if util.IsNotFound(err) {
					// A missing ScheduledWorkflow cannot trigger runs, so it is already disabled.
					glog.Infof("Archiving experiment '%v', but skipped disabling ScheduledWorkflow '%v' of recurring run '%v' in namespace '%v' because it was not found", experimentId, job.K8SName, job.UUID, k8sNamespace)
					continue
				}
				return util.NewInternalServerError(err,
					"Failed to disable job %v while archiving experiment %v", job.UUID, experimentId)
			}
		}
		if newToken == "" {
			break
		} else {
			opts, err = list.NewOptionsFromToken(newToken, 50)
			if err != nil {
				return util.NewInternalServerError(err,
					"Failed to create list jobs options from page token when archiving experiment %v", experimentId)
			}
		}
	}
	return r.experimentStore.ArchiveExperiment(experimentId)
}

// Un-archives the experiment with the given id.
func (r *ResourceManager) UnarchiveExperiment(experimentId string) error {
	return r.experimentStore.UnarchiveExperiment(experimentId)
}

// ListPipelines returns a list of pipelines.
func (r *ResourceManager) ListPipelines(filterContext *model.FilterContext, opts *list.Options, tagFilters ...map[string]string) ([]*model.Pipeline, int, string, error) {
	var resolvedTagFilters map[string]string
	if len(tagFilters) > 0 {
		resolvedTagFilters = tagFilters[0]
	}
	pipelines, totalSize, nextPageToken, err := r.pipelineStore.ListPipelines(filterContext, opts, resolvedTagFilters)
	if err != nil {
		err = util.Wrapf(err, "Failed to list pipelines with context %v, options %v", filterContext, opts)
	}
	return pipelines, totalSize, nextPageToken, err
}

// Returns a pipeline.
func (r *ResourceManager) GetPipeline(pipelineId string) (*model.Pipeline, error) {
	if pipeline, err := r.pipelineStore.GetPipeline(pipelineId); err != nil {
		return nil, util.Wrapf(err, "Failed to get a pipeline with id %v", pipelineId)
	} else {
		return pipeline, nil
	}
}

// Returns a pipeline specified by name and namespace.
func (r *ResourceManager) GetPipelineByNameAndNamespace(name string, namespace string) (*model.Pipeline, error) {
	if pipeline, err := r.pipelineStore.GetPipelineByNameAndNamespace(name, namespace); err != nil {
		return nil, util.Wrapf(err, "Failed to get a pipeline named %v in namespace %v", name, namespace)
	} else {
		return pipeline, nil
	}
}

// Deletes a pipeline. Does not delete pipeline spec in the object storage.
// If cascade is false, fails if the pipeline has existing pipeline versions.
// If cascade is true, deletes all pipeline versions first, then deletes the pipeline.
func (r *ResourceManager) DeletePipeline(pipelineId string, cascade bool) error {
	// Check if pipeline exists
	_, err := r.pipelineStore.GetPipeline(pipelineId)
	if err != nil {
		return util.Wrapf(err, "Failed to delete pipeline with id %v as it was not found", pipelineId)
	}

	if cascade {
		// Delete pipeline and all its versions atomically in a single transaction.
		err = r.pipelineStore.DeletePipelineAndVersions(pipelineId)
		if err != nil {
			return util.Wrapf(err, "Failed to cascade delete pipeline %v and its versions", pipelineId)
		}
		return nil
	}

	// Non-cascade: any version blocks the delete, regardless of whether the default resolves. Ask the store
	// for a single id: listing converts every version's manifest just to reject the request.
	pipelineVersionID, err := r.pipelineStore.GetAnyPipelineVersionID(pipelineId)
	if err != nil {
		return util.Wrapf(err, "Failed to delete pipeline with id %v as it failed to check existing pipeline versions", pipelineId)
	}
	if pipelineVersionID != "" {
		return util.NewInvalidInputError("Failed to delete pipeline with id %v as it has existing pipeline versions (e.g. %v). Set cascade=true to delete all versions", pipelineId, pipelineVersionID)
	}

	// Mark pipeline as deleting so it's not visible to user.
	err = r.pipelineStore.UpdatePipelineStatus(pipelineId, model.PipelineDeleting)
	if err != nil {
		return util.Wrapf(err, "Failed to change the status of pipeline id %v to DELETING", pipelineId)
	}

	// Delete a pipeline.
	err = r.pipelineStore.DeletePipeline(pipelineId)
	if err != nil {
		return util.Wrapf(err, "Failed to delete pipeline DB entry for pipeline id %v", pipelineId)
	}
	return nil
}

// MaxTagKeyLength is the maximum allowed length (in characters) for a tag key.
// Consistent with Kubernetes label value length limit (63 characters).
const MaxTagKeyLength = model.MaxTagKeyLength

// MaxTagValueLength is the maximum allowed length (in characters) for a tag value.
// Consistent with Kubernetes label value length limit (63 characters).
const MaxTagValueLength = model.MaxTagValueLength

// MaxTagsPerEntity is the maximum number of tags allowed on a single pipeline or pipeline version.
const MaxTagsPerEntity = model.MaxTagsPerEntity

// UpdatePipeline updates mutable fields of a pipeline (display_name, tags).
// Both fields are updated in a single transaction via UpdatePipelineFields.
func (r *ResourceManager) UpdatePipeline(pipelineID string, displayName string, tags map[string]string) (*model.Pipeline, error) {
	if pipelineID == "" {
		return nil, util.NewInvalidInputError("pipeline id cannot be empty when updating pipeline")
	}
	if err := model.ValidateTags(tags); err != nil {
		return nil, err
	}
	// Update fields and tags in a single transaction to prevent deadlocks.
	if err := r.pipelineStore.UpdatePipelineFields(pipelineID, displayName, tags); err != nil {
		return nil, util.Wrap(err, "Failed to update pipeline")
	}
	// Return the updated pipeline.
	return r.pipelineStore.GetPipeline(pipelineID)
}

// UpdatePipelineVersion updates mutable fields of a pipeline version (display_name, tags)
// in a single transaction to prevent deadlocks.
func (r *ResourceManager) UpdatePipelineVersion(pipelineVersionID string, displayName string, tags map[string]string) (*model.PipelineVersion, error) {
	if pipelineVersionID == "" {
		return nil, util.NewInvalidInputError("pipeline version id cannot be empty when updating pipeline version")
	}
	if err := model.ValidateTags(tags); err != nil {
		return nil, err
	}
	// Update fields and tags in a single transaction to prevent deadlocks.
	if err := r.pipelineStore.UpdatePipelineVersionFields(pipelineVersionID, displayName, tags); err != nil {
		return nil, util.Wrap(err, "Failed to update pipeline version")
	}
	// Return the updated pipeline version.
	return r.pipelineStore.GetPipelineVersion(pipelineVersionID)
}

// Creates a pipeline, but does not create a pipeline version.
// Call CreatePipelineVersion to create a pipeline version.
func (r *ResourceManager) CreatePipeline(p *model.Pipeline) (*model.Pipeline, error) {
	if p.Name == "" {
		return nil, util.NewInvalidInputError("pipeline's name cannot be empty")
	}

	if p.DisplayName == "" {
		p.DisplayName = p.Name
	}

	if err := model.ValidateTags(p.Tags); err != nil {
		return nil, err
	}

	// Create a record in KFP DB (only pipelines table)
	newPipeline, err := r.pipelineStore.CreatePipeline(p)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline in PipelineStore")
	}

	newPipeline.Status = model.PipelineReady
	err = r.pipelineStore.UpdatePipelineStatus(
		newPipeline.UUID,
		newPipeline.Status,
	)
	if err != nil {
		return nil, util.Wrap(err, "Failed to update status of a pipeline after creation")
	}
	return newPipeline, nil
}

// Creates a pipeline and a pipeline version.
// This is used when two resources need to be created in a single DB transaction.
func (r *ResourceManager) CreatePipelineAndPipelineVersion(p *model.Pipeline, pv *model.PipelineVersion) (*model.Pipeline, *model.PipelineVersion, error) {
	if err := model.ValidateTags(p.Tags); err != nil {
		return nil, nil, err
	}
	if err := model.ValidateTags(pv.Tags); err != nil {
		return nil, nil, err
	}

	// Fetch pipeline spec, verify it, and parse parameters
	pipelineSpecBytes, pipelineSpecURI, err := r.fetchTemplateFromPipelineVersion(context.Background(), pv)
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to create a pipeline and a pipeline version as template is broken")
	}
	pv.PipelineSpec = model.LargeText(string(pipelineSpecBytes))
	if pipelineSpecURI != "" {
		pv.PipelineSpecURI = model.LargeText(pipelineSpecURI)
	}
	templateOptions := template.TemplateOptions{
		CacheDisabled:          r.options.CacheDisabled,
		DefaultWorkspace:       r.options.DefaultWorkspace,
		MLPipelineTLSEnabled:   r.options.MLPipelineTLSEnabled,
		DefaultRunAsUser:       r.options.DefaultRunAsUser,
		DefaultRunAsGroup:      r.options.DefaultRunAsGroup,
		DefaultRunAsNonRoot:    r.options.DefaultRunAsNonRoot,
		DefaultHostUsers:       r.options.DefaultHostUsers,
		DefaultPVCStorageClass: r.options.DefaultPVCStorageClass,
	}
	tmpl, err := template.New(pipelineSpecBytes, templateOptions)
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to create a pipeline and a pipeline version due to template creation error")
	}

	// Validate pipeline's name in:
	// 1. IR pipeline spec
	// 2. display name must be non-empty
	pipelineSpecName := ""
	if tmpl.IsV2() {
		pipelineSpecName = tmpl.V2PipelineName()
		if err := common.ValidatePipelineName(pipelineSpecName); err != nil {
			return nil, nil, err
		}
	}
	if pv.Name == "" && p.Name == "" {
		if pipelineSpecName == "" {
			return nil, nil, util.NewInvalidInputError("pipeline's name cannot be empty")
		}
		pv.Name = pipelineSpecName
		p.Name = pipelineSpecName
	} else if pv.Name == "" {
		pv.Name = p.Name
	} else if p.Name == "" {
		p.Name = pv.Name
	}

	if pv.DisplayName == "" {
		pv.DisplayName = pv.Name
	}

	if p.DisplayName == "" {
		p.DisplayName = p.Name
	}

	// Parse parameters
	paramsJSON, err := tmpl.ParametersJSON()
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to create a pipeline and a pipeline version due to error converting parameters to json")
	}
	pv.Parameters = model.LargeText(paramsJSON)
	pv.PipelineSpec = model.LargeText(string(tmpl.Bytes()))

	// Create records in KFP DB (both pipelines and pipeline_versions tables)
	newPipeline, newVersion, err := r.pipelineStore.CreatePipelineAndPipelineVersion(p, pv)
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to create a pipeline and a pipeline version")
	}

	newPipeline.Status = model.PipelineReady
	err = r.pipelineStore.UpdatePipelineStatus(
		newPipeline.UUID,
		newPipeline.Status,
	)
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to update status of a new pipeline after creation")
	}
	newVersion.Status = model.PipelineVersionReady
	err = r.pipelineStore.UpdatePipelineVersionStatus(
		newVersion.UUID,
		newVersion.Status,
	)
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to update status of a new pipeline version after creation")
	}

	return newPipeline, newVersion, nil
}

// Updates the status of a pipeline.
func (r *ResourceManager) UpdatePipelineStatus(pipelineId string, status model.PipelineStatus) error {
	err := r.pipelineStore.UpdatePipelineStatus(pipelineId, status)
	if err != nil {
		return util.Wrapf(err, "Failed to update the status of pipeline id %v to %v", pipelineId, status)
	}
	return nil
}

// Updates the status of a pipeline version.
func (r *ResourceManager) UpdatePipelineVersionStatus(pipelineVersionId string, status model.PipelineVersionStatus) error {
	err := r.pipelineStore.UpdatePipelineVersionStatus(pipelineVersionId, status)
	if err != nil {
		return util.Wrapf(err, "Failed to update the status of pipeline version id %v to %v", pipelineVersionId, status)
	}
	return nil
}

func (r *ResourceManager) getPipelineLatestTemplate(ctx context.Context, pipelineID string) ([]byte, error) {
	// Verify pipeline exists
	_, err := r.pipelineStore.GetPipeline(pipelineID)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get the latest template as pipeline was not found")
	}

	latestPipelineVersion, err := r.pipelineStore.GetDefaultPipelineVersion(pipelineID)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get the latest template for a pipeline")
	}

	// Fetch template []byte array
	if bytes, _, err := r.fetchTemplateFromPipelineVersion(ctx, latestPipelineVersion); err != nil {
		return nil, util.Wrapf(err, "Failed to get the latest template for pipeline with id %v", pipelineID)
	} else {
		return bytes, nil
	}
}

// GetPipelineLatestTemplate returns the latest template for a specified pipeline ID.
func (r *ResourceManager) GetPipelineLatestTemplate(pipelineID string) ([]byte, error) {
	return r.getPipelineLatestTemplate(context.Background(), pipelineID)
}

// Creates a run and schedule a workflow CR.
// Manifest's namespace gets overwritten with the run.Namespace.
// Creating a run from recurring run prioritizes recurring run's pipeline spec over the run's one.
func (r *ResourceManager) CreateRun(ctx context.Context, run *model.Run) (*model.Run, error) {
	// Caller-supplied IDs can refer to imported history. Reject them before
	// creating a workflow or invoking plugins, rather than at the SQL insert.
	if run.UUID != "" {
		existing, err := r.runStore.GetRun(run.UUID, false)
		if err != nil && !util.IsUserErrorCodeMatch(err, codes.NotFound) {
			return nil, util.Wrapf(err, "Failed to check supplied run ID %s before creation", run.UUID)
		}
		if err == nil {
			if err := importedRunMutationError(existing); err != nil {
				return nil, err
			}
		}
	}
	if !common.IsMultiUserMode() && run.RecurringRunId != "" && run.DisplayName != "" {
		existingRunID, err := r.runStore.GetRunByRecurringRunIDAndDisplayName(run.RecurringRunId, run.DisplayName)
		if err != nil {
			return nil, util.Wrap(err, "Failed to check for an existing scheduled run")
		}
		if existingRunID != "" {
			existing, err := r.runStore.GetRun(existingRunID, true)
			if err != nil {
				return nil, err
			}
			if err := r.authorizeStoredRunServiceAccount(ctx, existing); err != nil {
				return nil, util.Wrap(err, "Failed to acknowledge a scheduled run due to service account authorization error")
			}
			return existing, nil
		}
	}
	var err error

	// TODO(gkcalat): consider changing the flow. Other resource UUIDs are assigned by their respective stores (DB).
	// Proposed flow:
	// 1. Create an entry and assign creation timestamp and uuid.
	// 2. Create a workflow CR.
	// 3. Update a record in the DB with scheduled timestamp, state, etc.
	// 4. Persistence agent will call apiserver to update the records later.
	if run.UUID == "" {
		// For runs created from a recurring run, derive a deterministic run ID from the
		// recurring run ID and display name. Concurrent triggers (e.g. multiple controller
		// replicas) then converge on the same primary key, so the second insert collides
		// and is resolved idempotently by the run store instead of creating a duplicate.
		if run.RecurringRunId != "" && run.DisplayName != "" {
			run.UUID = util.NewDeterministicUUID(run.RecurringRunId + "/" + run.DisplayName)
		} else {
			uuid, err := r.uuid.NewRandom()
			if err != nil {
				return nil, util.NewInternalServerError(err, "Failed to generate run ID")
			}
			run.UUID = uuid.String()
		}
	}
	run.RunDetails.CreatedAtInSec = r.time.Now().Unix()
	runWorkflowOptions := template.RunWorkflowOptions{
		RunID: run.UUID,
		RunAt: run.CreatedAtInSec,
	}
	var owner *scheduledworkflow.ScheduledWorkflow
	var tick *recurringRunTick
	if run.RecurringRunId != "" {
		job, err := r.jobStore.GetJob(run.RecurringRunId)
		if err != nil {
			return nil, util.Wrap(err, "Failed to retrieve recurring run")
		}
		if run.EnableCaching == nil {
			// ScheduledWorkflows without a workflow resource do not carry the
			// override, so take it from the stored recurring run.
			run.EnableCaching = job.EnableCaching
		}
		ownerNamespace := job.Namespace
		if common.IsMultiUserMode() && r.IsEmptyNamespace(ownerNamespace) {
			ownerNamespace = run.Namespace
		}
		owner, err = r.swfClient.ScheduledWorkflow(ownerNamespace).Get(ctx, job.K8SName, v1.GetOptions{})
		if err != nil {
			return nil, util.Wrap(err, "Failed to retrieve ScheduledWorkflow")
		}
		index := int64(1)
		if common.IsMultiUserMode() {
			tick, err = r.prepareRecurringRunTick(run, owner, run.CreatedAtInSec)
			if err != nil {
				return nil, util.Wrap(err, "Failed to prepare the authorized scheduled tick")
			}
			index = tick.index
			run.UUID = util.NewDeterministicUUID(run.RecurringRunId + "/tick/" + strconv.FormatInt(index, 10))
			if tick.replay != nil {
				run.UUID = tick.replay.UUID
			}
			run.CreatedAtInSec = tick.createdAt
			run.ScheduledAtInSec = tick.scheduledAt
			runWorkflowOptions.RunID = run.UUID
			runWorkflowOptions.RunAt = run.CreatedAtInSec
		} else if owner.Status.Trigger.LastIndex != nil {
			index = *owner.Status.Trigger.LastIndex + 1
		}
		runWorkflowOptions.RecurringRunIndex = &index
	}
	if tick != nil && tick.replay != nil {
		// Acknowledgement does not reconstruct the execution template. Preparation
		// restores the job's effective account, including for reporter-recovered
		// runs without a stored account. The server checks pipeline and namespace access.
		return r.authorizeRecurringRunReplay(ctx, run, tick.replay)
	}
	// Create a template based on the manifest of an existing pipeline version or used-provided manifest.
	// Update the run.PipelineSpec if an existing pipeline version is used.
	tmpl, _, err := r.fetchTemplateFromPipelineSpec(ctx, &run.PipelineSpec)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create a run due to error fetching manifest")
	}

	executionSpec, err := tmpl.RunWorkflow(run, runWorkflowOptions)
	if err != nil {
		return nil, util.Wrap(err, "Failed to generate the ExecutionSpec")
	}
	err = executionSpec.Validate(false, false)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to validate workflow for (%+v)", executionSpec.ExecutionName())
	}
	// Create argo workflow CR resource
	k8sNamespace := run.Namespace
	if k8sNamespace == "" {
		k8sNamespace = common.GetPodNamespace()
	}
	if k8sNamespace == "" {
		return nil, util.NewInternalServerError(util.NewInvalidInputError("Namespace cannot be empty when creating an Argo workflow. Check if you have specified POD_NAMESPACE or try adding the parent namespace to the request"), "Failed to create a run due to empty namespace")
	}

	executionSpec.SetExecutionNamespace(k8sNamespace)
	if owner != nil {
		executionSpec.SetOwnerReferences(owner)
		scheduledAt := run.CreatedAtInSec
		if run.ScheduledAtInSec > 0 {
			scheduledAt = run.ScheduledAtInSec
		}
		executionSpec.SetCannonicalLabels(owner.Name, scheduledAt, *runWorkflowOptions.RecurringRunIndex)
	}

	allowCompilerPodSpecPatch := tmpl.GetTemplateType() == template.V2
	if err := r.authorizeExecutionServiceAccounts(ctx, executionSpec, allowCompilerPodSpecPatch, k8sNamespace, "create_run"); err != nil {
		return nil, util.Wrap(err, "Failed to create a run due to service account authorization error")
	}

	if tick != nil {
		if err := r.claimRecurringRunTick(run, tick); err != nil {
			return nil, err
		}
	}

	// Run plugin lifecycle hooks before workflow creation.
	pendingRun := &apiserverPlugins.PendingRun{
		RunID:             run.UUID,
		DisplayName:       run.DisplayName,
		Namespace:         k8sNamespace,
		PipelineID:        run.PipelineSpec.PipelineId,        //nolint:staticcheck // QF1008
		PipelineVersionID: run.PipelineSpec.PipelineVersionId, //nolint:staticcheck // QF1008
		PluginsInput:      (*string)(run.PluginsInputString),
	}
	runPersisted := false
	workflowCreated := false
	workflowOutcomeUnknown := false

	// Registered before OnBeforeRunCreation so plugin resources created before a
	// failure in that call are cleaned up too.
	defer func() {
		if runPersisted || run.PluginsOutputString == nil {
			return
		}
		if !workflowCreated {
			if workflowOutcomeUnknown {
				glog.Warningf("Workflow creation for run %q may have succeeded; leaving plugin resources open", run.UUID)
				return
			}
			if err := r.pluginDispatcher.OnRunCreationRejected(ctx, pendingRun); err != nil {
				glog.Warningf("Failed to clean up rejected creation for run %q: %v", run.UUID, err)
			}
			return
		}
		if pr, prErr := apiserverPlugins.ModelToPersistedRun(run, k8sNamespace); prErr == nil {
			r.pluginDispatcher.OnRunEnd(ctx, pr)
		}
	}()

	pluginErr := r.pluginDispatcher.OnBeforeRunCreation(ctx, pendingRun, executionSpec)
	// Copy plugin output back to the model, also on failure, so cleanup sees it.
	if pendingRun.PluginsOutput != nil {
		lt := model.LargeText(*pendingRun.PluginsOutput)
		run.PluginsOutputString = &lt
	}
	if pluginErr != nil {
		return nil, pluginErr
	}

	if r.pluginDispatcher.PluginsRegistered() {
		if err := r.authorizeExecutionServiceAccounts(ctx, executionSpec, allowCompilerPodSpecPatch, k8sNamespace, "create_run_after_plugins"); err != nil {
			return nil, util.Wrap(err, "Failed to create a run due to service account authorization error after plugin processing")
		}
	}
	if run.RecurringRunId != "" {
		if err := apiserverPlugins.SetExecutionPluginParents(pendingRun, executionSpec); err != nil {
			return nil, util.NewInternalServerError(err, "Failed to record recurring-run plugin parents")
		}
	}

	newExecSpec, executionCreated, err := r.createRunExecution(ctx, run, executionSpec)
	if err != nil {
		workflowOutcomeUnknown = !isConfirmedCreateRejection(err)
		if err, ok := err.(net.Error); ok && err.Timeout() {
			return nil, util.NewUnavailableServerError(err, "Failed to create a workflow for (%s) - try again later", executionSpec.ExecutionName())
		}
		return nil, util.NewInternalServerError(err, "Failed to create a workflow for (%s)", executionSpec.ExecutionName())
	}
	if !executionCreated {
		// Cleanup must preserve the creator's parents and persisted plugin output.
		runPersisted = true
		if err := r.pluginDispatcher.OnRunCreationDiscarded(ctx, pendingRun, newExecSpec); err != nil {
			glog.Warningf("Failed to clean up discarded creation for run %q: %v", run.UUID, err)
		}
		// The absence of local plugin output does not mean the creator had none.
		// Only the creator or persistence agent may persist the existing execution.
		existing, err := r.runStore.GetRun(run.UUID, true)
		if err != nil {
			return nil, util.NewUnavailableServerError(err, "Retry after the scheduled run creator or persistence agent finishes persistence")
		}
		// The execution is this recurring run's, but the run ID alone does not
		// prove that the record persisted under it is. Namespaces are a tenant
		// boundary only in multi-user mode.
		if existing.RecurringRunId != run.RecurringRunId ||
			(common.IsMultiUserMode() && existing.Namespace != k8sNamespace) {
			return nil, util.NewAlreadyExistError(
				"Failed to create a new run. Run %v already exists and does not belong to recurring run %v", run.UUID, run.RecurringRunId)
		}
		return existing, nil
	}
	workflowCreated = true
	// Update the run with the new scheduled workflow
	run.Namespace = k8sNamespace
	run.K8SName = newExecSpec.ExecutionName()
	run.ServiceAccount = newExecSpec.ServiceAccount()
	// TODO(gkcalat): consider to avoid updating runtime manifest at create time and let
	// persistence agent update the runtime data.
	run.PipelineRuntimeManifest = model.LargeText(newExecSpec.ToStringForStore())
	// Assign the scheduled at time
	if run.RunDetails.ScheduledAtInSec == 0 {
		// if there is no scheduled time, then we assume this run is scheduled at the same time it is created
		run.RunDetails.ScheduledAtInSec = run.RunDetails.CreatedAtInSec
	}
	run.State = model.RuntimeStatePending
	run.Conditions = string(run.State.ToExecutionPhase())

	newRun, err := r.runStore.CreateRun(run)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a run")
	}

	runPersisted = true

	// Upon run creation, update owning experiment
	err = r.experimentStore.SetLastRunTimestamp(newRun)
	if err != nil {
		return nil, util.Wrap(err, fmt.Sprintf("Failed to set last run timestamp on experiment %s for run %s", newRun.ExperimentId, newRun.UUID))
	}

	return newRun, nil
}

// isConfirmedCreateRejection reports whether the Kubernetes API server refused
// to create the Workflow. A lost response, a timeout or a 5xx can follow a
// successful create, and AlreadyExists means a Workflow exists.
func isConfirmedCreateRejection(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) || apierrors.IsAlreadyExists(err) {
		return false
	}
	code := status.Status().Code
	return code >= 400 && code < 500
}

// ReconcileSwfCrs reconciles the ScheduledWorkflow CRs based on existing jobs.
func (r *ResourceManager) ReconcileSwfCrs(ctx context.Context) error {
	filterContext := &model.FilterContext{
		ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: common.GetPodNamespace()},
	}

	opts := list.EmptyOptions()

	jobs, _, _, err := r.jobStore.ListJobs(filterContext, opts)
	if err != nil {
		return util.Wrap(err, "Failed to reconcile ScheduledWorkflow Kubernetes resources")
	}

	for i := range jobs {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		// If the pipeline isn't pinned, skip it. The runs API is used directly by the ScheduledWorkflow controller
		// in this case with just the pipeline ID and optionally the pipeline version ID.
		if jobs[i].PipelineSpecManifest == "" && jobs[i].WorkflowSpecManifest == "" {
			continue
		}

		var newScheduledWorkflow *scheduledworkflow.ScheduledWorkflow
		if common.IsMultiUserMode() {
			// Preserve API routing across restarts instead of restoring an embedded workflow.
			newScheduledWorkflow, err = template.NewGenericScheduledWorkflow(jobs[i])
		} else {
			tmpl, _, templateErr := r.fetchTemplateFromPipelineSpec(ctx, &jobs[i].PipelineSpec)
			if templateErr != nil {
				return failedToReconcileSwfCrsError(templateErr)
			}
			newScheduledWorkflow, err = tmpl.ScheduledWorkflow(jobs[i])
		}
		if err != nil {
			return failedToReconcileSwfCrsError(err)
		}
		// The names are informational, so a failed lookup keeps the current
		// names instead of blocking reconciliation.
		namesErr := r.setScheduledWorkflowPipelineNames(newScheduledWorkflow)
		if namesErr != nil {
			glog.Warningf("Keeping the pipeline names of ScheduledWorkflow %v/%v: %v", jobs[i].Namespace, jobs[i].K8SName, namesErr)
		}

		for {
			currentScheduledWorkflow, err := r.getScheduledWorkflowClient(jobs[i].Namespace).Get(ctx, jobs[i].K8SName, v1.GetOptions{})
			if err != nil {
				if util.IsNotFound(err) {
					break
				}
				return failedToReconcileSwfCrsError(err)
			}
			if namesErr != nil {
				newScheduledWorkflow.Spec.PipelineName = currentScheduledWorkflow.Spec.PipelineName
				newScheduledWorkflow.Spec.PipelineVersionName = currentScheduledWorkflow.Spec.PipelineVersionName
			}

			if !reflect.DeepEqual(currentScheduledWorkflow.Spec, newScheduledWorkflow.Spec) {
				currentScheduledWorkflow.Spec = newScheduledWorkflow.Spec
				err = r.updateSwfCrSpec(ctx, jobs[i].Namespace, currentScheduledWorkflow)
				if err != nil {
					if apierrors.IsConflict(errors.Unwrap(err)) {
						continue
					} else if util.IsNotFound(errors.Cause(err)) {
						break
					}
					return failedToReconcileSwfCrsError(err)
				}
			}
			break
		}
	}

	return nil
}

func failedToReconcileSwfCrsError(err error) error {
	return util.Wrap(err, "Failed to reconcile ScheduledWorkflow Kubernetes resources")
}

func (r *ResourceManager) updateSwfCrSpec(ctx context.Context, k8sNamespace string, scheduledWorkflow *scheduledworkflow.ScheduledWorkflow) error {
	_, err := r.getScheduledWorkflowClient(k8sNamespace).Update(ctx, scheduledWorkflow)
	if err != nil {
		return util.Wrap(err, "Failed to update ScheduledWorkflow")
	}
	return nil
}

// Fetches a run with a given id.
// GetRun fetches a run with full task hydration (backward compatible).
func (r *ResourceManager) GetRun(runId string) (*model.Run, error) {
	return r.GetRunWithHydration(runId, true)
}

// GetRunWithHydration fetches a run with optional task hydration.
// If hydrateTasks is true, full task details are loaded (expensive operation).
// If hydrateTasks is false, only task count is populated (lightweight operation).
func (r *ResourceManager) GetRunWithHydration(runID string, hydrateTasks bool) (*model.Run, error) {
	run, err := r.runStore.GetRun(runID, hydrateTasks)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to fetch run %v", runID)
	}
	return run, nil
}

// ListRuns fetches runs with full task hydration (backward compatible).
func (r *ResourceManager) ListRuns(filterContext *model.FilterContext, opts *list.Options) ([]*model.Run, int, string, error) {
	return r.ListRunsWithHydration(filterContext, opts, true)
}

// ListRunsWithHydration fetches runs with a given set of filtering and listing options.
// If hydrateTasks is true, full task details are loaded (expensive operation).
// If hydrateTasks is false, only task counts are populated (lightweight operation).
func (r *ResourceManager) ListRunsWithHydration(filterContext *model.FilterContext, opts *list.Options, hydrateTasks bool) ([]*model.Run, int, string, error) {
	runs, totalSize, nextPageToken, err := r.runStore.ListRuns(filterContext, opts, hydrateTasks)
	if err != nil {
		return nil, 0, "", util.Wrap(err, "Failed to list runs")
	}
	return runs, totalSize, nextPageToken, nil
}

// Archives a run with a given id.
func (r *ResourceManager) ArchiveRun(runId string) error {
	if _, err := r.GetRun(runId); err != nil {
		return util.Wrapf(err, "Failed to archive run %v as it failed to be retrieved", runId)
	}
	if err := r.runStore.ArchiveRun(runId); err != nil {
		return util.Wrapf(err, "Failed to archive run %v", runId)
	}
	return nil
}

// Un-archives a run with a given id.
func (r *ResourceManager) UnarchiveRun(runId string) error {
	run, err := r.GetRun(runId)
	if err != nil {
		return util.Wrapf(err, "Failed to unarchive run %v as it does not exist", runId)
	}
	if run.ExperimentId == "" {
		experimentRef, err := r.resourceReferenceStore.GetResourceReference(runId, model.RunResourceType, model.ExperimentResourceType)
		if err != nil {
			return util.Wrapf(err, "Failed to unarchive run %v due to resource references fetching error", runId)
		}
		run.ExperimentId = experimentRef.ReferenceUUID
	}

	experiment, err := r.GetExperiment(run.ExperimentId)
	if err != nil {
		return util.Wrapf(err, "Failed to unarchive run %v due to experiment fetching error", runId)
	}
	if experiment.StorageState.ToV2() == model.StorageStateArchived {
		return util.NewFailedPreconditionError(
			errors.New("Unarchive the experiment first to allow the run to be restored"),
			"%s", fmt.Sprintf("Failed to unarchive run %v as experiment %v must be un-archived first", runId, run.ExperimentId),
		)
	}
	if err := r.runStore.UnarchiveRun(runId); err != nil {
		return util.Wrapf(err, "Failed to unarchive run %v", runId)
	}
	return nil
}

// newStandardBackoffPolicy returns a configured backoff policy for retrying operations.
func newStandardBackoffPolicy() backoff.BackOff {
	exponentialBackoff := backoff.NewExponentialBackOff()
	exponentialBackoff.InitialInterval = 100 * time.Millisecond
	exponentialBackoff.MaxInterval = 5 * time.Second
	return backoff.WithMaxRetries(exponentialBackoff, 10)
}

// Deletes a run entry with a given id.
func (r *ResourceManager) DeleteRun(ctx context.Context, runId string) error {
	run, err := r.GetRun(runId)
	if err != nil {
		return util.Wrapf(err, "Failed to delete run %v as it does not exist", runId)
	}
	if run.ImportedFrom != "" {
		if err := r.runStore.DeleteRun(runId); err != nil {
			return util.Wrapf(err, "Failed to delete imported run %s", runId)
		}
		r.storedWorkflowIdentities.delete(runId)
		return nil
	}
	if run.Namespace == "" {
		namespace, err := r.GetNamespaceFromExperimentId(run.ExperimentId)
		if err != nil {
			return util.Wrapf(err, "Failed to delete a run %v due to namespace fetching error", runId)
		}
		run.Namespace = namespace
	}
	k8sNamespace := run.Namespace
	if k8sNamespace == "" {
		k8sNamespace = common.GetPodNamespace()
	}
	err = r.getWorkflowClient(k8sNamespace).Delete(ctx, run.K8SName, v1.DeleteOptions{})
	if err != nil {
		// API won't need to delete the workflow CR
		// once persistent agent sync the state to DB and set TTL for it.
		glog.Warningf("Failed to delete run %v. Error: %v", run.K8SName, err.Error())
	}
	err = r.runStore.DeleteRun(runId)
	if err != nil {
		return util.Wrapf(err, "Failed to delete a run %v", runId)
	}
	r.storedWorkflowIdentities.delete(runId)

	if r.options.CollectMetrics {
		if run.Conditions == string(exec.ExecutionSucceeded) {
			if util.GetMetricValue(workflowSuccessCounter) > 0 {
				workflowSuccessCounter.WithLabelValues(run.Namespace, run.DisplayName).Dec()
			}
		} else {
			if util.GetMetricValue(workflowFailedCounter) > 0 {
				workflowFailedCounter.WithLabelValues(run.Namespace, run.DisplayName).Dec()
			}
		}
	}
	return nil
}

// Creates a task entry.
func (r *ResourceManager) CreateTask(t *model.Task) (*model.Task, error) {
	run, err := r.GetRun(t.RunUUID)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to create a task for run %v", t.RunUUID)
	}
	if err := importedRunMutationError(run); err != nil {
		return nil, err
	}
	if common.IsMultiUserMode() {
		// Use the same persisted ownership that authorizes this run, so a task
		// cannot be stored (and become a cache hit) in another namespace. The
		// experiment is deliberately not consulted unless the run has no owner.
		namespace, err := r.getNamespaceFromRun(run)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to resolve task namespace for run %v", t.RunUUID)
		}
		if r.IsEmptyNamespace(namespace) {
			return nil, util.NewInvalidInputError("Run %v has no owning namespace in multi-user mode; set the namespace of the run or its experiment", t.RunUUID)
		}
		if t.Namespace != "" && t.Namespace != namespace {
			return nil, util.NewInvalidInputError("Task namespace %q does not match run namespace %q; omit the task namespace or use the run namespace", t.Namespace, namespace)
		}
		t.Namespace = namespace
	} else {
		// Single-user task namespaces retain their experiment-based meaning;
		// the execution namespace is not a tenant ownership boundary.
		if run.ExperimentId == "" {
			defaultExperimentID, err := r.GetDefaultExperimentId()
			if err != nil {
				return nil, util.Wrapf(err, "Failed to create a task in run %v. Specify experiment id for the run or check if the default experiment exists", t.RunUUID)
			}
			run.ExperimentId = defaultExperimentID
		}
		if t.Namespace == "" {
			namespace, err := r.GetNamespaceFromExperimentId(run.ExperimentId)
			if err != nil {
				return nil, util.Wrapf(err, "Failed to create a task in run %v", t.RunUUID)
			}
			t.Namespace = namespace
		}
		if err := r.CheckExperimentBelongsToNamespace(run.ExperimentId, t.Namespace); err != nil {
			return nil, util.Wrapf(err, "Failed to create a task in run %v", t.RunUUID)
		}
	}

	newTask, err := r.taskStore.CreateTask(t)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to create a task in run %v", t.RunUUID)
	}
	return newTask, nil
}

// Fetches tasks with a given set of filtering and listing options.
// Namespace filtering only applies when namespace is non-empty.
func (r *ResourceManager) ListTasks(runID, parentID, namespace string, opts *list.Options) ([]*model.Task, int, string, error) {
	var filterContext *model.FilterContext

	switch {
	case runID != "" && parentID != "":
		tasks, totalSize, nextPageToken, err := r.taskStore.ListChildTasksByParentAndRun(parentID, runID, opts)
		if err != nil {
			return nil, 0, "", util.Wrap(err, "Failed to list tasks")
		}
		return tasks, totalSize, nextPageToken, nil
	case runID != "":
		filterContext = &model.FilterContext{
			ReferenceKey: &model.ReferenceKey{Type: model.RunResourceType, ID: runID},
		}
	case parentID != "":
		filterContext = &model.FilterContext{
			ReferenceKey: &model.ReferenceKey{Type: model.TaskResourceType, ID: parentID},
		}
	case namespace != "":
		// Namespace filter is set (can be empty string in single-user mode)
		filterContext = &model.FilterContext{
			ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: namespace},
		}
	default:
		filterContext = &model.FilterContext{}
	}

	tasks, totalSize, nextPageToken, err := r.taskStore.ListTasks(filterContext, opts)
	if err != nil {
		return nil, 0, "", util.Wrap(err, "Failed to list tasks")
	}
	return tasks, totalSize, nextPageToken, nil
}

func (r *ResourceManager) FindLatestCachedTask(namespace, fingerprint string) (*model.Task, error) {
	task, err := r.taskStore.FindLatestCachedTask(namespace, fingerprint)
	if err != nil {
		return nil, util.Wrap(err, "Failed to find latest cached task")
	}
	return task, nil
}

// Fetches recurring runs with given filtering and listing options.
func (r *ResourceManager) ListJobs(filterContext *model.FilterContext, opts *list.Options) ([]*model.Job, int, string, error) {
	return r.jobStore.ListJobs(filterContext, opts)
}

// Terminates a workflow by setting its activeDeadlineSeconds to 0.
func TerminateWorkflow(ctx context.Context, wfClient util.ExecutionInterface, name string) error {
	patchObj := util.GetTerminatePatch(util.CurrentExecutionType())
	patch, err := json.Marshal(patchObj)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to terminate workflow %s due to error parsing the patch", name)
	}
	operation := func() error {
		_, err = wfClient.Patch(ctx, name, types.MergePatchType, patch, v1.PatchOptions{})
		return util.Wrapf(err, "Failed to terminate workflow %s due to patching error", name)
	}
	err = backoff.Retry(operation, newStandardBackoffPolicy())
	if err != nil {
		return util.Wrapf(err, "Failed to terminate workflow %s due to patching error after multiple retries", name)
	}
	return nil
}

// Terminates a running run and the corresponding workflow.
func (r *ResourceManager) TerminateRun(ctx context.Context, runId string) error {
	run, err := r.GetRun(runId)
	if err != nil {
		return util.Wrapf(err, "Failed to terminate run %s due to error fetching the run", runId)
	}
	if err := importedRunMutationError(run); err != nil {
		return err
	}
	namespace, err := r.getNamespaceFromRunId(runId)
	if err != nil {
		return util.Wrapf(err, "Failed to terminate run %s due to error fetching its namespace", runId)
	}

	err = r.runStore.TerminateRun(runId)
	if err != nil {
		return util.Wrapf(err, "Failed to terminate run %s", runId)
	}

	if namespace == "" {
		namespace = common.GetPodNamespace()
	}
	err = TerminateWorkflow(ctx, r.getWorkflowClient(namespace), run.K8SName)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to terminate run %s due to error terminating its workflow", runId)
	}
	return nil
}

// Retries a run given its id.
func (r *ResourceManager) RetryRun(ctx context.Context, runId string) error {
	run, err := r.GetRun(runId)
	if err != nil {
		return util.Wrapf(err, "Failed to retry run %s due to error fetching the run", runId)
	}
	if err := importedRunMutationError(run); err != nil {
		return err
	}
	if run.StorageState.ToV2() == model.StorageStateArchived {
		return storage.NewArchivedRunRetryError(runId)
	}
	// TODO(gkcalat): consider using run.Namespace after migration logic will be available.
	namespace, err := r.getNamespaceFromRunId(runId)
	if err != nil {
		return util.Wrapf(err, "Failed to retry run %s due to error fetching its namespace", runId)
	}

	if run.RunDetails.WorkflowRuntimeManifest == "" {
		return util.NewBadRequestError(util.NewInvalidInputError("Workflow manifest cannot be empty"), "Failed to retry run %s due to error fetching workflow manifest", runId)
	}
	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.RunDetails.WorkflowRuntimeManifest))
	if err != nil {
		return util.NewInternalServerError(err, "Failed to retry run %s due to error parsing the workflow manifest", runId)
	}

	if err := execSpec.Decompress(); err != nil {
		return util.NewInternalServerError(err, "Failed to retry run %s due to error decompressing execution spec", runId)
	}

	if err := execSpec.Hydrate(ctx); err != nil {
		return util.Wrapf(err, "Failed to retry run %s due to error hydrating workflow node status", runId)
	}

	if err := execSpec.CanRetry(); err != nil {
		if util.IsUserErrorCodeMatch(err, codes.InvalidArgument) {
			return util.Wrapf(err, "Failed to retry run %s", runId)
		}
		return util.NewInternalServerError(err, "Failed to retry run %s as it does not allow retries", runId)
	}

	newExecSpec, podsToDelete, err := execSpec.GenerateRetryExecution()
	if err != nil {
		return util.Wrapf(err, "Failed to retry run %s", runId)
	}

	if namespace == "" {
		namespace = common.GetPodNamespace()
	}

	// If a previous retry claim has aged out, reconcile against Kubernetes
	// before deciding anything: an expired claim is not necessarily an
	// abandoned one. If the claim's workflow exists (the previous API server
	// crashed after applying the mutation but before persisting), adopt it
	// instead of launching a duplicate; only a definitive absence (NotFound,
	// or a live workflow still carrying an older generation) authorizes the
	// takeover below.
	allowClaimTakeover := false
	if run.State == model.RuntimeStatePending && run.RetryGeneration > 0 {
		claimAge := r.time.Now().Unix() - run.RetryClaimedAtInSec
		if run.RetryClaimedAtInSec == 0 || claimAge > int64(retryClaimGracePeriod()/time.Second) {
			liveWorkflow, readError := r.getWorkflowClient(namespace).Get(ctx, execSpec.ExecutionName(), v1.GetOptions{})
			storedIdentity, identityErr := r.storedWorkflowIdentityForRun(run)
			if identityErr != nil {
				return identityErr
			}
			switch {
			case readError == nil && liveWorkflow != nil &&
				retryWorkflowActivatedForExpiredClaim(run, storedIdentity.uid, liveWorkflow):
				// The previous retry was activated despite the expired claim
				// (including pre-nonce upgrade claims whose live UID+generation
				// still match). Persist its current state and report success.
				glog.Warningf("Run %s has an expired retry claim (generation %d) but its workflow is live; adopting it instead of retrying again", runId, run.RetryGeneration)
				if err := r.persistAdoptedRetryWorkflow(ctx, run, namespace, liveWorkflow); err != nil {
					return err
				}
				return nil
			case readError == nil && liveWorkflow != nil &&
				run.RetryClaimNonce == "" &&
				reportedRetryGeneration(liveWorkflow.ExecutionObjectMeta()) == run.RetryGeneration:
				// Pre-nonce claim with a live matching generation but a
				// different UID: refuse takeover rather than rewriting an
				// in-flight retry from the old terminal snapshot.
				return util.NewUnavailableServerError(
					fmt.Errorf("pre-nonce retry claim generation %d is live under a different workflow UID", run.RetryGeneration),
					"Run %s has an expired pre-nonce retry claim with a live retry workflow - try again later", runId)
			case readError == nil && liveWorkflow != nil &&
				retryWorkflowOwnedPlaceholderForClaim(liveWorkflow, runId, run.RetryGeneration, run.RetryClaimNonce):
				// Owned placeholder without activation: resume activation
				// under the placeholder UID. Do not persist the empty
				// suspended placeholder as a successful Running run.
				// This starts new work, so re-check pipeline source and
				// service-account authorization before activating — an
				// expired claim must not bypass those checks.
				glog.Warningf("Run %s has an expired retry claim (generation %d) with an owned placeholder; resuming activation", runId, run.RetryGeneration)
				allowCompilerPodSpecPatch, authErr := r.allowsCompilerPodSpecPatch(run.PipelineSpec)
				if authErr != nil {
					return util.Wrapf(authErr, "Failed to retry run %s due to error determining its pipeline source", runId)
				}
				if authErr := r.authorizeExecutionServiceAccounts(ctx, newExecSpec, allowCompilerPodSpecPatch, namespace, "retry_run"); authErr != nil {
					return util.Wrapf(authErr, "Failed to retry run %s due to service account authorization error", runId)
				}
				newExecSpec.SetAnnotations(util.AnnotationKeyRetryGeneration, strconv.FormatInt(run.RetryGeneration, 10))
				if run.RetryClaimNonce != "" {
					newExecSpec.SetAnnotations(util.AnnotationKeyRetryClaimNonce, run.RetryClaimNonce)
				}
				activated, resumeErr := r.resumeRetryPlaceholderActivation(ctx, namespace, run, newExecSpec, liveWorkflow)
				if resumeErr != nil {
					return util.NewUnavailableServerError(resumeErr,
						"Run %s has an expired retry claim with an owned placeholder but activation failed - try again later", runId)
				}
				if err := r.persistAdoptedRetryWorkflow(ctx, run, namespace, activated); err != nil {
					return err
				}
				return nil
			case readError != nil && !apierrors.IsNotFound(readError):
				// Transient read: preserve the claim rather than risking a
				// takeover that duplicates live work.
				return util.NewUnavailableServerError(readError,
					"Run %s has an expired retry claim but its workflow state could not be verified - try again later", runId)
			default:
				allowClaimTakeover = true
			}
		}
	}

	allowCompilerPodSpecPatch, err := r.allowsCompilerPodSpecPatch(run.PipelineSpec)
	if err != nil {
		return util.Wrapf(err, "Failed to retry run %s due to error determining its pipeline source", runId)
	}
	if err := r.authorizeExecutionServiceAccounts(ctx, newExecSpec, allowCompilerPodSpecPatch, namespace, "retry_run"); err != nil {
		return util.Wrapf(err, "Failed to retry run %s due to service account authorization error", runId)
	}

	// Atomically claim via database-side CAS to prevent ReportWorkflowResource
	// from overwriting with a stale terminal state. The returned claimGeneration
	// acts as a unique fence token: UpdateRun checks it to reject stale reports,
	// and RollbackRetryClaim checks it to prevent ABA rollback of a later retry.
	// claimNonce authenticates ownership markers that generation alone cannot.
	originalState, originalConditions, originalFinishedAtInSec, claimGeneration, claimNonce, claimError := r.runStore.ClaimRunForRetry(runId, allowClaimTakeover)
	if claimError != nil {
		// Wrap (not re-classify) so NotFound / BadRequest from the claim
		// reach the client as such instead of surfacing as HTTP 500.
		return util.Wrapf(claimError,
			"Failed to retry run %s: could not claim database row before workflow operation", runId)
	}
	// Update the in-memory run to reflect the claimed state.
	run.FinishedAtInSec = 0
	run.State = model.RuntimeStatePending
	run.Conditions = string(model.RuntimeStatePending.ToExecutionPhase())
	run.RetryGeneration = claimGeneration
	run.RetryClaimNonce = claimNonce
	run.RetryClaimedAtInSec = r.time.Now().Unix()
	// Stamp the claim token on the workflow so ReportWorkflowResource can
	// distinguish reports about this retried workflow from stale snapshots
	// of the pre-retry workflow, without comparing timestamps across clocks.
	newExecSpec.SetAnnotations(util.AnnotationKeyRetryGeneration, strconv.FormatInt(claimGeneration, 10))
	newExecSpec.SetAnnotations(util.AnnotationKeyRetryClaimNonce, claimNonce)

	if err = deletePods(ctx, r.k8sCoreClient, podsToDelete, namespace); err != nil {
		// Pod deletion is a local operation that precedes any workflow mutation.
		// Safe to rollback unconditionally — no external state was changed.
		if rollbackError := r.runStore.RollbackRetryClaim(runId, originalState, originalConditions, originalFinishedAtInSec, claimGeneration); rollbackError != nil {
			glog.Errorf("Failed to rollback retry claim for run %s after pod deletion failure: %v", runId, rollbackError)
		}
		return util.NewInternalServerError(err, "Failed to retry run %s due to error cleaning up the failed pods from the previous attempt", runId)
	}

	// Capture the workflow name and prepared retry specification before
	// updateOrCreateRetryWorkflow reassigns newExecSpec (nil on error). The
	// name comes from the stored runtime manifest, which is the object
	// updateOrCreateRetryWorkflow mutates; run.K8SName can diverge from it.
	// Keep preparedRetrySpec for immediate placeholder activation recovery —
	// the nil error result must not be passed to resume.
	retryWorkflowName := newExecSpec.ExecutionName()
	preparedRetrySpec := newExecSpec
	// Reject a foreign same-name Workflow before attempt-local task cleanup.
	// RollbackRetryClaim restores run fields only; artifact links/task rows
	// cleared here would stay lost on a rejected foreign conflict.
	if precheckErr := r.rejectForeignRetryWorkflowBeforeTaskReset(ctx, namespace, run, retryWorkflowName, claimGeneration); precheckErr != nil {
		if rollbackError := r.runStore.RollbackRetryClaim(runId, originalState, originalConditions, originalFinishedAtInSec, claimGeneration); rollbackError != nil {
			glog.Errorf("Failed to rollback retry claim for run %s after foreign workflow precheck: %v", runId, rollbackError)
		} else if completed, completeErr := r.runStore.CompleteCancelingUnappliedRetry(runId, claimGeneration); completeErr != nil {
			glog.Errorf("Failed to complete CANCELING after foreign workflow precheck for run %s: %v", runId, completeErr)
		} else if completed {
			glog.Warningf("Completed CANCELING for run %s generation %d after foreign workflow precheck rejected an unapplied retry", runId, claimGeneration)
		}
		return precheckErr
	}
	// Reset attempt-local task state before resuming Argo so a failed DB reset
	// cannot leave a live workflow against stale task/link rows. Reset is
	// idempotent if the subsequent workflow write fails.
	if err := r.resetRetriedTaskState(run); err != nil {
		return util.NewInternalServerError(err, "Failed to retry run %s due to error resetting task attempt state", runId)
	}
	newExecSpec, err = r.updateOrCreateRetryWorkflow(ctx, namespace, run, preparedRetrySpec)
	if err != nil {
		// Workflow reconciliation failed. Kubernetes timeouts and 5xx responses
		// are ambiguous: the API server may have applied the running workflow
		// even after the client exhausted retries. Re-read the live workflow
		// to determine whether the mutation was applied.
		workflowClient := r.getWorkflowClient(namespace)
		liveWorkflow, readError := workflowClient.Get(ctx, retryWorkflowName, v1.GetOptions{})
		storedUID := types.UID("")
		if storedIdentity, identityErr := r.storedWorkflowIdentityForRun(run); identityErr == nil {
			storedUID = storedIdentity.uid
		}
		switch {
		case readError == nil && liveWorkflow != nil &&
			retryWorkflowActivatedForClaim(liveWorkflow.ExecutionObjectMeta(), claimGeneration, claimNonce):
			// The activating mutation was applied despite the error: the live
			// workflow carries this claim's generation. It may even be
			// terminal already if the retry finished quickly. Adopt it and
			// complete the retry instead of rolling back — a rollback here
			// would restore a GC-eligible FinishedAtInSec under a live
			// retried workflow and permit a duplicate retry.
			glog.Warningf("Retry workflow for run %s returned error but the live workflow carries claim generation %d; adopting it. Original error: %v",
				runId, claimGeneration, err)
			newExecSpec = liveWorkflow
		case readError == nil && liveWorkflow != nil &&
			retryWorkflowOwnedPlaceholderForClaim(liveWorkflow, runId, claimGeneration, claimNonce):
			// Create succeeded but activation did not. Ownership of the
			// suspended placeholder is not proof of a successful retry —
			// resume activation instead of persisting the empty placeholder.
			glog.Warningf("Retry workflow for run %s returned error with an owned placeholder for claim generation %d; resuming activation. Original error: %v",
				runId, claimGeneration, err)
			activated, resumeErr := r.resumeRetryPlaceholderActivation(ctx, namespace, run, preparedRetrySpec, liveWorkflow)
			if resumeErr != nil {
				glog.Warningf("Retry workflow for run %s owned-placeholder activation failed; preserving claimed row. Resume error: %v; original error: %v",
					runId, resumeErr, err)
				return util.NewUnavailableServerError(resumeErr,
					"Retry workflow for run %s created a placeholder but activation failed; claim preserved for reconciliation", runId)
			}
			newExecSpec = activated
		case readError == nil && liveWorkflow != nil && !liveWorkflow.ExecutionStatus().IsInFinalState() &&
			storedUID != "" && liveWorkflow.ExecutionObjectMeta().UID == storedUID:
			// Same stored object is still live without a matching claim
			// annotation yet — mutation may have applied. Preserve the
			// claimed row for reconciliation rather than rolling back.
			glog.Warningf("Retry workflow for run %s returned error but workflow is live (not terminal). "+
				"Preserving claimed row for reconciliation. Original error: %v", runId, err)
			return util.NewUnavailableServerError(err,
				"Retry workflow for run %s returned error but workflow is live; claim preserved for reconciliation", runId)
		case readError != nil && !apierrors.IsNotFound(readError):
			// Ambiguous: GET itself failed with a transient error. The
			// workflow may be running despite the read failure. Preserve
			// the claimed row for reconciliation rather than risking
			// rollback to a GC-eligible timestamp.
			glog.Warningf("Retry workflow for run %s failed and live workflow read also failed; "+
				"preserving claimed row for reconciliation. Workflow error: %v, read error: %v", runId, err, readError)
			return util.NewUnavailableServerError(err,
				"Retry workflow for run %s failed with ambiguous state; claim preserved for reconciliation", runId)
		case isAmbiguousWorkflowMutationError(err) && (apierrors.IsNotFound(readError) ||
			(readError == nil && liveWorkflow != nil &&
				!retryWorkflowActivatedForClaim(liveWorkflow.ExecutionObjectMeta(), claimGeneration, claimNonce) &&
				!retryWorkflowOwnedPlaceholderForClaim(liveWorkflow, runId, claimGeneration, claimNonce))):
			// Mutation timed out / was otherwise ambiguous. A single follow-up
			// read that misses our claim markers is not proof the write never
			// applied — preserve the claim for reconciliation.
			glog.Warningf("Retry workflow for run %s failed with an ambiguous mutation error; "+
				"preserving claimed row after one inconclusive read. Workflow error: %v, read error: %v", runId, err, readError)
			return util.NewUnavailableServerError(err,
				"Retry workflow for run %s failed with ambiguous state; claim preserved for reconciliation", runId)
		default:
			// Workflow definitively absent (NotFound), terminal without this
			// claim's generation, or a foreign same-name object (including a
			// suspended Workflow that lacks our placeholder claim) — mutation
			// was provably not applied. Safe to rollback.
			if rollbackError := r.runStore.RollbackRetryClaim(runId, originalState, originalConditions, originalFinishedAtInSec, claimGeneration); rollbackError != nil {
				glog.Errorf("Failed to rollback retry claim for run %s after workflow reconciliation failure: %v", runId, rollbackError)
			} else if completed, completeErr := r.runStore.CompleteCancelingUnappliedRetry(runId, claimGeneration); completeErr != nil {
				glog.Errorf("Failed to complete CANCELING after unapplied retry for run %s: %v", runId, completeErr)
			} else if completed {
				glog.Warningf("Completed CANCELING for run %s generation %d after definitively unapplied retry", runId, claimGeneration)
			}
			return err
		}
	}
	// Notify plugins of retry
	if run.PluginsOutputString != nil && *run.PluginsOutputString != "" {
		if pr, prErr := apiserverPlugins.ModelToPersistedRun(run, namespace); prErr == nil {
			r.pluginDispatcher.OnRunRetry(ctx, pr)
		}
	}

	// Hydrate terminal retries before persisting so the durable snapshot does
	// not retain a short-lived OffloadNodeStatusVersion pointer.
	if newExecSpec.ExecutionStatus().IsInFinalState() {
		if hydrateErr := newExecSpec.Hydrate(ctx); hydrateErr != nil {
			return util.Wrapf(hydrateErr,
				"Failed to hydrate retry workflow node status before persisting run %s", runId)
		}
	}
	condition := string(newExecSpec.ExecutionStatus().Condition())
	run.Conditions = condition
	// 0 for a freshly resubmitted (running) workflow; the real finish time
	// when the reconciliation path adopted an already-terminal retry.
	run.FinishedAtInSec = newExecSpec.ExecutionStatus().FinishedAt()
	run.WorkflowRuntimeManifest = model.LargeText(newExecSpec.ToStringForStore())
	run.K8SName = newExecSpec.ExecutionName()
	run.State = model.RuntimeState(condition).ToV2()
	// OnRunRetry persists plugin output independently; leave PluginsOutput unchanged here.
	run.PluginsOutputString = nil
	updated, err := r.runStore.UpdateRunIfClaimStillPending(run)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to retry run %s due to error updating entry", runId)
	}
	if !updated {
		// Only treat a lost CAS as success when the stored row already tracks
		// this replacement Workflow. A stale terminal report for the old
		// Workflow (for example after claim expiry) must not look like success
		// while the replacement UID is never recorded.
		if compatible, checkErr := r.retryPersistTracksReplacement(runId, claimGeneration, newExecSpec); checkErr != nil {
			return util.NewInternalServerError(checkErr,
				"Failed to verify retry persist for run %s after CAS miss", runId)
		} else if compatible {
			glog.Warningf("Retry persist for run %s generation %d lost the CAS race to a concurrent report that already tracks the replacement; leaving stored row unchanged",
				runId, claimGeneration)
			r.storedWorkflowIdentities.delete(runId)
			return nil
		}
		return util.NewUnavailableServerError(
			fmt.Errorf("retry workflow applied but run row does not track replacement UID"),
			"Retry workflow for run %s was applied but the run row does not track it yet - try again later", runId)
	}
	r.storedWorkflowIdentities.delete(runId)
	return nil
}

func (r *ResourceManager) updateOrCreateRetryWorkflow(ctx context.Context, namespace string, run *model.Run, newExecSpec util.ExecutionSpec) (util.ExecutionSpec, error) {
	runID := run.UUID
	claimGeneration := reportedRetryGeneration(newExecSpec.ExecutionObjectMeta())
	if claimGeneration == 0 {
		claimGeneration = run.RetryGeneration
	}
	workflowClient := r.getWorkflowClient(namespace)
	var retriedWorkflow util.ExecutionSpec
	var lastWorkflowError error
	lastWorkflowAction := "reconciling workflow"

	err := retry.OnError(retry.DefaultRetry, isRetryableWorkflowReconcileError, func() error {
		lastWorkflowAction = "getting workflow"
		latestWorkflow, err := workflowClient.Get(ctx, newExecSpec.ExecutionName(), v1.GetOptions{})
		if err == nil {
			storedIdentity, identityErr := r.storedWorkflowIdentityForRun(run)
			if identityErr != nil {
				lastWorkflowError = identityErr
				return identityErr
			}
			repairedIdentity, repairErr := r.repairLegacyStoredWorkflowIdentityBeforeRetryReconcile(
				ctx, run, latestWorkflow, storedIdentity)
			if repairErr != nil {
				lastWorkflowError = repairErr
				return repairErr
			}
			storedIdentity = repairedIdentity
			if retryReconcileForeignWorkflowNameConflict(runID, storedIdentity.uid, claimGeneration, run.RetryClaimNonce, latestWorkflow) {
				conflictErr := util.NewInvalidInputError(
					"Failed to retry run %s because workflow %s does not belong to this run",
					runID, newExecSpec.ExecutionName())
				lastWorkflowError = conflictErr
				glog.Warningf(
					"Refusing to reconcile retry workflow for run %s: live workflow %q has UID %q which does not match stored UID %q or retry generation %d",
					runID, newExecSpec.ExecutionName(), latestWorkflow.ExecutionObjectMeta().UID, storedIdentity.uid, claimGeneration)
				return conflictErr
			}
			if liveWorkflowOwnedForRetryReconcile(runID, storedIdentity.uid, claimGeneration, run.RetryClaimNonce, latestWorkflow) {
				if retryWorkflowActivatedForClaim(latestWorkflow.ExecutionObjectMeta(), claimGeneration, run.RetryClaimNonce) {
					// Activation already committed (for example Update timed out
					// after applying). Do not send a full replacement that could
					// wipe progress already present on the live object.
					retriedWorkflow = latestWorkflow
					return nil
				}
				lastWorkflowAction = "rehydrating workflow node status for update"
				if err := newExecSpec.Hydrate(ctx); err != nil {
					lastWorkflowError = err
					return err
				}
				newExecSpec.SetVersion(latestWorkflow.Version())
				adoptExecutionIdentity(newExecSpec, latestWorkflow)
				claimCanceled, cancelLookupErr := retryClaimWasCanceled(r, runID, run)
				if cancelLookupErr != nil {
					lastWorkflowError = cancelLookupErr
					return cancelLookupErr
				}
				preserveLiveTerminationPatch(newExecSpec, latestWorkflow, claimCanceled)
				lastWorkflowAction = "dehydrating workflow node status"
				if err := newExecSpec.Dehydrate(ctx); err != nil {
					lastWorkflowError = err
					return err
				}
				lastWorkflowAction = "updating workflow"
				updatedWorkflow, err := workflowClient.Update(ctx, newExecSpec, v1.UpdateOptions{})
				if err == nil {
					retriedWorkflow = updatedWorkflow
					return nil
				}
				lastWorkflowError = err
				if !apierrors.IsNotFound(err) {
					return err
				}
			} else {
				err = apierrors.NewNotFound(
					schema.GroupResource{Group: "argoproj.io", Resource: "workflows"},
					newExecSpec.ExecutionName())
				lastWorkflowError = err
			}
		} else {
			lastWorkflowError = err
			if !apierrors.IsNotFound(err) && !isTransientWorkflowReconcileError(err) {
				return err
			}
		}

		// A previous update attempt may have dehydrated newExecSpec before the
		// Workflow disappeared. Restore those nodes while the old UID still
		// identifies the offload row, then create a status-free placeholder and
		// dehydrate the retry under the UID assigned to the replacement.
		lastWorkflowAction = "rehydrating workflow node status for create"
		if err := newExecSpec.Hydrate(ctx); err != nil {
			lastWorkflowError = err
			return err
		}
		createSpec := newExecSpec.NewRetryPlaceholder()
		lastWorkflowAction = "creating workflow"
		newCreatedWorkflow, createError := workflowClient.Create(ctx, createSpec, v1.CreateOptions{})
		if createError != nil {
			lastWorkflowError = createError
			return createError
		}
		adoptExecutionIdentity(newExecSpec, newCreatedWorkflow)
		lastWorkflowAction = "dehydrating workflow node status"
		if err := newExecSpec.Dehydrate(ctx); err != nil {
			lastWorkflowError = err
			return err
		}
		newExecSpec.SetVersion(newCreatedWorkflow.Version())
		lastWorkflowAction = "updating workflow"
		updatedWorkflow, updateError := workflowClient.Update(ctx, newExecSpec, v1.UpdateOptions{})
		if updateError != nil {
			lastWorkflowError = updateError
			return updateError
		}
		retriedWorkflow = updatedWorkflow
		return nil
	})
	if err == nil {
		return retriedWorkflow, nil
	}

	lastWorkflowErrorMessage := "none"
	if lastWorkflowError != nil {
		lastWorkflowErrorMessage = lastWorkflowError.Error()
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		return nil, util.NewUnavailableServerError(err, "Failed to retry run %s due to error reconciling workflow after retries - try again later. Last workflow error: %s", runID, lastWorkflowErrorMessage)
	}
	if isTransientWorkflowReconcileError(err) {
		return nil, util.NewUnavailableServerError(err, "Failed to retry run %s due to error %s - try again later. Last workflow error: %s", runID, lastWorkflowAction, lastWorkflowErrorMessage)
	}
	return nil, util.NewInternalServerError(err, "Failed to retry run %s due to error %s. Last workflow error: %s", runID, lastWorkflowAction, lastWorkflowErrorMessage)
}

func adoptExecutionIdentity(dst, src util.ExecutionSpec) {
	if dst == nil || src == nil {
		return
	}
	dstMeta := dst.ExecutionObjectMeta()
	srcMeta := src.ExecutionObjectMeta()
	if dstMeta == nil || srcMeta == nil {
		return
	}
	dstMeta.UID = srcMeta.UID
	dstMeta.ResourceVersion = srcMeta.ResourceVersion
	dstMeta.CreationTimestamp = srcMeta.CreationTimestamp
}

// preserveLiveTerminationPatch applies ActiveDeadlineSeconds=0 onto the
// activating retry spec when a cancel was accepted during the current claim, or
// when the live object already carries that termination for this claim
// (owned placeholder / activated retry).
// GenerateRetryExecution clears the previous attempt's ordinary deadline on
// purpose; a prior attempt that was itself terminated must not force a new
// uncanceled retry into an immediate terminating state.
func preserveLiveTerminationPatch(dst, live util.ExecutionSpec, claimCanceled bool) {
	dstWF, dstOK := dst.(*util.Workflow)
	if !dstOK || dstWF == nil {
		return
	}
	if claimCanceled {
		// TerminateRun may have patched the previous-attempt object (or only
		// the DB row) before activation annotations exist. Enforce cancel on
		// the activating Update for this claim.
		zero := int64(0)
		dstWF.Spec.ActiveDeadlineSeconds = &zero
		return
	}
	liveWF, liveOK := live.(*util.Workflow)
	if !liveOK || liveWF == nil {
		return
	}
	if liveWF.Spec.ActiveDeadlineSeconds == nil || *liveWF.Spec.ActiveDeadlineSeconds != 0 {
		return
	}
	dstMeta := dst.ExecutionObjectMeta()
	liveMeta := live.ExecutionObjectMeta()
	if dstMeta == nil || liveMeta == nil {
		return
	}
	gen := reportedRetryGeneration(dstMeta)
	nonce := liveMeta.Annotations[util.AnnotationKeyRetryClaimNonce]
	if nonce == "" {
		nonce = dstMeta.Annotations[util.AnnotationKeyRetryClaimNonce]
	}
	runID := dstMeta.Labels[util.LabelKeyWorkflowRunId]
	if !retryWorkflowActivatedForClaim(liveMeta, gen, nonce) &&
		!retryWorkflowOwnedPlaceholderForClaim(live, runID, gen, nonce) {
		return
	}
	zero := int64(0)
	dstWF.Spec.ActiveDeadlineSeconds = &zero
}

// retryClaimWasCanceled reports whether TerminateRun moved this claim to
// CANCELING while RetryRun is still activating the Workflow. A transient
// lookup failure must not be treated as "uncanceled" — callers should stop
// activation so a committed CANCELING cannot lose its ADS=0 patch.
func retryClaimWasCanceled(r *ResourceManager, runID string, run *model.Run) (bool, error) {
	if run != nil && run.State == model.RuntimeStateCancelling {
		return true, nil
	}
	if r == nil || r.runStore == nil || runID == "" {
		return false, nil
	}
	latest, err := r.runStore.GetRun(runID, false)
	if err != nil {
		return false, util.Wrapf(err,
			"Failed to verify whether run %s was canceled during retry activation", runID)
	}
	if latest == nil {
		return false, nil
	}
	return latest.State == model.RuntimeStateCancelling, nil
}

// rejectForeignRetryWorkflowBeforeTaskReset fails closed when a foreign
// same-name Workflow already occupies the retry target, before task/artifact
// cleanup runs.
func (r *ResourceManager) rejectForeignRetryWorkflowBeforeTaskReset(
	ctx context.Context,
	namespace string,
	run *model.Run,
	workflowName string,
	claimGeneration int64,
) error {
	if run == nil || workflowName == "" {
		return nil
	}
	latestWorkflow, err := r.getWorkflowClient(namespace).Get(ctx, workflowName, v1.GetOptions{})
	if err != nil {
		// NotFound and transient Get errors are handled by
		// updateOrCreateRetryWorkflow (create path / retries). This precheck
		// only rejects a successfully observed foreign same-name Workflow.
		return nil
	}
	storedIdentity, identityErr := r.storedWorkflowIdentityForRun(run)
	if identityErr != nil {
		return identityErr
	}
	repairedIdentity, repairErr := r.repairLegacyStoredWorkflowIdentityBeforeRetryReconcile(
		ctx, run, latestWorkflow, storedIdentity)
	if repairErr != nil {
		return repairErr
	}
	storedIdentity = repairedIdentity
	if liveWorkflowOwnedForRetryReconcile(run.UUID, storedIdentity.uid, claimGeneration, run.RetryClaimNonce, latestWorkflow) {
		return nil
	}
	glog.Warningf(
		"Refusing to reset task state for run %s: live workflow %q has UID %q which does not match stored UID %q or retry generation %d",
		run.UUID, workflowName, latestWorkflow.ExecutionObjectMeta().UID, storedIdentity.uid, claimGeneration)
	return util.NewInvalidInputError(
		"Failed to retry run %s because workflow %s does not belong to this run",
		run.UUID, workflowName)
}

// retryPersistTracksReplacement reports whether the stored run already records
// the replacement Workflow identity for this claim generation.
func (r *ResourceManager) retryPersistTracksReplacement(
	runID string,
	claimGeneration int64,
	replacement util.ExecutionSpec,
) (bool, error) {
	if replacement == nil {
		return false, nil
	}
	stored, err := r.GetRun(runID)
	if err != nil {
		return false, err
	}
	if stored.RetryGeneration != claimGeneration {
		return false, nil
	}
	replacementMeta := replacement.ExecutionObjectMeta()
	if replacementMeta == nil || replacementMeta.UID == "" {
		return false, nil
	}
	storedIdentity, identityErr := r.storedWorkflowIdentityForRun(stored)
	if identityErr != nil {
		return false, identityErr
	}
	if storedIdentity.uid != replacementMeta.UID {
		return false, nil
	}
	// UID alone is insufficient for in-place retries that keep the old
	// Workflow object: the durable manifest must also identify this claim's
	// activated attempt (generation, and nonce when present on the replacement).
	storedManifest := string(stored.WorkflowRuntimeManifest)
	if storedManifest == "" {
		storedManifest = string(stored.PipelineRuntimeManifest)
	}
	if storedManifest == "" {
		return false, nil
	}
	storedSpec, parseErr := util.NewExecutionSpecJSON(util.CurrentExecutionType(), []byte(storedManifest))
	if parseErr != nil {
		return false, parseErr
	}
	storedMeta := storedSpec.ExecutionObjectMeta()
	nonce := replacementMeta.Annotations[util.AnnotationKeyRetryClaimNonce]
	if nonce == "" {
		nonce = stored.RetryClaimNonce
	}
	return retryWorkflowActivatedForClaim(storedMeta, claimGeneration, nonce), nil
}

// copyStoredWorkflowIdentityFields copies only Kubernetes identity metadata
// from src onto dst, leaving dst's specification, phase, and nodes intact.
// Used when repairing a legacy stored runtime manifest that lacked a UID.
func copyStoredWorkflowIdentityFields(dst, src util.ExecutionSpec) error {
	if dst == nil || src == nil {
		return fmt.Errorf("missing workflow identity copy inputs")
	}
	dstMeta := dst.ExecutionObjectMeta()
	srcMeta := src.ExecutionObjectMeta()
	if dstMeta == nil || srcMeta == nil {
		return fmt.Errorf("missing workflow object metadata")
	}
	dstMeta.UID = srcMeta.UID
	dstMeta.Name = srcMeta.Name
	dstMeta.Namespace = srcMeta.Namespace
	dstMeta.CreationTimestamp = srcMeta.CreationTimestamp
	return nil
}

func isRetryableWorkflowReconcileError(err error) bool {
	return apierrors.IsConflict(err) ||
		apierrors.IsAlreadyExists(err) ||
		isTransientWorkflowReconcileError(err)
}

func isTransientWorkflowReconcileError(err error) bool {
	if err == nil {
		return false
	}
	if netError, ok := err.(net.Error); ok && netError.Timeout() {
		return true
	}
	return apierrors.IsServerTimeout(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsInternalError(err) ||
		apierrors.IsUnexpectedServerError(err)
}

func (r *ResourceManager) resetRetriedTaskState(run *model.Run) error {
	if run == nil || len(run.Tasks) == 0 {
		return nil
	}

	taskIDsToReset := make([]string, 0, len(run.Tasks))
	for _, task := range run.Tasks {
		if task == nil || task.UUID == "" || shouldPreserveTaskAcrossRetry(task) {
			continue
		}
		taskIDsToReset = append(taskIDsToReset, task.UUID)
	}
	if len(taskIDsToReset) == 0 {
		return nil
	}

	// Logical task identity stays stable within a run so duplicate CreateTask
	// delivery still resolves to the existing row. Clear only the previous
	// attempt's transient task state before Argo resumes so those rows can
	// safely represent the new attempt.
	if err := r.artifactTaskStore.DeleteOutputArtifactTasksByTaskIDs(taskIDsToReset); err != nil {
		return err
	}
	// Input links are also attempt-local: leaving them in place causes
	// CreateArtifactTasks UniqueLink conflicts when the retried driver recreates
	// the same (artifact, task, key, type) input rows.
	if err := r.artifactTaskStore.DeleteInputArtifactTasksByTaskIDs(taskIDsToReset); err != nil {
		return err
	}

	// Output parameters and output artifact links are attempt-local. Resetting
	// them here prevents a retried task from exposing stale failed-attempt
	// outputs while leaving successful sibling results intact.
	return r.taskStore.ResetTasksForRetry(taskIDsToReset)
}

func shouldPreserveTaskAcrossRetry(task *model.Task) bool {
	switch task.State {
	case model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		model.TaskStatus(apiv2.PipelineTask_CACHED),
		model.TaskStatus(apiv2.PipelineTask_SKIPPED):
		return true
	default:
		return false
	}
}

// Fetches execution logs and writes to the destination.
// 1. Attempts to read logs directly from pod.
// 2. Attempts the archive only if the pod failed before writing any logs.
func (r *ResourceManager) ReadLog(ctx context.Context, runId string, nodeId string, follow bool, dst io.Writer) error {
	run, err := r.GetRun(runId)
	if err != nil {
		return util.NewBadRequestError(err, "Failed to read logs for run %v due to run fetching error", runId)
	}
	if run.ImportedFrom != "" {
		if r.logArchive == nil {
			return util.NewFailedPreconditionError(errors.New("log archive is not configured"),
				"Run %s is imported history. Configure access to its archived logs to read them", runId)
		}
		return r.readRunLogFromArchive(ctx, string(run.WorkflowRuntimeManifest), nodeId, dst)
	}
	namespace, err := r.getNamespaceFromRunId(runId)
	if err != nil {
		return util.NewBadRequestError(err, "Failed to read logs for run %v due to namespace fetching error", runId)
	}
	writer := &logWriteTracker{Writer: dst}
	err = r.readRunLogFromPod(ctx, runId, namespace, nodeId, follow, writer)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && !writer.written && r.logArchive != nil {
		err = r.readRunLogFromArchive(ctx, string(run.WorkflowRuntimeManifest), nodeId, dst)
		if err != nil {
			return util.NewBadRequestError(err, "Failed to read logs for run %v", runId)
		}
	}
	if err != nil {
		return util.NewBadRequestError(err, "Failed to read logs for run %v", runId)
	}
	return nil
}

// Track actual writes, including partial writes returned with an error, so an
// interrupted stream cannot restart from the archive and duplicate its prefix.
type logWriteTracker struct {
	io.Writer
	written bool
}

func (w *logWriteTracker) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	w.written = w.written || n > 0
	return n, err
}

// Fetches execution logs from a pod.
func (r *ResourceManager) readRunLogFromPod(ctx context.Context, runID string, namespace string, nodeID string, follow bool, dst io.Writer) error {
	// The caller controls nodeID, so confirm the pod was created by this run
	// before streaming, otherwise the run only selects a namespace and any pod
	// in it could be read with the API server's credentials.
	pod, err := r.k8sCoreClient.PodClient(namespace).Get(ctx, nodeID, v1.GetOptions{})
	if err != nil {
		if ctx.Err() == nil && !apierrors.IsNotFound(err) {
			glog.Errorf("Failed to get pod %v: %v", nodeID, err)
		}
		return util.NewInternalServerError(err, "Failed to read logs from pod %v due to error fetching the pod", nodeID)
	}
	if pod == nil || pod.Labels[util.LabelKeyWorkflowRunId] != runID {
		return util.NewInvalidInputError("Pod %v does not belong to run %v", nodeID, runID)
	}

	logOptions := corev1.PodLogOptions{
		Container:  "main",
		Timestamps: false,
		Follow:     follow,
	}

	req := r.k8sCoreClient.PodClient(namespace).GetLogs(nodeID, &logOptions)
	podLogs, err := req.Stream(ctx)
	if err != nil {
		if ctx.Err() == nil && !apierrors.IsNotFound(err) {
			glog.Errorf("Failed to read logs from pod %v: %v", nodeID, err)
		}
		return util.NewInternalServerError(err, "Failed to read logs from pod %v due to error opening log stream", nodeID)
	}
	defer podLogs.Close()

	_, err = io.Copy(dst, podLogs)
	if err != nil && !errors.Is(err, io.EOF) {
		return util.NewInternalServerError(err, "Failed to read logs from pod %v due to error in streaming the log", nodeID)
	}
	return nil
}

// Fetches execution logs from a archived pod logs.
func (r *ResourceManager) readRunLogFromArchive(ctx context.Context, workflowManifest string, nodeID string, dst io.Writer) error {
	if workflowManifest == "" {
		return util.NewInternalServerError(util.NewInvalidInputError("Runtime workflow manifest cannot empty"), "Failed to read logs from archive %v due to empty runtime workflow manifest", nodeID)
	}

	execSpec, err := util.NewExecutionSpecJSON(util.CurrentExecutionType(), []byte(workflowManifest))
	if err != nil {
		return util.NewInternalServerError(err, "Failed to read logs from archive %v due error reading execution spec", nodeID)
	}

	logPath, err := r.logArchive.GetLogObjectKey(execSpec, nodeID)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to read logs from archive %v", nodeID)
	}

	logReader, err := r.objectStore.GetFileReader(ctx, logPath)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to read logs from archive %v due to error fetching the log file", nodeID)
	}
	defer logReader.Close()

	err = r.logArchive.CopyLogFromArchiveReader(logReader, dst, archive.ExtractLogOptions{LogFormat: archive.LogFormatText, Timestamps: false})
	if err != nil {
		return util.NewInternalServerError(err, "Failed to read logs from archive %v due to error copying the log file", nodeID)
	}
	return nil
}

// Fetches a recurring run with given id.
func (r *ResourceManager) GetJob(id string) (*model.Job, error) {
	return r.jobStore.GetJob(id)
}

// Fetches or creates a new pipeline version based on internal PipelineSpec representation.
// Returns a pipeline version if any of the following is present in pipeline spec:
// 1. Pipeline version with the given pipeline version id
// 2. The default pipeline version for the given pipeline id
// 3. Repeats 1 and 2 for pipeline version id and pipeline id parsed from the pipeline name
func (r *ResourceManager) fetchPipelineVersionFromPipelineSpec(pipelineSpec model.PipelineSpec) (*model.PipelineVersion, error) {
	// Fetch or create a pipeline version
	if pipelineSpec.PipelineVersionId != "" {
		pipelineVersion, err := r.GetPipelineVersion(pipelineSpec.PipelineVersionId)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to fetch a pipeline version and its manifest from pipeline version %v", pipelineSpec.PipelineVersionId)
		}
		// Historical version-only jobs may omit the pipeline ID. Reject an
		// explicitly conflicting pipeline ID.
		if pipelineVersion.PipelineId != "" && pipelineSpec.PipelineId != "" && pipelineVersion.PipelineId != pipelineSpec.PipelineId {
			return nil, util.NewInvalidInputError("Pipeline version %v belongs to pipeline %v (not %v)", pipelineSpec.PipelineVersionId, pipelineVersion.PipelineId, pipelineSpec.PipelineId)
		}
		return pipelineVersion, nil
	} else if pipelineSpec.PipelineId != "" {
		pipelineVersion, err := r.GetDefaultPipelineVersion(pipelineSpec.PipelineId)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to fetch a pipeline version and its manifest from pipeline %v", pipelineSpec.PipelineId)
		}
		return pipelineVersion, nil
	} else if pipelineSpec.PipelineName != "" {
		resourceNames := common.ParseResourceIdsFromFullName(pipelineSpec.PipelineName)
		if resourceNames[common.PipelineVersionIDResourceNameKey] == "" && resourceNames[common.PipelineIDResourceNameKey] == "" {
			return nil, util.Wrapf(util.NewInvalidInputError("Pipeline spec source is missing"), "Failed to fetch a pipeline version and its manifest due to an empty pipeline spec source: %v", pipelineSpec.PipelineName)
		}
		if resourceNames[common.PipelineVersionIDResourceNameKey] != "" {
			pipelineVersion, err := r.GetPipelineVersion(resourceNames[common.PipelineVersionIDResourceNameKey])
			if err != nil {
				return nil, util.Wrapf(err, "Failed to fetch a pipeline version and its manifest from pipeline %v. Check if pipeline version %v exists", pipelineSpec.PipelineName, resourceNames[common.PipelineVersionIDResourceNameKey])
			}
			return pipelineVersion, nil
		} else {
			pipelineVersion, err := r.GetDefaultPipelineVersion(resourceNames[common.PipelineIDResourceNameKey])
			if err != nil {
				return nil, util.Wrapf(err, "Failed to fetch a pipeline version and its manifest from pipeline %v. Check if pipeline %v exists", pipelineSpec.PipelineName, resourceNames[common.PipelineIDResourceNameKey])
			}
			return pipelineVersion, nil
		}
	}
	return nil, nil
}

// Creates a recurring run.
// Manifest's namespace gets overwritten with the job.Namespace if the later is non-empty.
// Otherwise, job.Namespace gets overwritten by the manifest.
func (r *ResourceManager) CreateJob(ctx context.Context, job *model.Job) (*model.Job, error) {
	scheduledWorkflow, err := r.prepareJobWorkflow(ctx, job)
	if err != nil {
		return nil, err
	}
	k8sNamespace := job.Namespace
	newScheduledWorkflow, err := r.getScheduledWorkflowClient(k8sNamespace).Create(ctx, scheduledWorkflow)
	if err != nil {
		if err, ok := err.(net.Error); ok && err.Timeout() {
			return nil, util.NewUnavailableServerError(err, "Failed to create a recurring run during scheduling a workflow - try again later")
		}
		return nil, util.Wrap(err, "Failed to create a recurring run during scheduling a workflow")
	}
	// Complete modelJob with info coming back from ScheduledWorkflow client.
	swf := util.NewScheduledWorkflow(newScheduledWorkflow)
	job.UUID = string(swf.UID)
	job.K8SName = swf.Name
	job.Conditions = model.StatusState(swf.ConditionSummary()).ToString()

	return r.jobStore.CreateJob(job)
}

// prepareJobWorkflow validates a schedule without creating Kubernetes or SQL resources.
func (r *ResourceManager) prepareJobWorkflow(ctx context.Context, job *model.Job) (*scheduledworkflow.ScheduledWorkflow, error) {
	// Create a new ScheduledWorkflow at the ScheduledWorkflow client.
	k8sNamespace := job.Namespace
	if k8sNamespace == "" {
		k8sNamespace = common.GetPodNamespace()
	}
	if k8sNamespace == "" {
		return nil, util.NewInternalServerError(util.NewInvalidInputError("Namespace cannot be empty when creating an Argo scheduled workflow. Check if you have specified POD_NAMESPACE or try adding the parent namespace to the request"), "Failed to create a recurring run due to empty namespace")
	}

	job.Namespace = k8sNamespace

	var scheduledWorkflow *scheduledworkflow.ScheduledWorkflow
	var renderedScheduledWorkflow *scheduledworkflow.ScheduledWorkflow
	var tmpl template.Template
	var templateType template.TemplateType

	// If the pipeline version or pipeline spec is provided, this means the user wants to pin to a specific pipeline.
	// Otherwise, always let the ScheduledWorkflow controller pick the latest.
	if job.PipelineVersionId != "" || job.PipelineSpecManifest != "" || job.WorkflowSpecManifest != "" {
		var err error
		// Create a template based on the manifest of an existing pipeline version or used-provided manifest.
		// Update the job.PipelineSpec if an existing pipeline version is used.
		tmpl, _, err = r.fetchTemplateFromPipelineSpec(ctx, &job.PipelineSpec)
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to create a recurring run with an invalid pipeline spec manifest")
		}
		templateType = tmpl.GetTemplateType()

		scheduledWorkflow, err = tmpl.ScheduledWorkflow(job)
		if err != nil {
			return nil, util.Wrap(err, "Failed to validate the recurring run workflow")
		}
		renderedScheduledWorkflow = scheduledWorkflow
		job.ServiceAccount, err = scheduledServiceAccount(scheduledWorkflow, job.ServiceAccount)
		if err != nil {
			return nil, err
		}
		// Multi-user authorization and plugins execute per run through the API.
		// Retain the rendered workflow only for validation, not controller execution.
		if common.IsMultiUserMode() || r.pluginDispatcher.PluginsRegistered() {
			scheduledWorkflow, err = template.NewGenericScheduledWorkflow(job)
			if err != nil {
				return nil, util.Wrap(err, "Failed to create a recurring run")
			}
		}

	} else if job.PipelineId == "" {
		return nil, errors.New("Cannot create a job with an empty pipeline ID")
	} else {
		// Validate the input parameters on the latest pipeline version. The latest pipeline version is not stored
		// in the ScheduledWorkflow. It's just to help the user with up front validation at recurring run creation
		// time.
		manifest, err := r.getPipelineLatestTemplate(ctx, job.PipelineId)
		if err != nil {
			return nil, util.Wrap(err, "Failed to validate the input parameters on the latest pipeline version")
		}

		templateOptions := template.TemplateOptions{
			CacheDisabled:          r.options.CacheDisabled,
			DefaultWorkspace:       r.options.DefaultWorkspace,
			MLPipelineTLSEnabled:   r.options.MLPipelineTLSEnabled,
			DefaultRunAsUser:       r.options.DefaultRunAsUser,
			DefaultRunAsGroup:      r.options.DefaultRunAsGroup,
			DefaultRunAsNonRoot:    r.options.DefaultRunAsNonRoot,
			DefaultHostUsers:       r.options.DefaultHostUsers,
			DefaultPVCStorageClass: r.options.DefaultPVCStorageClass,
		}
		latestTemplate, err := template.New(manifest, templateOptions)
		if err != nil {
			return nil, util.Wrap(err, "Failed to fetch a template with an invalid pipeline spec manifest")
		}
		templateType = latestTemplate.GetTemplateType()

		renderedScheduledWorkflow, err = latestTemplate.ScheduledWorkflow(job)
		if err != nil {
			return nil, util.Wrap(err, "Failed to validate the input parameters on the latest pipeline version")
		}
		if v2Tmpl, ok := latestTemplate.(*template.V2Spec); ok {
			if err = v2Tmpl.ValidateJobInputs(job); err != nil {
				return nil, util.Wrap(err, "Failed to validate the input parameters on the latest pipeline version")
			}
		}

		scheduledWorkflow, err = template.NewGenericScheduledWorkflow(job)
		if err != nil {
			return nil, util.Wrap(err, "Failed to create a recurring run during scheduled workflow creation")
		}

		parameters, err := template.StringMapToCRDParameters(string(job.RuntimeConfig.Parameters))
		if err != nil {
			return nil, util.Wrap(err, "Converting runtime config's parameters to CDR parameters failed")
		}

		// The controller sends these with every run it creates through the API.
		scheduledWorkflow.Spec.Workflow = &scheduledworkflow.WorkflowResource{
			Parameters: parameters, PipelineRoot: string(job.PipelineRoot), EnableCaching: job.EnableCaching,
		}
		scheduledWorkflow.Spec.ServiceAccount, err = scheduledServiceAccount(renderedScheduledWorkflow, job.ServiceAccount)
		if err != nil {
			return nil, err
		}
	}

	resolvedJobServiceAccount, err := scheduledServiceAccount(scheduledWorkflow, job.ServiceAccount)
	if err != nil {
		return nil, err
	}
	job.ServiceAccount = resolvedJobServiceAccount
	jobExecutionSpec, err := util.ScheduleSpecToExecutionSpec(util.ArgoWorkflow, renderedScheduledWorkflow.Spec.Workflow)
	if err != nil {
		return nil, util.Wrap(err, "Failed to inspect the recurring run's service accounts")
	}
	if err := r.authorizeExecutionServiceAccounts(ctx, jobExecutionSpec, templateType == template.V2, k8sNamespace, "create_recurring_run"); err != nil {
		return nil, util.Wrap(err, "Failed to create a recurring run due to service account authorization error")
	}
	// The names are informational, so a failed lookup must not block creation.
	if err := r.setScheduledWorkflowPipelineNames(scheduledWorkflow); err != nil {
		glog.Warningf("Creating recurring run %q in namespace %q without pipeline names: %v", job.DisplayName, k8sNamespace, err)
	}

	return scheduledWorkflow, nil
}

// setScheduledWorkflowPipelineNames records the names of the pipeline and
// pipeline version the ScheduledWorkflow references by ID. Names of deleted
// pipelines or versions are left empty.
func (r *ResourceManager) setScheduledWorkflowPipelineNames(scheduledWorkflow *scheduledworkflow.ScheduledWorkflow) error {
	spec := &scheduledWorkflow.Spec
	if spec.PipelineId != "" {
		pipeline, err := r.GetPipeline(spec.PipelineId)
		if err != nil && !util.IsUserErrorCodeMatch(err, codes.NotFound) {
			return util.Wrap(err, "Failed to read the pipeline name")
		}
		if pipeline != nil {
			spec.PipelineName = pipeline.Name
		}
	}
	if spec.PipelineVersionId != "" {
		pipelineVersion, err := r.GetPipelineVersion(spec.PipelineVersionId)
		if err != nil && !util.IsUserErrorCodeMatch(err, codes.NotFound) {
			return util.Wrap(err, "Failed to read the pipeline version name")
		}
		if pipelineVersion != nil {
			spec.PipelineVersionName = pipelineVersion.Name
		}
	}
	return nil
}

// Enables or disables a recurring run with given id.
func (r *ResourceManager) ChangeJobMode(ctx context.Context, jobId string, enable bool) error {
	job, err := r.GetJob(jobId)
	if err != nil {
		return util.Wrapf(err, "Failed to change recurring run's mode to enable:%v. Check if recurring run %v exists", enable, jobId)
	}
	k8sNamespace := job.Namespace
	if k8sNamespace == "" {
		k8sNamespace = common.GetPodNamespace()
	}
	if enable {
		scheduledWorkflow, err := r.getScheduledWorkflowClient(k8sNamespace).Get(ctx, job.K8SName, v1.GetOptions{})
		if err != nil {
			return util.NewInternalServerError(err, "Failed to enable recurring run %v. Check if the scheduled workflow exists", jobId)
		}
		if scheduledWorkflow == nil || string(scheduledWorkflow.UID) != jobId {
			return util.Wrapf(util.NewResourceNotFoundError("recurring run", job.K8SName), "Failed to enable recurring run %v. Check if its k8s resource exists", jobId)
		}
		// An embedded workflow is launched directly by the ScheduledWorkflow
		// controller, so reauthorize its identities whenever a job is enabled.
		if scheduledWorkflow.Spec.Workflow != nil && scheduledWorkflow.Spec.Workflow.Spec != nil {
			executionSpec, err := util.ScheduleSpecToExecutionSpec(util.ArgoWorkflow, scheduledWorkflow.Spec.Workflow)
			if err != nil {
				return util.Wrapf(err, "Failed to enable recurring run %v because its workflow could not be inspected", jobId)
			}
			allowCompilerPodSpecPatch, err := r.allowsCompilerPodSpecPatch(job.PipelineSpec)
			if err != nil {
				return util.Wrapf(err, "Failed to enable recurring run %v due to error determining its pipeline source", jobId)
			}
			if err := r.authorizeExecutionServiceAccounts(ctx, executionSpec, allowCompilerPodSpecPatch, k8sNamespace, "enable_recurring_run"); err != nil {
				return util.Wrapf(err, "Failed to enable recurring run %v due to service account authorization error", jobId)
			}
		}
	}

	_, err = r.getScheduledWorkflowClient(k8sNamespace).Patch(
		ctx,
		job.K8SName,
		types.MergePatchType,
		[]byte(fmt.Sprintf(`{"spec":{"enabled":%s}}`, strconv.FormatBool(enable))),
	)
	if err != nil {
		if enable || !util.IsNotFound(err) {
			return util.NewInternalServerError(err, "Failed to change recurring run's %v mode to enable:%v", jobId, enable)
		}
		// A missing ScheduledWorkflow cannot trigger runs, so it is already disabled.
		glog.Infof("Disabling recurring run '%v', but skipped patching ScheduledWorkflow '%v' in namespace '%v' because it was not found", jobId, job.K8SName, k8sNamespace)
	}

	err = r.jobStore.ChangeJobMode(jobId, enable)
	if err != nil {
		return util.Wrapf(err, "Failed to change recurring run's %v mode to enable:%v", jobId, enable)
	}
	return nil
}

// DeleteJob deletes a recurring run with given id.
func (r *ResourceManager) DeleteJob(ctx context.Context, jobID string, propagationPolicy ...apiv2.DeletePropagationPolicy) error {
	job, err := r.GetJob(jobID)
	if err != nil {
		return util.Wrapf(err, "Failed to delete recurring run %v. Check if exists", jobID)
	}

	k8sNamespace := job.Namespace
	if k8sNamespace == "" {
		k8sNamespace = common.GetPodNamespace()
	}
	deleteOptions := &v1.DeleteOptions{}
	if len(propagationPolicy) > 0 {
		if policy, exists := propagationPolicyMap[propagationPolicy[0]]; exists {
			deleteOptions.PropagationPolicy = &policy
		}
	}
	err = r.getScheduledWorkflowClient(k8sNamespace).Delete(ctx, job.K8SName, deleteOptions)
	if err != nil {
		if !util.IsNotFound(err) {
			return util.NewInternalServerError(err, "Failed to delete recurring run %v. Check if the scheduled workflow exists", jobID)
		}
		// The ScheduledWorkflow was not found.
		glog.Infof("Deleting recurring run '%v', but skipped deleting ScheduledWorkflow '%v' in namespace '%v' (k8s namespace %v) because it was not found", jobID, job.K8SName, job.Namespace, k8sNamespace)
		// Continue the execution, because we want to delete the
		// ScheduledWorkflow. We can skip deleting the ScheduledWorkflow
		// when it no longer exists.
	}
	err = r.jobStore.DeleteJob(jobID)
	if err != nil {
		return util.Wrapf(err, "Failed to delete recurring run %v", jobID)
	}
	return nil
}

// Reports a workflow CR.
// This is called to update runs.
func (r *ResourceManager) ReportWorkflowResource(ctx context.Context, execSpec util.ExecutionSpec) (util.ExecutionSpec, error) {
	return r.reportWorkflowResource(ctx, execSpec, nil)
}

// ReportWorkflowResourceWithRun reports a workflow using an already-loaded owning run.
func (r *ResourceManager) ReportWorkflowResourceWithRun(
	ctx context.Context,
	execSpec util.ExecutionSpec,
	run *model.Run,
) (util.ExecutionSpec, error) {
	if run == nil {
		return nil, util.NewInvalidInputError("Failed to report workflow: owning run is missing")
	}
	return r.reportWorkflowResource(ctx, execSpec, run)
}

func (r *ResourceManager) reportWorkflowResource(
	ctx context.Context,
	execSpec util.ExecutionSpec,
	run *model.Run,
) (util.ExecutionSpec, error) {
	objMeta := execSpec.ExecutionObjectMeta()
	execStatus := execSpec.ExecutionStatus()
	if _, ok := objMeta.Labels[util.LabelKeyWorkflowRunId]; !ok {
		// Skip reporting if the workflow doesn't have the run id label
		return nil, util.NewInvalidInputError("Workflow[%s] missing the Run ID label", execSpec.ExecutionName())
	}
	runId := objMeta.Labels[util.LabelKeyWorkflowRunId]
	jobId := execSpec.ScheduledWorkflowUUIDAsStringOrEmpty()
	if len(execSpec.ExecutionNamespace()) == 0 {
		return nil, util.NewInvalidInputError("Failed to report a workflow. Namespace is empty")
	}
	// If run already exists, simply update it
	var updateError error
	if run == nil {
		run, updateError = r.GetRun(runId)
	} else if run.UUID != runId {
		return nil, util.NewInvalidInputError(
			"Failed to report workflow: provided run does not match the workflow run ID")
	}
	if updateError != nil && !util.IsUserErrorCodeMatch(updateError, codes.NotFound) {
		// Fail closed: a transient run-store read error must not skip the
		// generation fence below and fall through into the
		// persisted-final-state deletion - with an empty-resourceVersion
		// stale snapshot that would delete the live retried workflow.
		// NotFound keeps its dedicated recovery paths (workflow GC and the
		// grace-period handling further down).
		return nil, util.Wrapf(updateError, "Failed to read run %s before applying workflow report", runId)
	}
	if updateError == nil {
		if err := importedRunMutationError(run); err != nil {
			return nil, err
		}
	}
	// Evaluate the effective status at return time because identity validation
	// can replace a stale non-terminal snapshot with the terminal live workflow.
	defer func() {
		if execStatus.IsInFinalState() {
			r.storedWorkflowIdentities.delete(runId)
		}
	}()

	// If the run was Running and got terminated (activeDeadlineSeconds set to 0),
	// ignore its condition and mark it as such
	state := model.RuntimeState(string(execStatus.Condition())).ToV2()
	if execSpec.IsTerminating() {
		state = model.RuntimeState(string(exec.ExecutionPhase(model.RunTerminatingConditionsV1))).ToV2()
	}
	var verifiedLiveWorkflow util.ExecutionSpec
	if execStatus.IsInFinalState() {
		var workflowStillMatchesReport bool
		var err error
		verifiedLiveWorkflow, workflowStillMatchesReport, err = r.workflowStillMatchesReportedVersion(ctx, execSpec)
		if err != nil {
			return nil, err
		}
		if !workflowStillMatchesReport {
			return nil, terminalWorkflowReportDeferredError(
				runId,
				execSpec,
				"workflow resource version changed before terminal report was persisted",
			)
		}
	}
	var expectedWorkflowRuntimeManifest model.LargeText
	var expectedPipelineRuntimeManifest model.LargeText
	var expectedState model.RuntimeState
	var verifiedExistingWorkflow util.ExecutionSpec
	existingWorkflowMissing := false
	var expectedStoredWorkflowIdentityManifest model.LargeText
	if updateError == nil {
		expectedWorkflowRuntimeManifest = run.WorkflowRuntimeManifest
		expectedPipelineRuntimeManifest = run.PipelineRuntimeManifest
		expectedState = run.State
		expectedStoredWorkflowIdentityManifest = storedWorkflowIdentityManifest(run)
		legacySingleUserRow := !common.IsMultiUserMode() && r.IsEmptyNamespace(run.Namespace)
		var legacyStoredIdentity storedWorkflowIdentity
		if legacySingleUserRow {
			var err error
			legacyStoredIdentity, err = r.storedWorkflowIdentityForRun(run)
			if err != nil {
				return nil, err
			}
		}
		modelNamespace := run.Namespace
		if legacySingleUserRow && legacyStoredIdentity.namespace != "" {
			modelNamespace = legacyStoredIdentity.namespace
		}
		runNamespace, err := r.resolveWorkflowReportNamespace(
			"run", runId, modelNamespace, run.ExperimentId, execSpec.ExecutionNamespace())
		if err != nil {
			r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
			return nil, err
		}
		if err := r.validateWorkflowReportNamespace("run", runId, runNamespace, execSpec.ExecutionNamespace(), execSpec.ExecutionName()); err != nil {
			return nil, err
		}
		if run.K8SName == "" {
			if legacyStoredIdentity.name != "" && legacyStoredIdentity.name != execSpec.ExecutionName() {
				return nil, r.validateWorkflowReportName(
					runId, legacyStoredIdentity.name, execSpec.ExecutionName())
			}
			liveWorkflow, err := r.validateLiveWorkflowReportIdentity(
				ctx, execSpec, verifiedLiveWorkflow, runId, jobId, "", false)
			if err != nil {
				if !util.IsUserErrorCodeMatch(err, codes.NotFound) || !execStatus.IsInFinalState() {
					r.recordWorkflowReportLiveLookupRejection(err)
					return nil, err
				}
				if err := r.validateStoredWorkflowReportIdentity(run, execSpec); err != nil {
					return nil, err
				}
				existingWorkflowMissing = true
				run.K8SName = execSpec.ExecutionName()
				if legacySingleUserRow {
					run.Namespace = execSpec.ExecutionNamespace()
				}
			} else {
				verifiedLiveWorkflow = liveWorkflow
				verifiedExistingWorkflow = liveWorkflow
				run.K8SName = liveWorkflow.ExecutionName()
			}
		} else if run.K8SName != execSpec.ExecutionName() {
			storedIdentity, err := r.storedWorkflowIdentityForRun(run)
			if err != nil {
				return nil, err
			}
			if storedIdentity.name != execSpec.ExecutionName() {
				return nil, r.validateWorkflowReportName(runId, run.K8SName, execSpec.ExecutionName())
			}
			// The immutable identity saved in the runtime manifest is
			// authoritative when a legacy Name column has diverged. The live
			// workflow and its UID are validated below before this correction is
			// persisted.
			run.K8SName = execSpec.ExecutionName()
		}
		if err := r.validateWorkflowReportRecurringRun(ctx, run, jobId, execSpec); err != nil {
			return nil, err
		}
		if verifiedExistingWorkflow == nil && !existingWorkflowMissing {
			recurringWorkflowName, err := r.recurringWorkflowNameForReport(jobId)
			if err != nil {
				return nil, err
			}
			verifiedExistingWorkflow, err = r.validateLiveWorkflowReportIdentity(
				ctx, execSpec, verifiedLiveWorkflow, runId, jobId, recurringWorkflowName, false)
			if err != nil {
				if !util.IsUserErrorCodeMatch(err, codes.NotFound) || !execStatus.IsInFinalState() {
					r.recordWorkflowReportLiveLookupRejection(err)
					return nil, err
				}
				if err := r.validateStoredWorkflowReportIdentity(run, execSpec); err != nil {
					return nil, err
				}
				existingWorkflowMissing = true
			}
			verifiedLiveWorkflow = verifiedExistingWorkflow
		}
		if verifiedExistingWorkflow != nil {
			// A report matching the current live object is not sufficient: an
			// editor can delete and recreate a same-name Workflow with copied
			// labels. Bind the live object to the immutable UID saved for this run
			// before allowing it to replace any persisted state. A pre-namespace
			// single-user row may adopt identity only when its stored manifest
			// genuinely lacks an immutable UID; otherwise its stored UID and any
			// stored namespace remain authoritative.
			legacyIdentityAdoption := legacySingleUserRow && legacyStoredIdentity.uid == ""
			if !legacyIdentityAdoption {
				_, err := r.validateStoredOrAdoptRetryWorkflowReportIdentity(run, verifiedExistingWorkflow)
				if err != nil {
					return nil, err
				}
			}
			execSpec = verifiedExistingWorkflow
			objMeta = execSpec.ExecutionObjectMeta()
			execStatus = execSpec.ExecutionStatus()
			state = workflowReportState(execSpec)
			if legacySingleUserRow {
				run.Namespace = execSpec.ExecutionNamespace()
			}
		}
	}

	// Resolve and validate a recurring run's owning namespace before any
	// workflow deletion. A missing run row is normal for the first report from
	// a ScheduledWorkflow, but the owner reference alone is not proof that the
	// reporting workflow belongs to that recurring run.
	var recurringJob *model.Job
	var recurringExperimentID string
	var recurringNamespace string
	if updateError != nil && util.IsUserErrorCodeMatch(updateError, codes.NotFound) && jobId != "" {
		var err error
		recurringJob, recurringExperimentID, recurringNamespace, err = r.resolveRecurringWorkflowReport(
			jobId, execSpec.ExecutionNamespace())
		if err != nil {
			r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
			glog.Errorf("Cannot establish ownership for workflow name=%q namespace=%q runId=%q recurringRunId=%q; refusing deletion and leaving the workflow for explicit cleanup: %v",
				execSpec.ExecutionName(), execSpec.ExecutionNamespace(), runId, jobId, err)
			return nil, util.Wrapf(err, "Failed to report a workflow for run %s due to error resolving recurring run %s", runId, jobId)
		}
		if err := r.validateWorkflowReportNamespace("recurring run", jobId, recurringNamespace, execSpec.ExecutionNamespace(), execSpec.ExecutionName()); err != nil {
			return nil, err
		}
		liveWorkflow, err := r.validateLiveWorkflowReportIdentity(
			ctx, execSpec, verifiedLiveWorkflow, runId, jobId, recurringJob.K8SName, false)
		if err != nil {
			r.recordWorkflowReportLiveLookupRejection(err)
			return nil, err
		}
		verifiedLiveWorkflow = liveWorkflow
		execSpec = liveWorkflow
		objMeta = execSpec.ExecutionObjectMeta()
		execStatus = execSpec.ExecutionStatus()
		state = workflowReportState(execSpec)
	}
	if updateError != nil && util.IsUserErrorCodeMatch(updateError, codes.NotFound) && jobId == "" {
		liveWorkflow, err := r.validateLiveWorkflowReportIdentity(
			ctx, execSpec, verifiedLiveWorkflow, runId, "", "", false)
		if err != nil {
			r.recordWorkflowReportLiveLookupRejection(err)
			return nil, err
		}
		execSpec = liveWorkflow
		objMeta = execSpec.ExecutionObjectMeta()
		// Preserve the startup grace period for an in-flight DB write. After it
		// expires, the live UID and labels establish which orphan is safe to
		// remove without trusting request metadata or deleting a replacement.
		gracePeriod := time.Duration(common.GetWorkflowGCGracePeriodSeconds()) * time.Second
		workflowAge := r.time.Now().Sub(objMeta.CreationTimestamp.Time)
		if workflowAge < gracePeriod {
			glog.Warningf(
				"Workflow name=%q namespace=%q runId=%q not found in run store, "+
					"but workflow is only %v old (grace period: %v). "+
					"Skipping report to allow an in-flight DB write to complete.",
				execSpec.ExecutionName(), execSpec.ExecutionNamespace(), runId,
				workflowAge.Round(time.Second), gracePeriod)
			return nil, util.NewUnavailableServerError(
				fmt.Errorf("workflow %s is within run-creation grace period (%v old, threshold %v)",
					execSpec.ExecutionName(), workflowAge.Round(time.Second), gracePeriod),
				"Skipping report for workflow %s - will retry",
				execSpec.ExecutionName())
		}
		deleteOperation := func() error {
			currentWorkflow, err := r.validateLiveWorkflowReportIdentity(
				ctx, execSpec, nil, runId, "", "", false)
			if util.IsUserErrorCodeMatch(err, codes.NotFound) {
				return nil
			}
			if err != nil {
				if util.IsUserErrorCodeMatch(err, codes.InvalidArgument) {
					return backoff.Permanent(err)
				}
				return err
			}
			if err := r.deleteLiveWorkflow(ctx, currentWorkflow); err != nil && !util.IsNotFound(err) {
				return err
			}
			return nil
		}
		if err := backoff.Retry(deleteOperation, newStandardBackoffPolicy()); err != nil {
			// backoff v2 unwraps PermanentError before returning, so preserve
			// the original client-visible classification here.
			if util.IsUserErrorCodeMatch(err, codes.InvalidArgument) {
				return nil, err
			}
			return nil, util.NewInternalServerError(
				err, "Failed to delete orphaned workflow for missing run %s after multiple retries", runId)
		}
		if r.options.CollectMetrics {
			workflowGCCounter.Inc()
		}
		return nil, util.Wrapf(updateError, "Deleted orphaned workflow for missing run %s", runId)
	}

	// Persist a newly observed recurring run before processing a pre-existing
	// persisted-final-state label. The label proves that this Workflow was
	// handled previously, but it does not prove that this API server's database
	// already contains the run row.
	createdFromRecurringReport := false
	if jobId != "" && updateError != nil {
		experimentID := recurringExperimentID
		namespace := recurringNamespace
		if err := r.validateRecurringRunReportID(jobId, runId, objMeta.Annotations[util.AnnotationKeyRunName]); err != nil {
			return nil, err
		}
		pipelineSpec, err := r.recurringRunReportPipelineSpec(recurringJob, execSpec, runId)
		if err != nil {
			return nil, err
		}
		displayName := execSpec.ExecutionName()
		if !common.IsMultiUserMode() && objMeta.Annotations[util.AnnotationKeyRunName] != "" {
			displayName = objMeta.Annotations[util.AnnotationKeyRunName]
		}
		scheduledTimeInSec := execSpec.ScheduledAtInSecOr0()
		if scheduledTimeInSec == 0 {
			scheduledTimeInSec = objMeta.CreationTimestamp.Unix()
		}
		// Hydrate terminal snapshots before insert so a hydration failure cannot
		// leave a durable row with only an offload pointer.
		if execStatus.IsInFinalState() {
			if err := execSpec.Hydrate(ctx); err != nil {
				return nil, util.Wrapf(err,
					"Failed to preserve workflow node status for retry before creating recurring run %s", runId)
			}
			execStatus = execSpec.ExecutionStatus()
			state = workflowReportState(execSpec)
		}
		proposedRun := &model.Run{
			UUID:           runId,
			ExperimentId:   experimentID,
			RecurringRunId: jobId,
			DisplayName:    displayName,
			K8SName:        execSpec.ExecutionName(),
			StorageState:   model.StorageStateAvailable,
			Namespace:      namespace,
			PipelineSpec:   pipelineSpec,
			RunDetails: model.RunDetails{
				WorkflowRuntimeManifest: model.LargeText(execSpec.ToStringForStore()),
				CreatedAtInSec:          objMeta.CreationTimestamp.Unix(),
				ScheduledAtInSec:        scheduledTimeInSec,
				FinishedAtInSec:         execStatus.FinishedAt(),
				Conditions:              string(state.ToExecutionPhase()),
				State:                   state,
			},
		}
		createdRun, err := r.runStore.CreateRun(proposedRun)
		if err != nil {
			return nil, util.Wrapf(err, "Failed to report a workflow due to error creating run %s", runId)
		}
		// CreateRun returns the caller's pointer on insert and a different
		// object when a concurrent report already won the primary key. Do not
		// authorize this older verified snapshot against the winner's row or
		// use the winner's manifests as CAS expectations for a hydrate rewrite.
		if createdRun != proposedRun {
			return nil, util.NewUnavailableServerError(
				errors.New("concurrent recurring run report already inserted this run"),
				"Failed to report workflow for run %s because a concurrent report already created it - try again later",
				runId,
			)
		}
		if err := r.validateRecurringRunAfterCreate(
			createdRun,
			jobId,
			experimentID,
			namespace,
			execSpec,
		); err != nil {
			return nil, err
		}

		if startedAt := execStatus.StartedAtTime().Time; r.options.CollectMetrics && !startedAt.IsZero() {
			recurringPipelineRunReportGap.Observe(time.Since(startedAt).Seconds())
		}

		run = createdRun
		runId = run.UUID
		updateError = nil
		createdFromRecurringReport = true
		if err := r.experimentStore.SetLastRunTimestamp(run); err != nil {
			return nil, util.Wrapf(err, "Failed to report a workflow for existing run %s during updating the owning experiment.", runId)
		}
	}

	// An owned, unactivated retry placeholder can share the stored UID after
	// legacy identity repair binds the retained terminal snapshot to the
	// placeholder. Persistence-agent reports of that Running/suspended
	// placeholder (no retry-generation stamp) must not replace Failed/Error
	// node data while the claim is still PENDING. Activated retries that
	// already carry the claim generation remain eligible for persist.
	if updateError == nil &&
		run.State == model.RuntimeStatePending &&
		run.RetryGeneration > 0 &&
		!execStatus.IsInFinalState() &&
		reportedRetryGeneration(objMeta) == 0 &&
		storedRunManifestIsTerminal(run) {
		glog.Infof("Skipping unactivated placeholder report for run %s during pending retry claim generation %d; preserving retained terminal snapshot",
			runId, run.RetryGeneration)
		return execSpec, nil
	}

	// Fence terminal reports from stale pre-retry workflow snapshots.
	// A retried workflow carries the claim's RetryGeneration as an
	// annotation; a snapshot taken before the retry carries an older
	// generation (or none). Accepting such a report would restore the
	// old FinishedAtInSec and make the run GC-eligible while the retry
	// is still running. No timestamps are compared across clocks here.
	// This fence runs before the persisted-final-state deletion below so a
	// stale snapshot can neither overwrite the row nor delete the live
	// workflow that a retry has since resubmitted under the same name.
	if updateError == nil && run.RetryGeneration > 0 && execStatus.IsInFinalState() {
		if reportedGeneration := reportedRetryGeneration(objMeta); reportedGeneration < run.RetryGeneration {
			// CompleteCancelingUnappliedRetry clears the claim timestamp while
			// leaving the prior attempt's manifest. A delayed terminal report
			// for that earlier attempt must not undo CANCELED.
			if run.State == model.RuntimeStateCanceled && run.FinishedAtInSec > 0 {
				glog.Infof("Skipping stale terminal report for run %s: unapplied retry already completed as CANCELED (reported generation %d < claimed generation %d)",
					runId, reportedGeneration, run.RetryGeneration)
				// Keep the CANCELED row unchanged, but still allow
				// UID/resourceVersion-checked GC when WorkflowSaver delegates
				// cleanup after the retention interval.
				if execSpec.PersistedFinalState() {
					toDelete := verifiedLiveWorkflow
					if toDelete == nil {
						toDelete = execSpec
					}
					if delErr := r.deleteLiveWorkflow(ctx, toDelete); delErr != nil {
						if apierrors.IsConflict(delErr) {
							return nil, terminalWorkflowReportDeferredError(
								runId,
								execSpec,
								"workflow changed before persisted-final-state cleanup of canceled run",
							)
						}
						if util.IsNotFound(delErr) {
							return nil, util.NewNotFoundError(delErr,
								"Failed to delete the completed workflow for canceled run %s", runId)
						}
						return nil, util.NewInternalServerError(delErr,
							"Failed to delete the completed workflow for canceled run %s", runId)
					}
					if r.options.CollectMetrics {
						workflowGCCounter.Inc()
					}
				}
				return execSpec, nil
			}
			claimAge := r.time.Now().Unix() - run.RetryClaimedAtInSec
			if run.RetryClaimedAtInSec > 0 && claimAge <= int64(retryClaimGracePeriod()/time.Second) {
				// The retry is (or was moments ago) in flight; the retried
				// workflow will report with the current generation. Skip
				// this stale snapshot as a successful no-op so the
				// persistence agent does not requeue it forever.
				glog.Infof("Skipping stale terminal report for run %s: reported retry generation %d < claimed generation %d",
					runId, reportedGeneration, run.RetryGeneration)
				return execSpec, nil
			}
			// The claim has aged out, but age alone is not proof of
			// abandonment (and the resource-version check above passes
			// vacuously for reports without a resourceVersion). Never
			// age-accept a lower generation while the claimed generation
			// is live: consult the live workflow first.
			liveWorkflow, readError := r.getWorkflowClient(execSpec.ExecutionNamespace()).Get(ctx, execSpec.ExecutionName(), v1.GetOptions{})
			switch {
			case readError == nil && liveWorkflow != nil &&
				reportedRetryGeneration(liveWorkflow.ExecutionObjectMeta()) >= run.RetryGeneration:
				glog.Infof("Skipping stale terminal report for run %s: live workflow carries generation %d",
					runId, reportedRetryGeneration(liveWorkflow.ExecutionObjectMeta()))
				return execSpec, nil
			case readError != nil && !util.IsNotFound(readError):
				return nil, util.NewUnavailableServerError(readError,
					"Cannot verify live workflow before accepting a stale-generation report for run %s - will retry", runId)
			}
			// Definitive: no live workflow, or the live workflow still
			// carries an older generation, so the claimed generation was
			// never applied. Accept this report so the run returns to its
			// last real state instead of staying PENDING forever.
			glog.Warningf("Accepting terminal report with stale retry generation %d for run %s: claim (generation %d) is older than %v and provably not applied",
				reportedGeneration, runId, run.RetryGeneration, retryClaimGracePeriod())
		}
	}

	var verifiedPersistedWorkflow util.ExecutionSpec
	if execSpec.PersistedFinalState() {
		if !execStatus.IsInFinalState() {
			r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
			return nil, util.NewInvalidInputError(
				"Failed to report workflow: persisted final state requires a terminal workflow")
		}
		if existingWorkflowMissing {
			verifiedPersistedWorkflow = execSpec
		} else {
			recurringWorkflowName, err := r.recurringWorkflowNameForReport(jobId)
			if err != nil {
				return nil, err
			}
			verifiedPersistedWorkflow, err = r.validateLiveWorkflowReportIdentity(
				ctx, execSpec, verifiedLiveWorkflow, runId, jobId, recurringWorkflowName, true)
			if err != nil {
				r.recordWorkflowReportLiveLookupRejection(err)
				return nil, err
			}
			execSpec = verifiedPersistedWorkflow
			execStatus = execSpec.ExecutionStatus()
			state = workflowReportState(execSpec)
		}
	}

	// Argo garbage-collects offloaded node-status rows after the Workflow CR is
	// removed. Persist terminal workflows with their nodes hydrated so a later
	// retry does not depend on that short-lived offload row. Fail closed when
	// hydration is unavailable: do not persist a bare offload pointer as the
	// terminal manifest (operators must grant the API server Secret get for
	// nodeStatusOffLoad persistence secrets and DB connectivity).
	if execStatus.IsInFinalState() {
		if err := execSpec.Hydrate(ctx); err != nil {
			return nil, util.Wrapf(err,
				"Failed to preserve workflow node status for retry before finalizing run %s", runId)
		}
		execStatus = execSpec.ExecutionStatus()
	}

	if updateError == nil && createdFromRecurringReport {
		// Terminal recurring inserts hydrate before CreateRun. Rewrite only if
		// a later hydrate pass produced a richer snapshot, fencing on the
		// CreateRun content so a newer concurrent report cannot be overwritten.
		if execStatus.IsInFinalState() {
			expectedWorkflowRuntimeManifest := run.WorkflowRuntimeManifest
			expectedPipelineRuntimeManifest := run.PipelineRuntimeManifest
			run.WorkflowRuntimeManifest = model.LargeText(execSpec.ToStringForStore())
			run.State = state
			run.Conditions = string(state.ToExecutionPhase())
			run.FinishedAtInSec = execStatus.FinishedAt()
			updated, err := r.runStore.UpdateRunIfRuntimeManifestsUnchanged(
				run,
				expectedWorkflowRuntimeManifest,
				expectedPipelineRuntimeManifest,
			)
			if err != nil {
				return nil, util.Wrapf(err,
					"Failed to preserve hydrated workflow node status for recurring run %s", runId)
			}
			if !updated {
				r.storedWorkflowIdentities.delete(runId)
				return nil, util.NewUnavailableServerError(
					errors.New("stored run changed while hydrating recurring workflow report"),
					"Failed to report workflow for run %s because the stored run changed concurrently - try again later",
					runId,
				)
			}
		}
	} else if updateError == nil {
		// Argo can report a newly created Workflow before assigning its phase.
		// Preserve known active state while recording its runtime manifest. Do
		// not relax the storage fences for canceling or terminal runs.
		if state == model.RuntimeStateUnspecified {
			switch expectedState.ToV2() {
			case model.RuntimeStatePending, model.RuntimeStateRunning, model.RuntimeStatePaused:
				state = expectedState.ToV2()
			}
		}
		run.K8SName = execSpec.ExecutionName()
		run.State = state
		run.Conditions = string(state.ToExecutionPhase())
		run.FinishedAtInSec = execStatus.FinishedAt()
		run.WorkflowRuntimeManifest = model.LargeText(execSpec.ToStringForStore())
		var updated bool
		if execStatus.IsInFinalState() {
			updated, updateError = r.runStore.UpdateRunIfRuntimeManifestsUnchanged(
				run,
				expectedWorkflowRuntimeManifest,
				expectedPipelineRuntimeManifest,
			)
		} else {
			updated, updateError = r.runStore.UpdateRunFromWorkflow(
				run,
				expectedState,
				expectedWorkflowRuntimeManifest,
				expectedPipelineRuntimeManifest,
			)
		}
		if updateError != nil {
			return nil, util.Wrapf(updateError, "Failed to report a workflow for existing run %s during updating the run. Check if the run entry is corrupted", runId)
		}
		if !updated {
			// Another report changed the row after this request loaded it. Do
			// not let the stale snapshot delete a Workflow or persist tasks.
			// Refresh the process-local identity cache from the authoritative
			// row, then retry the complete RPC with a freshly loaded run.
			r.storedWorkflowIdentities.delete(runId)
			currentRun, readError := r.GetRun(runId)
			if readError != nil {
				return nil, util.NewUnavailableServerError(
					readError,
					"Failed to reload run %s after a concurrent workflow report - try again later",
					runId,
				)
			}
			identity, identityError := r.storedWorkflowIdentityForRun(currentRun)
			if identityError != nil {
				return nil, identityError
			}
			// Best-effort: if the cancellation was committed but the Workflow was never
			// patched, re-issue the patch before asking the caller to retry.
			r.reterminateCancelingWorkflow(ctx, currentRun, identity, execSpec)
			return nil, util.NewUnavailableServerError(
				errors.New("stored run changed while processing workflow report"),
				"Failed to report workflow for run %s because the stored run changed concurrently - try again later",
				runId,
			)
		}
		r.storedWorkflowIdentities.replaceAfterPersist(
			runId,
			sha256.Sum256([]byte(expectedStoredWorkflowIdentityManifest)),
			storedWorkflowIdentity{
				name:            execSpec.ExecutionName(),
				namespace:       execSpec.ExecutionNamespace(),
				uid:             execSpec.ExecutionObjectMeta().UID,
				retryGeneration: run.RetryGeneration,
				manifestDigest:  sha256.Sum256([]byte(run.WorkflowRuntimeManifest)),
			})
	}
	if len(run.Tasks) > 0 {
		if err := r.persistTaskLifecycleMessages(run.Tasks, execSpec); err != nil {
			return nil, util.Wrapf(err, "Failed to persist pod lifecycle messages for run %s", run.UUID)
		}
	}
	// Delete a fully persisted workflow only after the version check above:
	// a stale snapshot carrying the persisted-final-state label must not
	// delete the live workflow object that a retry has since resubmitted
	// under the same name.
	if execSpec.PersistedFinalState() {
		// If workflow's final state has being persisted, the workflow should be garbage collected.
		err := r.deleteLiveWorkflow(ctx, verifiedPersistedWorkflow)
		if err != nil {
			if apierrors.IsConflict(err) {
				return nil, terminalWorkflowReportDeferredError(
					runId,
					execSpec,
					"workflow changed before persisted-final-state cleanup",
				)
			}
			// A fix for kubeflow/pipelines#4484, persistence agent might have an outdated item in its workqueue, so it will
			// report workflows that no longer exist. It's important to return a not found error, so that persistence
			// agent won't retry again.
			if util.IsNotFound(err) {
				return nil, util.NewNotFoundError(err, "Failed to delete the completed workflow for run %s", runId)
			} else {
				return nil, util.NewInternalServerError(err, "Failed to delete the completed workflow for run %s", runId)
			}
		}
		if r.options.CollectMetrics {
			workflowGCCounter.Inc()
		}
		// The run was finalized by an earlier report and the workflow has now
		// been deleted. Do not try to update or relabel the deleted object.
		execSpec.SetLabels(util.LabelKeyWorkflowRunId, runId)
		return execSpec, nil
	}
	if execStatus.IsInFinalState() {
		// Notify plugins of terminal state. If terminal handling cannot be
		// completed, return a retryable signal before callers report tasks or
		// workflow metrics from a stale terminal report.
		if run != nil && run.PluginsOutputString != nil && *run.PluginsOutputString != "" {
			pr, prErr := apiserverPlugins.ModelToPersistedRun(run, execSpec.ExecutionNamespace())
			if prErr != nil {
				glog.Warningf("Failed to build PersistedRun for plugin sync on run %q: %v", run.UUID, prErr)
			} else if !r.pluginDispatcher.OnRunEnd(ctx, pr) {
				glog.Warningf("Plugin sync failed for run %q; deferring persistedFinalState label so persistence agent retries", run.UUID)
				return nil, terminalWorkflowReportDeferredError(
					runId,
					execSpec,
					"plugin terminal sync requested retry",
				)
			}
		}

		stillMatchesReportedFinalState, err := r.runStillMatchesReportedFinalState(runId, state, execStatus.FinishedAt())
		if err != nil {
			return nil, err
		}
		if !stillMatchesReportedFinalState {
			return nil, terminalWorkflowReportDeferredError(
				runId,
				execSpec,
				"run state changed while reporting terminal workflow state",
			)
		}

		labelAdded, err := addWorkflowLabelIfWorkflowUnchanged(
			ctx,
			r.getWorkflowClient(execSpec.ExecutionNamespace()),
			execSpec.ExecutionName(),
			execSpec.Version(),
			util.LabelKeyWorkflowPersistedFinalState,
			"true",
		)
		if err != nil {
			message := fmt.Sprintf("Failed to add PersistedFinalState label to workflow %s", execSpec.ExecutionName())
			// A fix for kubeflow/pipelines#4484, persistence agent might have an outdated item in its workqueue, so it will
			// report workflows that no longer exist. It's important to return a not found error, so that persistence
			// agent won't retry again.
			if util.IsNotFound(err) {
				return nil, util.NewNotFoundError(err, "%s", message)
			} else {
				return nil, util.Wrapf(err, "%s", message)
			}
		}
		if !labelAdded {
			return nil, terminalWorkflowReportDeferredError(
				runId,
				execSpec,
				"workflow resource version changed before persistedFinalState label could be added",
			)
		}
		if r.options.CollectMetrics {
			execNamespace := execSpec.ExecutionNamespace()
			execName := execSpec.ExecutionName()
			if execStatus.Condition() == exec.ExecutionSucceeded {
				workflowSuccessCounter.WithLabelValues(execNamespace, execName).Inc()
			} else {
				errorMsg := execStatus.Message()
				if errorMsg == "" {
					errorMsg = "(no error message available)"
				}
				glog.Errorf("pipeline '%s' finished with an error: %s", execName, errorMsg)

				// also collects counts regarding retries
				workflowFailedCounter.WithLabelValues(execNamespace, execName).Inc()
			}
		}
	}
	execSpec.SetLabels(util.LabelKeyWorkflowRunId, runId)
	return execSpec, nil
}

func (r *ResourceManager) resolveWorkflowReportNamespace(resourceType, resourceID, modelNamespace, experimentID, workflowNamespace string) (string, error) {
	if !r.IsEmptyNamespace(modelNamespace) {
		return modelNamespace, nil
	}
	if !common.IsMultiUserMode() {
		// Namespace isolation is disabled in single-user mode. Use the
		// workflow's actual namespace for legacy empty/model.NoNamespace rows
		// instead of today's API-server namespace: the latter may have changed
		// since the workflow was submitted and would permanently strand reports.
		return workflowNamespace, nil
	}
	if experimentID == "" {
		return "", util.NewInternalServerError(
			errors.New("owning experiment is missing"),
			"Failed to determine namespace for %s %s before applying workflow report", resourceType, resourceID,
		)
	}

	namespace, err := r.GetNamespaceFromExperimentId(experimentID)
	if err != nil {
		return "", util.NewInternalServerError(err,
			"Failed to determine namespace for %s %s before applying workflow report", resourceType, resourceID)
	}
	if r.IsEmptyNamespace(namespace) {
		return "", util.NewInternalServerError(
			errors.New("owning namespace is missing"),
			"Failed to determine namespace for %s %s before applying workflow report", resourceType, resourceID,
		)
	}
	return namespace, nil
}

func workflowReportState(execSpec util.ExecutionSpec) model.RuntimeState {
	state := model.RuntimeState(string(execSpec.ExecutionStatus().Condition())).ToV2()
	if execSpec.IsTerminating() {
		return model.RuntimeState(string(exec.ExecutionPhase(model.RunTerminatingConditionsV1))).ToV2()
	}
	return state
}

func (r *ResourceManager) recurringWorkflowNameForReport(jobID string) (string, error) {
	if jobID == "" {
		return "", nil
	}
	job, err := r.GetJob(jobID)
	if err != nil {
		if util.IsUserErrorCodeMatch(err, codes.NotFound) {
			// Orphan propagation can remove both the ScheduledWorkflow and the
			// Workflow owner reference. The immutable owner UID remains the
			// decisive check whenever the owner is still present.
			return "", nil
		}
		return "", util.Wrapf(err, "Failed to validate recurring run %s against its live workflow", jobID)
	}
	return job.K8SName, nil
}

func (r *ResourceManager) validateLiveWorkflowReportIdentity(
	ctx context.Context,
	reportedWorkflow util.ExecutionSpec,
	verifiedLiveWorkflow util.ExecutionSpec,
	runID,
	scheduledWorkflowID,
	scheduledWorkflowName string,
	requirePersistedFinalState bool,
) (util.ExecutionSpec, error) {
	liveWorkflow := verifiedLiveWorkflow
	if liveWorkflow == nil {
		var err error
		liveWorkflow, err = r.getWorkflowClient(reportedWorkflow.ExecutionNamespace()).Get(
			ctx, reportedWorkflow.ExecutionName(), v1.GetOptions{})
		if err != nil {
			if util.IsNotFound(err) {
				return nil, util.NewNotFoundError(
					err, "Failed to verify live workflow identity before reporting run %s", runID)
			}
			return nil, util.NewUnavailableServerError(
				err, "Failed to verify live workflow identity before reporting run %s - will retry", runID)
		}
	}

	reportedMeta := reportedWorkflow.ExecutionObjectMeta()
	liveMeta := liveWorkflow.ExecutionObjectMeta()
	liveScheduledWorkflowID := liveWorkflow.ScheduledWorkflowUUIDAsStringOrEmpty()
	identityMatches := reportedMeta.UID != "" &&
		liveMeta.UID != "" &&
		reportedMeta.UID == liveMeta.UID &&
		liveMeta.Labels[util.LabelKeyWorkflowRunId] == runID &&
		liveScheduledWorkflowID == scheduledWorkflowID
	if identityMatches && scheduledWorkflowID != "" && scheduledWorkflowName != "" {
		identityMatches = false
		for _, owner := range liveMeta.OwnerReferences {
			if string(owner.UID) == scheduledWorkflowID && owner.Name == scheduledWorkflowName {
				identityMatches = true
				break
			}
		}
	}
	if !identityMatches {
		r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
		glog.Warningf(
			"Rejecting workflow report whose live identity does not match: runID=%q namespace=%q workflowName=%q",
			runID, reportedWorkflow.ExecutionNamespace(), reportedWorkflow.ExecutionName())
		return nil, util.NewInvalidInputError(
			"Failed to report workflow: reported identity does not match the live workflow")
	}
	if requirePersistedFinalState &&
		(!liveWorkflow.PersistedFinalState() || !liveWorkflow.ExecutionStatus().IsInFinalState()) {
		r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
		return nil, util.NewInvalidInputError(
			"Failed to report workflow: live workflow is not in persisted final state")
	}
	return liveWorkflow, nil
}

func storedWorkflowIdentityManifest(run *model.Run) model.LargeText {
	storedManifest := run.WorkflowRuntimeManifest
	if storedManifest == "" {
		// V2 creation stores the authoritative created Argo Workflow in the
		// V2-facing runtime field. Before the first persistence-agent update,
		// WorkflowRuntimeManifest is intentionally empty, so use the equivalent
		// stored object to validate a terminal snapshot whose live CR is gone.
		storedManifest = run.PipelineRuntimeManifest
	}
	return storedManifest
}

func (r *ResourceManager) storedWorkflowIdentityForRun(run *model.Run) (storedWorkflowIdentity, error) {
	storedManifest := storedWorkflowIdentityManifest(run)
	if storedManifest == "" {
		r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
		return storedWorkflowIdentity{}, util.NewInternalServerError(
			errors.New("stored execution manifest is empty"),
			"Failed to verify stored workflow identity before reporting run %s", run.UUID)
	}
	// Cache the persisted workflow identity in a bounded LRU so node-transition
	// reports do not repeatedly decode a potentially large runtime manifest.
	// The manifest digest keeps the cache coherent with repairs persisted by
	// another API-server replica without requiring process-local invalidation.
	manifestDigest := sha256.Sum256([]byte(storedManifest))
	storedIdentity, found := r.storedWorkflowIdentities.load(run.UUID)
	if found && (storedIdentity.retryGeneration != run.RetryGeneration ||
		storedIdentity.manifestDigest != manifestDigest) {
		found = false
	}
	if !found {
		var storedWorkflow struct {
			Metadata v1.ObjectMeta `json:"metadata"`
		}
		if err := json.Unmarshal([]byte(storedManifest), &storedWorkflow); err != nil {
			r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
			return storedWorkflowIdentity{}, util.NewInternalServerError(
				err, "Failed to verify stored workflow identity before reporting run %s", run.UUID)
		}
		storedIdentity = r.storedWorkflowIdentities.loadOrStore(run.UUID, storedWorkflowIdentity{
			name:            storedWorkflow.Metadata.Name,
			namespace:       storedWorkflow.Metadata.Namespace,
			uid:             storedWorkflow.Metadata.UID,
			retryGeneration: run.RetryGeneration,
			manifestDigest:  manifestDigest,
		})
	}
	return storedIdentity, nil
}

func storedWorkflowMatchesIdentity(storedIdentity storedWorkflowIdentity, reportedWorkflow util.ExecutionSpec) bool {
	reportedMeta := reportedWorkflow.ExecutionObjectMeta()
	return storedIdentity.uid != "" &&
		reportedMeta.UID != "" &&
		storedIdentity.uid == reportedMeta.UID &&
		storedIdentity.name == reportedWorkflow.ExecutionName() &&
		(storedIdentity.namespace == "" || storedIdentity.namespace == reportedWorkflow.ExecutionNamespace())
}

func retryWorkflowMatchesActiveClaim(
	run *model.Run,
	storedIdentity storedWorkflowIdentity,
	reportedWorkflow util.ExecutionSpec,
) bool {
	if run.State != model.RuntimeStatePending ||
		run.RetryGeneration <= 0 ||
		storedIdentity.name != reportedWorkflow.ExecutionName() ||
		reportedRetryGeneration(reportedWorkflow.ExecutionObjectMeta()) != run.RetryGeneration {
		return false
	}
	// Require the claim nonce whenever the run stores one so a same-name
	// Workflow with only a forgeable generation annotation cannot be adopted.
	// Pre-nonce upgrade claims keep generation-only matching.
	if run.RetryClaimNonce != "" &&
		!util.RetryClaimNonceMatches(reportedWorkflow.ExecutionObjectMeta(), run.RetryClaimNonce) {
		return false
	}
	return true
}

func (r *ResourceManager) validateStoredWorkflowReportIdentity(
	run *model.Run,
	reportedWorkflow util.ExecutionSpec,
) error {
	storedIdentity, err := r.storedWorkflowIdentityForRun(run)
	if err != nil {
		return err
	}
	if !storedWorkflowMatchesIdentity(storedIdentity, reportedWorkflow) {
		r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
		return util.NewInvalidInputError(
			"Failed to report workflow: reported identity does not match the stored workflow")
	}
	return nil
}

func (r *ResourceManager) validateStoredOrAdoptRetryWorkflowReportIdentity(
	run *model.Run,
	reportedWorkflow util.ExecutionSpec,
) (bool, error) {
	storedIdentity, err := r.storedWorkflowIdentityForRun(run)
	if err != nil {
		return false, err
	}
	if storedWorkflowMatchesIdentity(storedIdentity, reportedWorkflow) {
		return false, nil
	}
	if retryWorkflowMatchesActiveClaim(run, storedIdentity, reportedWorkflow) {
		return true, nil
	}
	r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
	return false, util.NewInvalidInputError(
		"Failed to report workflow: reported identity does not match the stored workflow")
}

func (r *ResourceManager) deleteLiveWorkflow(ctx context.Context, workflow util.ExecutionSpec) error {
	metadata := workflow.ExecutionObjectMeta()
	uid := metadata.UID
	if uid == "" {
		return util.NewInvalidInputError("Failed to delete workflow: live workflow UID is empty")
	}
	preconditions := &v1.Preconditions{UID: &uid}
	if metadata.ResourceVersion != "" {
		resourceVersion := metadata.ResourceVersion
		preconditions.ResourceVersion = &resourceVersion
	}
	return r.getWorkflowClient(workflow.ExecutionNamespace()).Delete(
		ctx,
		workflow.ExecutionName(),
		v1.DeleteOptions{Preconditions: preconditions},
	)
}

func (r *ResourceManager) resolveRecurringWorkflowReport(jobID, workflowNamespace string) (*model.Job, string, string, error) {
	job, err := r.GetJob(jobID)
	if err != nil {
		return nil, "", "", util.Wrapf(err, "Failed to retrieve recurring run %s", jobID)
	}
	experimentID := job.ExperimentId
	namespace := job.Namespace

	// Legacy job rows can rely on resource references rather than columns.
	if experimentID == "" {
		experimentRef, err := r.resourceReferenceStore.GetResourceReference(jobID, model.JobResourceType, model.ExperimentResourceType)
		if err != nil {
			// Only a missing job proves that a reported workflow is orphaned.
			// A job whose legacy ownership reference is absent is inconsistent
			// storage and must be retried/repaired rather than interpreted as
			// permission to garbage-collect a live workflow.
			return nil, "", "", util.NewInternalServerError(
				err,
				"Failed to retrieve the experiment ID for the job %v that created the run",
				jobID,
			)
		}
		experimentID = experimentRef.ReferenceUUID
		if r.IsEmptyNamespace(namespace) {
			if namespaceRef, err := r.resourceReferenceStore.GetResourceReference(jobID, model.JobResourceType, model.NamespaceResourceType); err == nil {
				namespace = namespaceRef.ReferenceUUID
			}
		}
	}
	if experimentID == "" {
		experimentID, err = r.GetDefaultExperimentId()
		if err != nil {
			return nil, "", "", util.NewInternalServerError(err, "Failed to fetch the default experiment for recurring run %s", jobID)
		}
	}
	namespace, err = r.resolveWorkflowReportNamespace(
		"recurring run", jobID, namespace, experimentID, workflowNamespace)
	if err != nil {
		return nil, "", "", err
	}

	// ReportWorkflowResource copies this PipelineSpec into every run it creates,
	// so an unresolved parent yields runs the pipeline_id filter cannot find. A
	// lookup failure is logged, not returned: reporting the workflow matters more.
	if job.PipelineId == "" && job.PipelineVersionId != "" {
		if version, err := r.pipelineStore.GetPipelineVersion(job.PipelineVersionId); err != nil {
			glog.Warningf("Failed to resolve the parent pipeline of version %s for recurring run %s: %v",
				job.PipelineVersionId, jobID, err)
		} else {
			job.PipelineId = version.PipelineId
		}
	}

	return job, experimentID, namespace, nil
}

func (r *ResourceManager) validateWorkflowReportNamespace(resourceType, resourceID, expectedNamespace, workflowNamespace, executionName string) error {
	if r.IsEmptyNamespace(expectedNamespace) {
		r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
		return util.NewInvalidInputError(
			"Failed to report workflow: owning namespace cannot be determined",
		)
	}
	if expectedNamespace != workflowNamespace {
		r.recordWorkflowReportRejection(workflowReportRejectionNamespaceMismatch)
		glog.Warningf("Rejecting workflow namespace mismatch: resourceType=%q resourceID=%q expectedNamespace=%q reportedNamespace=%q executionName=%q",
			resourceType, resourceID, expectedNamespace, workflowNamespace, executionName)
		return util.NewInvalidInputError(
			"Failed to report workflow: reported namespace does not match owning resource")
	}
	return nil
}

func (r *ResourceManager) validateWorkflowReportName(runID, expectedName, reportedName string) error {
	if expectedName == "" || expectedName != reportedName {
		r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
		glog.Warningf(
			"Rejecting workflow name mismatch: runID=%q expectedName=%q reportedName=%q",
			runID, expectedName, reportedName)
		return util.NewInvalidInputError(
			"Failed to report workflow: reported name does not match owning run")
	}
	return nil
}

func (r *ResourceManager) validateWorkflowReportRecurringRun(
	ctx context.Context,
	run *model.Run,
	reportedRecurringRunID string,
	execSpec util.ExecutionSpec,
) error {
	runID := run.UUID
	expectedRecurringRunID := run.RecurringRunId
	if expectedRecurringRunID == reportedRecurringRunID {
		return nil
	}

	// Kubernetes removes a dependent Workflow's owner reference when its
	// ScheduledWorkflow is deleted with orphan propagation. Accept that one
	// asymmetric case only after the job row is gone and the report still
	// identifies the live Workflow object stored for this run.
	if expectedRecurringRunID != "" && reportedRecurringRunID == "" {
		_, jobErr := r.GetJob(expectedRecurringRunID)
		switch {
		case jobErr == nil:
			r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
			return util.NewInvalidInputError(
				"Failed to report workflow: recurring-run owner is missing while the recurring run still exists")
		case !util.IsUserErrorCodeMatch(jobErr, codes.NotFound):
			r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
			return util.Wrapf(jobErr,
				"Failed to verify orphaned workflow ownership for run %s", runID)
		}

		liveWorkflow, liveErr := r.getWorkflowClient(execSpec.ExecutionNamespace()).Get(
			ctx, execSpec.ExecutionName(), v1.GetOptions{})
		if liveErr != nil {
			if !util.IsNotFound(liveErr) {
				r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
				return util.NewUnavailableServerError(liveErr,
					"Cannot verify orphaned workflow ownership for run %s - will retry", runID)
			}
			// The persistence agent may have read the terminal orphan immediately
			// before TTL collection or manual deletion. The job row is already
			// gone, so accept only the exact immutable object stored for this run;
			// the caller's normal terminal-NotFound path will then persist the
			// snapshot before returning the final NotFound signal.
			if execSpec.ExecutionStatus().IsInFinalState() {
				if err := r.validateStoredWorkflowReportIdentity(run, execSpec); err != nil {
					return err
				}
				return nil
			}
			r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
			return util.NewInvalidInputError(
				"Failed to report workflow: orphaned workflow identity cannot be verified")
		}

		reportedMeta := execSpec.ExecutionObjectMeta()
		liveMeta := liveWorkflow.ExecutionObjectMeta()
		if reportedMeta.UID != "" &&
			liveMeta.UID != "" &&
			reportedMeta.UID == liveMeta.UID &&
			liveMeta.Labels[util.LabelKeyWorkflowRunId] == runID &&
			liveWorkflow.ScheduledWorkflowUUIDAsStringOrEmpty() == "" {
			return nil
		}
	}

	r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
	glog.Warningf(
		"Rejecting workflow recurring-run mismatch: runID=%q expectedRecurringRunID=%q reportedRecurringRunID=%q",
		runID, expectedRecurringRunID, reportedRecurringRunID)
	return util.NewInvalidInputError(
		"Failed to report workflow: reported owner does not match owning run")
}

func (r *ResourceManager) validateRecurringRunAfterCreate(
	run *model.Run,
	expectedRecurringRunID,
	expectedExperimentID,
	expectedNamespace string,
	workflow util.ExecutionSpec,
) error {
	if run == nil {
		return util.NewInternalServerError(
			errors.New("run store returned an empty run"),
			"Failed to validate recurring run after creation")
	}
	runNamespace, err := r.resolveWorkflowReportNamespace(
		"run", run.UUID, run.Namespace, run.ExperimentId, workflow.ExecutionNamespace())
	if err != nil {
		r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
		return err
	}
	if runNamespace != expectedNamespace ||
		run.RecurringRunId != expectedRecurringRunID ||
		run.ExperimentId != expectedExperimentID ||
		run.K8SName != workflow.ExecutionName() {
		r.recordWorkflowReportRejection(workflowReportRejectionIdentityMismatch)
		glog.Warningf(
			"Rejecting recurring workflow after run creation conflict: runID=%q recurringRunID=%q experimentID=%q namespace=%q workflowName=%q",
			run.UUID, run.RecurringRunId, run.ExperimentId, runNamespace, run.K8SName)
		return util.NewInvalidInputError(
			"Failed to report workflow: persisted run ownership does not match recurring run")
	}
	if err := r.validateWorkflowReportNamespace(
		"run", run.UUID, runNamespace, workflow.ExecutionNamespace(), workflow.ExecutionName()); err != nil {
		return err
	}
	// CreateRun returns an existing row when a concurrent report wins the
	// recurring-run insert. Mutable owner fields and the Workflow name can all
	// match across a same-name Kubernetes replacement, so bind the returned row
	// to the already-live-verified Workflow's immutable UID before accepting it.
	return r.validateStoredWorkflowReportIdentity(run, workflow)
}

func (r *ResourceManager) recordWorkflowReportRejection(reason string) {
	if r.options != nil && r.options.CollectMetrics {
		workflowReportRejectedCounter.WithLabelValues(reason).Inc()
	}
}

// recordWorkflowReportLiveLookupRejection counts only live-object lookup
// failures that make the current report permanently unusable. A transient
// Kubernetes read failure is retried, and a terminal NotFound may be accepted
// through stored identity validation, so callers invoke this only after
// deciding to return the lookup error.
func (r *ResourceManager) recordWorkflowReportLiveLookupRejection(err error) {
	if util.IsUserErrorCodeMatch(err, codes.NotFound) {
		r.recordWorkflowReportRejection(workflowReportRejectionOwnershipUnresolved)
	}
}

func terminalWorkflowReportDeferredError(runID string, execSpec util.ExecutionSpec, reason string) error {
	return util.NewUnavailableServerError(
		errors.New(reason),
		"Skipping terminal workflow report for run %s workflow %s: %s",
		runID,
		execSpec.ExecutionName(),
		reason,
	)
}

// retryClaimGracePeriod bounds how long a retry claim without a matching
// workflow write is trusted. RetryRun's claim-to-workflow-update window is
// bounded by a handful of client-side retries (seconds), so a claim this old
// with no workflow carrying its generation means the retry crashed mid-flight.
// Shared with ClaimRunForRetry's abandoned-claim takeover so both recovery
// paths age out together.
func retryClaimGracePeriod() time.Duration {
	return time.Duration(storage.RetryClaimGraceSeconds) * time.Second
}

func (r *ResourceManager) repairLegacyStoredWorkflowIdentityBeforeRetryReconcile(
	ctx context.Context,
	run *model.Run,
	live util.ExecutionSpec,
	storedIdentity storedWorkflowIdentity,
) (storedWorkflowIdentity, error) {
	if storedIdentity.uid != "" || common.IsMultiUserMode() {
		return storedIdentity, nil
	}

	runID := run.UUID
	legacySingleUserRow := r.IsEmptyNamespace(run.Namespace)
	modelNamespace := run.Namespace
	if storedIdentity.namespace != "" {
		modelNamespace = storedIdentity.namespace
	}
	runNamespace, err := r.resolveWorkflowReportNamespace(
		"run", runID, modelNamespace, run.ExperimentId, live.ExecutionNamespace())
	if err != nil {
		return storedIdentity, err
	}
	if err := r.validateWorkflowReportNamespace(
		"run", runID, runNamespace, live.ExecutionNamespace(), live.ExecutionName()); err != nil {
		return storedIdentity, err
	}
	if run.K8SName != "" && run.K8SName != live.ExecutionName() && storedIdentity.name != live.ExecutionName() {
		return storedIdentity, r.validateWorkflowReportName(runID, run.K8SName, live.ExecutionName())
	}
	scheduledWorkflowID := run.RecurringRunId
	scheduledWorkflowName, err := r.recurringWorkflowNameForReport(scheduledWorkflowID)
	if err != nil {
		return storedIdentity, err
	}
	verifiedLive, err := r.validateLiveWorkflowReportIdentity(
		ctx, live, live, runID, scheduledWorkflowID, scheduledWorkflowName, false)
	if err != nil {
		return storedIdentity, err
	}

	expectedWorkflowRuntimeManifest := run.WorkflowRuntimeManifest
	expectedPipelineRuntimeManifest := run.PipelineRuntimeManifest
	expectedStoredWorkflowIdentityManifest := storedWorkflowIdentityManifest(run)
	expectedState := run.State

	// Repair only validated identity fields on the retained terminal
	// manifest. Saving verifiedLive wholesale would replace Failed/Error
	// node data with an empty placeholder (or other live) snapshot when
	// retry creates a status-free CR after the original Workflow is gone.
	storedManifest := string(run.WorkflowRuntimeManifest)
	if storedManifest == "" {
		storedManifest = string(run.PipelineRuntimeManifest)
	}
	storedSpec, parseErr := util.NewExecutionSpecJSON(util.CurrentExecutionType(), []byte(storedManifest))
	if parseErr != nil {
		return storedIdentity, util.Wrapf(parseErr,
			"Failed to parse stored workflow while repairing legacy identity for run %s", runID)
	}
	if err := copyStoredWorkflowIdentityFields(storedSpec, verifiedLive); err != nil {
		return storedIdentity, util.Wrapf(err,
			"Failed to copy legacy workflow identity for run %s", runID)
	}

	run.K8SName = verifiedLive.ExecutionName()
	if legacySingleUserRow {
		run.Namespace = verifiedLive.ExecutionNamespace()
	}
	run.WorkflowRuntimeManifest = model.LargeText(storedSpec.ToStringForStore())

	updated, err := r.runStore.UpdateRunFromWorkflow(
		run,
		expectedState,
		expectedWorkflowRuntimeManifest,
		expectedPipelineRuntimeManifest,
	)
	if err != nil {
		return storedIdentity, err
	}
	if !updated {
		return storedIdentity, util.NewUnavailableServerError(
			errors.New("stored run changed while repairing legacy workflow identity"),
			"Failed to repair legacy workflow identity for run %s before retry reconciliation - try again later",
			runID,
		)
	}
	r.storedWorkflowIdentities.replaceAfterPersist(
		runID,
		sha256.Sum256([]byte(expectedStoredWorkflowIdentityManifest)),
		storedWorkflowIdentity{
			name:            verifiedLive.ExecutionName(),
			namespace:       verifiedLive.ExecutionNamespace(),
			uid:             verifiedLive.ExecutionObjectMeta().UID,
			retryGeneration: run.RetryGeneration,
			manifestDigest:  sha256.Sum256([]byte(run.WorkflowRuntimeManifest)),
		},
	)
	return r.storedWorkflowIdentityForRun(run)
}

func liveWorkflowOwnedForRetryReconcile(
	runID string,
	storedUID types.UID,
	claimGeneration int64,
	claimNonce string,
	live util.ExecutionSpec,
) bool {
	liveMeta := live.ExecutionObjectMeta()
	if liveMeta == nil {
		return false
	}
	if liveMeta.Labels[util.LabelKeyWorkflowRunId] != runID {
		return false
	}
	if storedUID != "" && liveMeta.UID == storedUID {
		return true
	}
	if retryWorkflowActivatedForClaim(liveMeta, claimGeneration, claimNonce) {
		return true
	}
	// A status-free retry placeholder may exist under a fresh UID while the
	// claim-generation annotation is applied on the activating update. Only
	// treat it as owned when the placeholder carries this run's claim marker —
	// a foreign suspended same-name Workflow with a spoofed run label is not
	// owned. Ownership authorizes resume/update, not success-without-activation.
	if claimGeneration > 0 &&
		storedUID != "" &&
		liveMeta.UID != storedUID &&
		retryWorkflowOwnedPlaceholderForClaim(live, runID, claimGeneration, claimNonce) {
		return true
	}
	return false
}

// retryWorkflowActivatedForClaim reports whether meta carries this claim's
// activation-generation annotation. When nonce is set, it must also match
// (generation alone is forgeable). Empty nonce is the pre-upgrade claim shape:
// callers that authorize adoption must also verify immutable UID ownership via
// retryWorkflowActivatedForExpiredClaim.
func retryWorkflowActivatedForClaim(meta *v1.ObjectMeta, generation int64, nonce string) bool {
	if generation <= 0 || meta == nil || reportedRetryGeneration(meta) != generation {
		return false
	}
	if nonce == "" {
		return true
	}
	return util.RetryClaimNonceMatches(meta, nonce)
}

// retryWorkflowActivatedForExpiredClaim reports whether live is the in-flight
// retry for an expired claim. Modern claims require generation+nonce.
// Pre-nonce upgrade claims also require the live immutable UID to match the
// stored run so a foreign same-name Workflow cannot be adopted.
func retryWorkflowActivatedForExpiredClaim(run *model.Run, storedUID types.UID, live util.ExecutionSpec) bool {
	if run == nil || live == nil {
		return false
	}
	meta := live.ExecutionObjectMeta()
	if !retryWorkflowActivatedForClaim(meta, run.RetryGeneration, run.RetryClaimNonce) {
		return false
	}
	if run.RetryClaimNonce != "" {
		return true
	}
	return storedUID != "" && meta != nil && meta.UID == storedUID
}

// storedRunManifestIsTerminal reports whether the durable runtime snapshot is
// already Failed/Error/Succeeded (used to refuse unactivated placeholder reports).
func storedRunManifestIsTerminal(run *model.Run) bool {
	if run == nil {
		return false
	}
	storedManifest := string(run.WorkflowRuntimeManifest)
	if storedManifest == "" {
		storedManifest = string(run.PipelineRuntimeManifest)
	}
	if storedManifest == "" {
		return false
	}
	storedSpec, err := util.NewExecutionSpecJSON(util.CurrentExecutionType(), []byte(storedManifest))
	if err != nil {
		return false
	}
	return storedSpec.ExecutionStatus().IsInFinalState()
}

// retryWorkflowOwnedPlaceholderForClaim reports whether live is a suspended
// retry placeholder owned by this run/generation/nonce via the placeholder-
// claim marker, but not yet activated (no matching retry-generation annotation).
// Ownership authorizes resume; it must not be treated as retry success.
func retryWorkflowOwnedPlaceholderForClaim(live util.ExecutionSpec, runID string, generation int64, nonce string) bool {
	if live == nil || generation <= 0 || nonce == "" {
		return false
	}
	meta := live.ExecutionObjectMeta()
	if meta == nil || retryWorkflowActivatedForClaim(meta, generation, nonce) {
		return false
	}
	return !live.ExecutionStatus().IsInFinalState() &&
		retryWorkflowIsSuspendedPlaceholder(live) &&
		util.RetryPlaceholderClaimMatches(meta, runID, generation, nonce)
}

// resumeRetryPlaceholderActivation hydrates the retry spec, adopts the
// placeholder identity, and issues the activating Update (clear suspend, set
// generation). Callers must not persist the suspended placeholder as success.
func (r *ResourceManager) resumeRetryPlaceholderActivation(
	ctx context.Context,
	namespace string,
	run *model.Run,
	retrySpec util.ExecutionSpec,
	placeholder util.ExecutionSpec,
) (util.ExecutionSpec, error) {
	if run == nil || retrySpec == nil || placeholder == nil {
		return nil, util.NewInternalServerError(fmt.Errorf("missing retry activation inputs"),
			"Failed to resume retry placeholder activation")
	}
	claimGeneration := run.RetryGeneration
	if claimGeneration <= 0 {
		return nil, util.NewInternalServerError(fmt.Errorf("invalid retry generation %d", claimGeneration),
			"Failed to resume retry placeholder activation for run %s", run.UUID)
	}
	if run.RetryClaimNonce == "" {
		return nil, util.NewInternalServerError(fmt.Errorf("missing retry claim nonce"),
			"Failed to resume retry placeholder activation for run %s", run.UUID)
	}
	retrySpec.SetAnnotations(util.AnnotationKeyRetryGeneration, strconv.FormatInt(claimGeneration, 10))
	retrySpec.SetAnnotations(util.AnnotationKeyRetryClaimNonce, run.RetryClaimNonce)
	if err := retrySpec.Hydrate(ctx); err != nil {
		return nil, err
	}
	retrySpec.SetVersion(placeholder.Version())
	adoptExecutionIdentity(retrySpec, placeholder)
	// Keep a TerminateRun patch issued against this claim's placeholder.
	claimCanceled, cancelLookupErr := retryClaimWasCanceled(r, run.UUID, run)
	if cancelLookupErr != nil {
		return nil, cancelLookupErr
	}
	preserveLiveTerminationPatch(retrySpec, placeholder, claimCanceled)
	if err := retrySpec.Dehydrate(ctx); err != nil {
		return nil, err
	}
	updated, err := r.getWorkflowClient(namespace).Update(ctx, retrySpec, v1.UpdateOptions{})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// persistAdoptedRetryWorkflow writes an already-applied retry workflow (activated
// or freshly resumed) to the run row and notifies plugins, matching the normal
// retry success path. Terminal workflows are hydrated fail-closed before persist
// so the durable snapshot does not depend on Argo offload GC.
func (r *ResourceManager) persistAdoptedRetryWorkflow(
	ctx context.Context,
	run *model.Run,
	namespace string,
	adopted util.ExecutionSpec,
) error {
	if adopted.ExecutionStatus().IsInFinalState() {
		if err := adopted.Hydrate(ctx); err != nil {
			return util.Wrapf(err,
				"Failed to hydrate adopted retry workflow node status before persisting run %s", run.UUID)
		}
	}
	condition := string(adopted.ExecutionStatus().Condition())
	run.Conditions = condition
	run.State = model.RuntimeState(condition).ToV2()
	run.FinishedAtInSec = adopted.ExecutionStatus().FinishedAt()
	run.WorkflowRuntimeManifest = model.LargeText(adopted.ToStringForStore())
	run.K8SName = adopted.ExecutionName()
	// The crashed retry may not have reached plugin notification, so adoption
	// fires it (mirrors the normal retry path); delivery is documented as
	// at-least-once and handlers deduplicate on (RunID, RetryGeneration).
	if run.PluginsOutputString != nil && *run.PluginsOutputString != "" {
		if pr, prErr := apiserverPlugins.ModelToPersistedRun(run, namespace); prErr == nil {
			r.pluginDispatcher.OnRunRetry(ctx, pr)
		}
	}
	run.PluginsOutputString = nil
	updated, updateError := r.runStore.UpdateRunIfClaimStillPending(run)
	if updateError != nil {
		return util.NewInternalServerError(updateError, "Failed to adopt in-flight retry for run %s", run.UUID)
	}
	if !updated {
		compatible, checkErr := r.retryPersistTracksReplacement(run.UUID, run.RetryGeneration, adopted)
		if checkErr != nil {
			return util.NewInternalServerError(checkErr,
				"Failed to verify adopted retry persist for run %s after CAS miss", run.UUID)
		}
		if !compatible {
			return util.NewUnavailableServerError(
				fmt.Errorf("adopted retry workflow does not match stored run after CAS miss"),
				"Adopted retry workflow for run %s is live but the run row does not track it yet - try again later", run.UUID)
		}
		glog.Warningf("Adopted retry persist for run %s generation %d lost the CAS race to a concurrent report that already tracks the replacement; leaving stored row unchanged",
			run.UUID, run.RetryGeneration)
	}
	r.storedWorkflowIdentities.delete(run.UUID)
	return nil
}

func retryWorkflowIsSuspendedPlaceholder(live util.ExecutionSpec) bool {
	workflow, ok := live.(*util.Workflow)
	if !ok || workflow.Spec.Suspend == nil {
		return false
	}
	return *workflow.Spec.Suspend
}

func retryReconcileForeignWorkflowNameConflict(
	runID string,
	storedUID types.UID,
	claimGeneration int64,
	claimNonce string,
	live util.ExecutionSpec,
) bool {
	// Any successfully observed Workflow at the target name that is not
	// verified as owned (including objects that lack the run label) is a
	// conflict. NotFound is handled by callers before invoking this helper.
	return !liveWorkflowOwnedForRetryReconcile(runID, storedUID, claimGeneration, claimNonce, live)
}

// isAmbiguousWorkflowMutationError reports Kubernetes write failures where the
// server may have applied the mutation despite the client observing an error
// (timeouts, overloaded API, connection resets mid-flight). Conflict /
// AlreadyExists after retries are NOT ambiguous for recovery: the follow-up
// Get can adopt or safely roll back.
func isAmbiguousWorkflowMutationError(err error) bool {
	for e := err; e != nil; e = stderrors.Unwrap(e) {
		if apierrors.IsConflict(e) || apierrors.IsAlreadyExists(e) {
			return false
		}
		if isTransientWorkflowReconcileError(e) {
			return true
		}
	}
	return false
}

// reportedRetryGeneration extracts the retry-generation annotation stamped by
// RetryRun. Workflows created before any retry (or before this annotation
// existed) return 0.
func reportedRetryGeneration(objMeta *v1.ObjectMeta) int64 {
	raw, ok := objMeta.Annotations[util.AnnotationKeyRetryGeneration]
	if !ok {
		return 0
	}
	generation, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		glog.Warningf("Ignoring malformed %s annotation %q", util.AnnotationKeyRetryGeneration, raw)
		return 0
	}
	return generation
}

// hasMalformedRetryGeneration reports whether the retry generation annotation
// is present but not an integer. reportedRetryGeneration reads such a value as
// 0, the same as a missing annotation, so callers that patch a Workflow must
// check this first.
func hasMalformedRetryGeneration(objMeta *v1.ObjectMeta) bool {
	raw, ok := objMeta.Annotations[util.AnnotationKeyRetryGeneration]
	if !ok {
		return false
	}
	_, err := strconv.ParseInt(raw, 10, 64)
	return err != nil
}

func (r *ResourceManager) workflowStillMatchesReportedVersion(
	ctx context.Context,
	execSpec util.ExecutionSpec,
) (util.ExecutionSpec, bool, error) {
	reportedVersion := execSpec.Version()
	if reportedVersion == "" {
		return nil, true, nil
	}

	currentWorkflow, err := r.getWorkflowClient(execSpec.ExecutionNamespace()).Get(ctx, execSpec.ExecutionName(), v1.GetOptions{})
	if err != nil {
		if util.IsNotFound(err) {
			// The workflow CR is already gone, e.g. deleted between the
			// persistence agent's read and this report. Proceed with the
			// reported terminal state so the run row is still finalized;
			// the persistedFinalState label step then surfaces the NotFound
			// signal to the caller after the database write.
			glog.Warningf(
				"Workflow %q was not found while verifying the reported version; proceeding with the reported terminal state",
				execSpec.ExecutionName(),
			)
			return nil, true, nil
		}
		return nil, false, util.Wrapf(err, "Failed to verify current workflow version while reporting completed workflow %s", execSpec.ExecutionName())
	}
	if currentWorkflow.Version() == reportedVersion {
		return currentWorkflow, true, nil
	}

	glog.Warningf(
		"Skip reporting terminal workflow state for workflow %q because the workflow changed before terminal reporting: reported resourceVersion=%q, current resourceVersion=%q",
		execSpec.ExecutionName(),
		reportedVersion,
		currentWorkflow.Version(),
	)
	return currentWorkflow, false, nil
}

func (r *ResourceManager) runStillMatchesReportedFinalState(runID string, state model.RuntimeState, finishedAtInSec int64) (bool, error) {
	currentRun, err := r.GetRun(runID)
	if err != nil {
		return false, util.Wrapf(err, "Failed to verify current state for completed workflow report on run %s", runID)
	}
	if currentRun.State == state && currentRun.FinishedAtInSec == finishedAtInSec {
		return true, nil
	}

	glog.Warningf(
		"Skip adding persistedFinalState label for run %q because the run changed while reporting the terminal workflow state: reported state=%q finishedAt=%d, current state=%q finishedAt=%d",
		runID,
		state,
		finishedAtInSec,
		currentRun.State,
		currentRun.FinishedAtInSec,
	)
	return false, nil
}

type jsonPatchOperation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// reterminateConflictAttempts bounds how often a status update that lands
// between reading and patching the Workflow is retried.
const reterminateConflictAttempts = 3

// reterminateCancelingWorkflow re-issues the termination patch when a run's
// cancellation was committed but its Workflow was never patched, for example
// because the API server stopped between the two writes. The live Workflow must
// match the stored UID and the run's retry generation. As in the persistence
// agent's image pull termination, the patch carries the live uid and
// resourceVersion as preconditions. Failures are logged, and the caller still
// returns Unavailable so the persistence agent reports again.
func (r *ResourceManager) reterminateCancelingWorkflow(
	ctx context.Context,
	run *model.Run,
	identity storedWorkflowIdentity,
	reported util.ExecutionSpec,
) {
	if run.State.ToV2() != model.RuntimeStateCancelling {
		return
	}

	name := identity.name
	namespace := identity.namespace
	if name == "" {
		name = reported.ExecutionName()
	}
	if namespace == "" {
		namespace = reported.ExecutionNamespace()
	}
	if name == "" || namespace == "" {
		return
	}
	terminatePatch, ok := util.GetTerminatePatch(util.CurrentExecutionType()).(map[string]interface{})
	if !ok {
		glog.Warningf("Skip re-terminating workflow for canceling run %q: unsupported execution type", run.UUID)
		return
	}

	wfClient := r.getWorkflowClient(namespace)
	for attempt := 1; attempt <= reterminateConflictAttempts; attempt++ {
		live, err := wfClient.Get(ctx, name, v1.GetOptions{})
		if err != nil {
			glog.Warningf(
				"Skip re-terminating workflow %q/%q for canceling run %q: failed to get the workflow: %v",
				namespace, name, run.UUID, err)
			return
		}
		if reason := reterminateSkipReason(run, identity, live); reason != "" {
			glog.Infof("Skip re-terminating workflow %q/%q for canceling run %q: %s", namespace, name, run.UUID, reason)
			return
		}

		patch := map[string]interface{}{
			"metadata": map[string]interface{}{
				"uid":             string(live.ExecutionObjectMeta().UID),
				"resourceVersion": live.Version(),
			},
		}
		for key, value := range terminatePatch {
			patch[key] = value
		}
		patchBytes, err := json.Marshal(patch)
		if err != nil {
			glog.Warningf("Skip re-terminating workflow for canceling run %q: failed to marshal the patch: %v", run.UUID, err)
			return
		}
		_, err = wfClient.Patch(ctx, name, types.MergePatchType, patchBytes, v1.PatchOptions{})
		if err == nil {
			glog.Infof("Re-terminated workflow %q/%q of canceling run %q", namespace, name, run.UUID)
			return
		}
		if !apierrors.IsConflict(err) {
			glog.Warningf("Failed to re-terminate workflow %q/%q of canceling run %q: %v", namespace, name, run.UUID, err)
			return
		}
	}
	glog.Warningf(
		"Failed to re-terminate workflow %q/%q of canceling run %q: it changed during %d attempts; the next report retries",
		namespace, name, run.UUID, reterminateConflictAttempts)
}

// reterminateSkipReason returns why the live Workflow must not be re-terminated
// for run, or "" when the patch may be sent.
func reterminateSkipReason(run *model.Run, identity storedWorkflowIdentity, live util.ExecutionSpec) string {
	liveUID := live.ExecutionObjectMeta().UID
	switch {
	case identity.uid == "":
		return "the run has no stored workflow UID"
	case identity.uid != liveUID:
		return fmt.Sprintf("live workflow UID %q does not match stored UID %q", liveUID, identity.uid)
	case hasMalformedRetryGeneration(live.ExecutionObjectMeta()):
		return "the workflow retry generation annotation is malformed"
	case reportedRetryGeneration(live.ExecutionObjectMeta()) != run.RetryGeneration:
		return fmt.Sprintf("workflow retry generation does not match run retry generation %d", run.RetryGeneration)
	case live.ExecutionStatus().IsInFinalState() || live.IsTerminating():
		return "the workflow is already final or terminating"
	case live.Version() == "":
		return "the workflow has no resourceVersion"
	}
	return ""
}

// Adds a label only if the workflow still matches the object that reported the
// terminal state. This prevents a stale terminal report from labeling a retried
// workflow after RetryRun has updated the same workflow name back to Running.
func addWorkflowLabelIfWorkflowUnchanged(
	ctx context.Context,
	wfClient util.ExecutionInterface,
	name string,
	expectedResourceVersion string,
	labelKey string,
	labelValue string,
) (bool, error) {
	patchObj := []jsonPatchOperation{}
	if expectedResourceVersion != "" {
		patchObj = append(patchObj, jsonPatchOperation{
			Op:    "test",
			Path:  "/metadata/resourceVersion",
			Value: expectedResourceVersion,
		})
	}
	patchObj = append(patchObj, jsonPatchOperation{
		Op:    "add",
		Path:  "/metadata/labels/" + escapeJSONPointerPathPart(labelKey),
		Value: labelValue,
	})

	patch, err := json.Marshal(patchObj)
	if err != nil {
		return false, util.NewInternalServerError(err, "Unexpected error while marshaling a patch object")
	}

	operation := func() error {
		_, err = wfClient.Patch(ctx, name, types.JSONPatchType, patch, v1.PatchOptions{})
		if apierrors.IsConflict(err) {
			return backoff.Permanent(err)
		}
		return err
	}
	err = backoff.Retry(operation, newStandardBackoffPolicy())
	if permanentErr, ok := err.(*backoff.PermanentError); ok {
		err = permanentErr.Err
	}
	if apierrors.IsConflict(err) {
		glog.Warningf("Skip adding workflow label %q to workflow %q because the workflow changed while reporting the terminal state", labelKey, name)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func escapeJSONPointerPathPart(pathPart string) string {
	return strings.ReplaceAll(strings.ReplaceAll(pathPart, "~", "~0"), "/", "~1")
}

// Updates a recurring run with a scheduled workflow CR.
func (r *ResourceManager) ReportScheduledWorkflowResource(swf *util.ScheduledWorkflow) error {
	// Verify the job exists
	job, err := r.GetJob(string(swf.UID))
	if err != nil {
		return util.Wrapf(err, "Failed to report scheduled workflow due to error retrieving recurring run %s", string(swf.UID))
	}
	if common.IsMultiUserMode() {
		if job.K8SName != swf.Name || job.Namespace != swf.Namespace {
			return util.NewPermissionDeniedError(fmt.Errorf("ScheduledWorkflow identity differs from its job"), "Cannot report a different recurring run")
		}
		return r.jobStore.UpdateJobStatus(swf)
	}
	// Serialize validation and reporting with API mode writes. A live read before
	// acquiring the row lock would still allow a completed Disable to be undone
	// by a report that observed the preceding enabled generation.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.jobStore.UpdateJobWithGuard(ctx, swf, func(ctx context.Context) (bool, error) {
		current, err := r.getScheduledWorkflowClient(swf.Namespace).Get(ctx, swf.Name, v1.GetOptions{})
		if err != nil {
			return false, util.Wrap(err, "Failed to verify live ScheduledWorkflow before reporting recurring run")
		}
		if current == nil || current.UID != swf.UID || current.Name != swf.Name || current.Namespace != swf.Namespace {
			return false, util.NewInvalidInputError("ScheduledWorkflow identity changed before reporting recurring run %s", swf.UID)
		}
		if current.Generation != swf.Generation {
			glog.Infof("Skipping stale ScheduledWorkflow report for recurring run %s: reported generation %d, live generation %d", swf.UID, swf.Generation, current.Generation)
			return false, nil
		}
		return true, nil
	})
}

// Returns a workflow template based on the manifest in the following priority:
// 1. Pipeline spec manifest from an existing pipeline version,
// 2. IR pipeline spec manifest provided by a user.
// If an existing pipeline version is found, the referenced pipeline and pipeline version are updated.
// Persist only the selected source manifest, not unused client-supplied alternatives.
func (r *ResourceManager) fetchTemplateFromPipelineSpec(ctx context.Context, pipelineSpec *model.PipelineSpec) (template.Template, string, error) {
	manifest := ""
	pipelineVersion, err := r.fetchPipelineVersionFromPipelineSpec(*pipelineSpec)
	if err != nil {
		return nil, "", util.Wrapf(err, "Failed to fetch a template due to error retrieving pipeline version")
	} else if pipelineVersion != nil {
		// Update references to the existing pipeline version
		pipelineSpec.PipelineId = pipelineVersion.PipelineId
		pipelineSpec.PipelineVersionId = pipelineVersion.UUID
		pipelineSpec.PipelineName = pipelineVersion.Name
		// Fetch the template from PipelineSpec field or the corresponding YAML file
		tempBytes, _, err := r.fetchTemplateFromPipelineVersion(ctx, pipelineVersion)
		if err != nil {
			return nil, "", util.Wrapf(err, "Failed to fetch a template due invalid manifest in pipeline version %v", pipelineSpec.PipelineVersionId)
		}
		manifest = string(tempBytes)
	} else {
		// Read the provided manifest and fail if it is empty
		manifest = string(pipelineSpec.PipelineSpecManifest)
		if manifest == "" {
			return nil, "", util.NewInvalidInputError("Failed to fetch a template with an empty pipeline spec manifest")
		}
	}
	// Apply the run's enable_caching override after resolving the pipeline
	// version. The rewritten manifest is stored with the run or recurring run
	// and is what the driver reads; the pipeline version is not modified.
	effectiveManifest, err := template.ApplyCachingOverride([]byte(manifest), pipelineSpec.EnableCaching)
	if err != nil {
		return nil, "", err
	}
	manifest = string(effectiveManifest)
	templateOptions := template.TemplateOptions{
		CacheDisabled:          r.options.CacheDisabled,
		DefaultWorkspace:       r.options.DefaultWorkspace,
		MLPipelineTLSEnabled:   r.options.MLPipelineTLSEnabled,
		DefaultRunAsUser:       r.options.DefaultRunAsUser,
		DefaultRunAsGroup:      r.options.DefaultRunAsGroup,
		DefaultRunAsNonRoot:    r.options.DefaultRunAsNonRoot,
		DefaultHostUsers:       r.options.DefaultHostUsers,
		DefaultPVCStorageClass: r.options.DefaultPVCStorageClass,
	}
	tmpl, err := template.New([]byte(manifest), templateOptions)
	if err != nil {
		return nil, "", util.Wrap(err, "Failed to fetch a template with an invalid pipeline spec manifest")
	}
	pipelineSpec.PipelineSpecManifest = model.LargeText(manifest)
	pipelineSpec.WorkflowSpecManifest = ""
	return tmpl, manifest, nil
}

// Older records may retain a client-supplied V2 manifest even though creation
// selected a referenced V1 workflow. Only the exact pinned version can establish
// compiler provenance in that case; never fall back to the unused manifest or a
// pipeline's latest version. Without a reference, the inline pipeline manifest
// was authoritative, including legacy V2 jobs and recurring reports with both
// manifest fields populated.
func (r *ResourceManager) allowsCompilerPodSpecPatch(pipelineSpec model.PipelineSpec) (bool, error) {
	if pipelineSpec.PipelineSpecManifest == "" {
		return false, nil
	}
	manifest := []byte(pipelineSpec.PipelineSpecManifest)
	if pipelineSpec.PipelineVersionId != "" {
		version, err := r.GetPipelineVersion(pipelineSpec.PipelineVersionId)
		if util.IsUserErrorCodeMatch(err, codes.NotFound) {
			// A deleted source cannot prove the compiler exemption, but static
			// workflows may still run after normal identity inspection.
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if version.PipelineSpec == "" {
			// Creation persists the validated source in the version row. The
			// legacy object-store fallback can read a different pipeline-level
			// source, so it cannot establish provenance for this exemption.
			return false, nil
		}
		manifest = []byte(version.PipelineSpec)
	} else if pipelineSpec.PipelineId != "" || pipelineSpec.PipelineName != "" {
		// Reference-based creation saves a pin. Do not guess for older records
		// that lack one, since the referenced pipeline may have changed.
		return false, nil
	}
	tmpl, err := template.New(manifest, template.TemplateOptions{})
	if err != nil {
		return false, err
	}
	return tmpl.GetTemplateType() == template.V2, nil
}

func wrapFallbackContextError(readErr, ctxErr error, msg string) error {
	if stderrors.Is(readErr, ctxErr) {
		return util.Wrap(readErr, msg)
	}
	return fmt.Errorf("%s: %s: %w", msg, readErr.Error(), ctxErr)
}

// Fetches PipelineSpec as []byte array and a new URI of PipelineSpec.
// Returns empty string if PipelineSpec is found via PipelineSpecURI.
// It attempts to fetch PipelineSpec in the following order:
//  1. Directly read from pipeline versions's PipelineSpec field.
//  2. Fetch a yaml file from object store based on pipeline versions's PipelineSpecURI field.
//  3. Fetch a yaml file from object store based on pipeline versions's id.
//  4. Fetch a yaml file from object store based on pipeline's id.
func (r *ResourceManager) fetchTemplateFromPipelineVersion(ctx context.Context, pipelineVersion *model.PipelineVersion) ([]byte, string, error) {
	if len(pipelineVersion.PipelineSpec) != 0 {
		// Check pipeline spec string first
		bytes := []byte(pipelineVersion.PipelineSpec)
		return bytes, string(pipelineVersion.PipelineSpecURI), nil
	}

	// Try reading object store from pipeline_spec_uri
	template, errURI := r.readPipelineSpecFromObjectStore(ctx, string(pipelineVersion.PipelineSpecURI))
	if errURI == nil {
		return template, "", nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, "", wrapFallbackContextError(errURI, ctxErr, "Failed to read a file from pipeline_spec_uri")
	}

	// Try reading object store from pipeline_version_id
	versionKey := r.objectStore.GetPipelineKey(fmt.Sprint(pipelineVersion.UUID))
	template, errUUID := r.readPipelineSpecFromObjectStore(ctx, versionKey)
	if errUUID == nil {
		return template, versionKey, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, "", wrapFallbackContextError(errUUID, ctxErr, "Failed to read a file from OS with pipeline_version_id")
	}

	// Try reading object store from pipeline_id
	pipelineKey := r.objectStore.GetPipelineKey(fmt.Sprint(pipelineVersion.PipelineId))
	template, errPipelineID := r.readPipelineSpecFromObjectStore(ctx, pipelineKey)
	if errPipelineID == nil {
		return template, pipelineKey, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, "", wrapFallbackContextError(errPipelineID, ctxErr, "Failed to read a file from OS with pipeline_id")
	}

	return nil, "", util.Wrap(
		util.Wrap(
			util.Wrap(errURI, "Failed to read a file from pipeline_spec_uri"),
			util.Wrap(errUUID, "Failed to read a file from OS with pipeline_version_id").Error(),
		),
		util.Wrap(errPipelineID, "Failed to read a file from OS with pipeline_id").Error(),
	)
}

func (r *ResourceManager) readPipelineSpecFromObjectStore(ctx context.Context, filePath string) ([]byte, error) {
	reader, err := r.objectStore.GetFileReader(ctx, filePath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	limits, err := common.GetPipelineSizeLimits()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Invalid pipeline size limit configuration")
	}
	limitedReader := io.LimitReader(reader, int64(limits.SpecBytes)+1)
	pipelineSpec, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to read pipeline spec from %v", filePath)
	}
	if len(pipelineSpec) > limits.SpecBytes {
		return nil, common.NewSizeLimitError("pipeline_spec", int64(limits.SpecBytes), common.MaxPipelineSpecBytesEnv)
	}
	return pipelineSpec, nil
}

// Creates the default experiment entry.
func (r *ResourceManager) CreateDefaultExperiment(ctx context.Context, namespace string) (string, error) {
	// default_experiments holds a single global row, so it cannot record a
	// default per namespace. In multi-user mode the namespace's default is
	// resolved by name below instead; consulting the global id here would
	// return another namespace's experiment.
	if !common.IsMultiUserMode() {
		// First check that we don't already have a default experiment ID in the DB.
		defaultExperimentID, err := r.GetDefaultExperimentId()
		if err != nil {
			return "", util.Wrap(err, "Failed to check if default experiment exists")
		}
		// If default experiment ID is already present, don't fail, simply return.
		if defaultExperimentID != "" {
			glog.Infof("Default experiment already exists! ID: %v", defaultExperimentID)
			return defaultExperimentID, nil
		}
	}

	// Check if an experiment named Default already exists. Only a NotFound means it is absent;
	// any other error must not be mistaken for absence and trigger a create.
	defaultExperiment, err := r.experimentStore.GetExperimentByNameNamespace("Default", namespace)
	if err != nil && !util.IsUserErrorCodeMatch(err, codes.NotFound) {
		return "", util.Wrapf(err, "Failed to check for an existing default experiment in namespace %v", namespace)
	}
	if defaultExperiment == nil {
		// Creating the default is an experiment write, so it needs experiment
		// create permission. Reusing one that already exists does not, which
		// keeps callers that may only create runs working once it is present.
		if err := r.IsAuthorized(ctx, &authorizationv1.ResourceAttributes{
			Namespace: namespace,
			Verb:      common.RbacResourceVerbCreate,
			Group:     common.RbacPipelinesGroup,
			Version:   common.RbacPipelinesVersion,
			Resource:  common.RbacResourceTypeExperiments,
			// The explicit endpoint names the experiment it creates, so RBAC
			// grants narrowed to resourceNames ["Default"] must match here too.
			Name: "Default",
		}); err != nil {
			return "", util.Wrapf(err, "Failed to create the default experiment in namespace %v", namespace)
		}
		defaultExperiment, err = r.CreateExperiment(&model.Experiment{
			Name:         "Default",
			Description:  "All runs created without specifying an experiment will be grouped here.",
			Namespace:    namespace,
			StorageState: model.StorageStateAvailable,
		})
		if err != nil {
			// Lookup and create are not atomic, so concurrent first runs in a namespace can both
			// miss. The unique index on (Name, Namespace) rejects the loser; adopt the winner
			// rather than failing a valid request.
			if !util.IsUserErrorCodeMatch(err, codes.AlreadyExists) {
				return "", util.Wrap(err, "Failed to create the default experiment")
			}
			defaultExperiment, err = r.experimentStore.GetExperimentByNameNamespace("Default", namespace)
			if err != nil {
				return "", util.Wrapf(err, "Failed to fetch the default experiment created concurrently in namespace %v", namespace)
			}
		}
	}

	// Only single-user mode records the global default id; see above.
	if !common.IsMultiUserMode() {
		if err := r.SetDefaultExperimentId(defaultExperiment.UUID); err != nil {
			return "", util.Wrap(err, "Failed to set default experiment ID")
		}
	}

	glog.Infof("Default experiment is set. ID is: %v", defaultExperiment.UUID)
	return defaultExperiment.UUID, nil
}

// UpdateTask updates a task entry.
func (r *ResourceManager) UpdateTask(new *model.Task) (*model.Task, error) {
	if new == nil || new.UUID == "" {
		return r.taskStore.UpdateTask(new)
	}
	existing, err := r.taskStore.GetTask(new.UUID)
	if err != nil {
		return nil, err
	}
	if err := r.checkRunAllowsRuntimeWrites(existing.RunUUID); err != nil {
		return nil, err
	}
	if new.RunUUID != "" && new.RunUUID != existing.RunUUID {
		if err := r.checkRunAllowsRuntimeWrites(new.RunUUID); err != nil {
			return nil, err
		}
	}
	return r.taskStore.UpdateTask(new)
}

// ResolveArtifactPath resolves the object storage path for an artifact.
func (r *ResourceManager) ResolveArtifactPath(runID string, nodeID string, artifactName string) (string, error) {
	// No need to hydrate tasks for reading artifacts
	run, err := r.runStore.GetRun(runID, false)
	if err != nil {
		return "", err
	}
	if run.WorkflowRuntimeManifest == "" {
		return "", util.NewInvalidInputError("read artifact from run with v2 IR spec is not supported")
	}
	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.WorkflowRuntimeManifest))
	if err != nil {
		return "", util.NewInternalServerError(
			err, "failed to unmarshal workflow '%s'", run.WorkflowRuntimeManifest)
	}
	artifactPath := execSpec.ExecutionStatus().FindObjectStoreArtifactKeyOrEmpty(nodeID, artifactName)
	if artifactPath == "" {
		return "", util.NewResourceNotFoundError(
			"artifact", common.CreateArtifactPath(runID, nodeID, artifactName))
	}
	return artifactPath, nil
}

// ReadArtifact streams artifact content from object storage to the provided writer.
func (r *ResourceManager) ReadArtifact(ctx context.Context, runID string, nodeID string, artifactName string, writer io.Writer) error {
	artifactPath, err := r.ResolveArtifactPath(runID, nodeID, artifactName)
	if err != nil {
		return err
	}

	reader, err := r.objectStore.GetFileReader(ctx, artifactPath)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to get file reader for %v", artifactPath)
	}
	defer reader.Close()

	_, err = io.Copy(writer, reader)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to stream artifact content")
	}

	return nil
}

// ObjectStore returns the object store interface for direct access to object storage operations
func (r *ResourceManager) ObjectStore() storage.ObjectStore {
	return r.objectStore
}

// Fetches the default experiment id.
func (r *ResourceManager) GetDefaultExperimentId() (string, error) {
	return r.defaultExperimentStore.GetDefaultExperimentId()
}

// Sets the default experiment id.
func (r *ResourceManager) SetDefaultExperimentId(id string) error {
	return r.defaultExperimentStore.SetDefaultExperimentId(id)
}

// Checks if sample pipelines have been loaded.
func (r *ResourceManager) HaveSamplesLoaded() (bool, error) {
	return r.dBStatusStore.HaveSamplesLoaded()
}

// Reports that sample pipelines have been loaded.
func (r *ResourceManager) MarkSampleLoaded() error {
	return r.dBStatusStore.MarkSampleLoaded()
}

// Creates a pipeline version.
// PipelineSpec is stored as a sting inside PipelineVersion in v2beta1.
func (r *ResourceManager) CreatePipelineVersion(pv *model.PipelineVersion) (*model.PipelineVersion, error) {
	// Extract pipeline id
	pipelineId := pv.PipelineId
	if len(pipelineId) == 0 {
		return nil, util.NewInvalidInputError("Failed to create a pipeline version due to missing pipeline id")
	}

	// Fetch pipeline spec
	pipelineSpecBytes, pipelineSpecURI, err := r.fetchTemplateFromPipelineVersion(context.Background(), pv)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline version as template is broken")
	}
	pv.PipelineSpec = model.LargeText(string(pipelineSpecBytes))
	if pipelineSpecURI != "" {
		pv.PipelineSpecURI = model.LargeText(pipelineSpecURI)
	}

	// Create a template
	templateOptions := template.TemplateOptions{
		CacheDisabled:          r.options.CacheDisabled,
		DefaultWorkspace:       r.options.DefaultWorkspace,
		MLPipelineTLSEnabled:   r.options.MLPipelineTLSEnabled,
		DefaultRunAsUser:       r.options.DefaultRunAsUser,
		DefaultRunAsGroup:      r.options.DefaultRunAsGroup,
		DefaultRunAsNonRoot:    r.options.DefaultRunAsNonRoot,
		DefaultHostUsers:       r.options.DefaultHostUsers,
		DefaultPVCStorageClass: r.options.DefaultPVCStorageClass,
	}
	tmpl, err := template.New(pipelineSpecBytes, templateOptions)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline version due to template creation error")
	}

	// Validate pipeline's name in:
	// 1. IR pipeline spec
	// 2. display name must be non-empty
	pipelineSpecName := ""
	if tmpl.IsV2() {
		pipelineSpecName = tmpl.V2PipelineName()
		if err := common.ValidatePipelineName(pipelineSpecName); err != nil {
			return nil, err
		}
	}
	if pv.Name == "" {
		if pipelineSpecName == "" {
			return nil, util.NewInvalidInputError("pipeline version's name cannot be empty")
		}
		pv.Name = pipelineSpecName
	}

	if pv.DisplayName == "" {
		pv.DisplayName = pv.Name
	}

	// Parse parameters
	paramsJSON, err := tmpl.ParametersJSON()
	if err != nil {
		return nil, util.Wrap(err, "Failed to create a pipeline version due to error converting parameters to json")
	}
	pv.Parameters = model.LargeText(paramsJSON)
	pv.Status = model.PipelineVersionCreating
	pv.PipelineSpec = model.LargeText(string(tmpl.Bytes()))

	if err := model.ValidateTags(pv.Tags); err != nil {
		return nil, err
	}

	// Create a record in DB (tags are inserted in the same transaction to avoid deadlocks).
	version, err := r.pipelineStore.CreatePipelineVersion(pv)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create pipeline version in PipelineStore")
	}

	// After pipeline version being created in DB and pipeline file being
	// saved in minio server, set this pipeline version to status ready.
	version.Status = model.PipelineVersionReady
	err = r.pipelineStore.UpdatePipelineVersionStatus(version.UUID, version.Status)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to change the status of a new pipeline version with id %v", version.UUID)
	}
	return version, nil
}

// GetPipelineVersion returns a pipeline version by Id.
func (r *ResourceManager) GetPipelineVersion(pipelineVersionId string) (*model.PipelineVersion, error) {
	if pipelineVersion, err := r.pipelineStore.GetPipelineVersion(pipelineVersionId); err != nil {
		return nil, util.Wrapf(err, "Failed to get a pipeline version with id %v", pipelineVersionId)
	} else {
		return pipelineVersion, nil
	}
}

// GetPipelineVersionByName returns a pipeline version by pipeline ID and version name. Tags are loaded at the store level.
func (r *ResourceManager) GetPipelineVersionByName(pipelineID, versionName string) (*model.PipelineVersion, error) {
	pipelineVersion, err := r.pipelineStore.GetPipelineVersionByName(pipelineID, versionName)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to get a pipeline version with pipelineID=%v and name=%v", pipelineID, versionName)
	}
	return pipelineVersion, nil
}

// GetDefaultPipelineVersion returns the version used when a run does not name one. Tags are loaded at the store level.
func (r *ResourceManager) GetDefaultPipelineVersion(pipelineID string) (*model.PipelineVersion, error) {
	// Verify pipeline exists
	_, err := r.pipelineStore.GetPipeline(pipelineID)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get the default pipeline version as pipeline was not found")
	}

	defaultPipelineVersion, err := r.pipelineStore.GetDefaultPipelineVersion(pipelineID)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get the default pipeline version for a pipeline")
	}
	return defaultPipelineVersion, nil
}

// ListPipelineVersions returns a list of pipeline versions.
func (r *ResourceManager) ListPipelineVersions(pipelineID string, opts *list.Options, tagFilters ...map[string]string) ([]*model.PipelineVersion, int, string, error) {
	var resolvedTagFilters map[string]string
	if len(tagFilters) > 0 {
		resolvedTagFilters = tagFilters[0]
	}
	pipelineVersions, totalSize, nextPageToken, err := r.pipelineStore.ListPipelineVersions(pipelineID, opts, resolvedTagFilters)
	if err != nil {
		err = util.Wrapf(err, "Failed to list pipeline versions with pipeline id %v, options %v", pipelineID, opts)
	}
	return pipelineVersions, totalSize, nextPageToken, err
}

// Deletes a pipeline version and the corresponding PipelineSpec.
func (r *ResourceManager) DeletePipelineVersion(pipelineVersionId string) error {
	// Check if pipeline version exists
	_, err := r.pipelineStore.GetPipelineVersion(pipelineVersionId)
	if err != nil {
		return util.Wrapf(err, "Failed to delete pipeline version with id %v as it was not found", pipelineVersionId)
	}

	// Mark pipeline as deleting so it's not visible to user.
	err = r.pipelineStore.UpdatePipelineVersionStatus(pipelineVersionId, model.PipelineVersionDeleting)
	if err != nil {
		return util.Wrapf(err, "Failed to change the status of pipeline version id %v to DELETING", pipelineVersionId)
	}

	// Delete pipeline spec file and DB entry.
	// Not fail the request if this step failed. A background run will do the cleanup.
	// https://github.com/kubeflow/pipelines/issues/388
	// TODO(jingzhang36): For now (before exposing version API), we have only 1
	// file with both pipeline and version pointing to it;  so it is ok to do
	// the deletion as follows. After exposing version API, we can have multiple
	// versions and hence multiple files, and we shall improve performance by
	// either using async deletion in order for this method to be non-blocking
	// or or exploring other performance optimization tools provided by gcs.
	//

	// Delete the DB entry
	err = r.pipelineStore.DeletePipelineVersion(pipelineVersionId)
	if err != nil {
		glog.Errorf("%v", util.Wrapf(err, "Failed to delete a DB entry for pipeline version id %v", pipelineVersionId))
		return util.Wrapf(err, "Failed to delete a DB entry for pipeline version id %v", pipelineVersionId)
	}
	return nil
}

// Returns a template for a specified pipeline version id.
func (r *ResourceManager) GetPipelineVersionTemplate(pipelineVersionId string) ([]byte, error) {
	// Verify pipeline version exist
	pipelineVersion, err := r.pipelineStore.GetPipelineVersion(pipelineVersionId)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to get pipeline version template as pipeline version id %v was not found", pipelineVersionId)
	}

	// Fetch template []byte array
	if bytes, _, err := r.fetchTemplateFromPipelineVersion(context.Background(), pipelineVersion); err != nil {
		return nil, util.Wrapf(err, "Failed to get a template for pipeline version with id %v", pipelineVersionId)
	} else {
		return bytes, nil
	}
}

// Verifies whether the user identity, which is contained in the context object,
// can perform some action (verb) on a resource (resourceType/resourceName) living in the
// target namespace. If the returned error is nil, the authorization passes. Otherwise,
// authorization fails with a non-nil error.
func (r *ResourceManager) IsAuthorized(ctx context.Context, resourceAttributes *authorizationv1.ResourceAttributes) error {
	return r.isAuthorized(ctx, resourceAttributes, true)
}

func (r *ResourceManager) isAuthorized(ctx context.Context, resourceAttributes *authorizationv1.ResourceAttributes, allowSharedRead bool) error {
	if !common.IsMultiUserMode() {
		// Skip authz if not multi-user mode.
		return nil
	}

	if allowSharedRead && common.IsMultiUserSharedReadMode() &&
		(resourceAttributes.Verb == common.RbacResourceVerbGet ||
			resourceAttributes.Verb == common.RbacResourceVerbList) {
		glog.Infof("Multi-user shared read mode is enabled. Request allowed: %+v", resourceAttributes)
		return nil
	}

	glog.Info("Getting user identity")
	if ctx == nil {
		return util.NewUnauthenticatedError(errors.New("Context is nil"), "Authentication request failed")
	}
	// If the request header contains the user identity, requests are authorized
	// based on the namespace field in the request.
	errlist := make([]error, 0)
	userIdentity := ""
	for _, auth := range r.authenticators {
		identity, err := auth.GetUserIdentity(ctx)
		if err == nil {
			userIdentity = identity

			break
		}
		errlist = append(errlist, err)
	}
	if userIdentity == "" {
		return util.NewUnauthenticatedError(utilerrors.NewAggregate(errlist), "Failed to check authorization. User identity is empty in the request header")
	}

	glog.Infof("User: %s, ResourceAttributes: %+v", userIdentity, resourceAttributes)
	glog.Info("Authorizing request")
	result, err := r.subjectAccessReviewClient.Create(
		ctx,
		&authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				ResourceAttributes: resourceAttributes,
				User:               userIdentity,
			},
		},
		v1.CreateOptions{},
	)
	if err != nil {
		if netError, ok := err.(net.Error); ok && netError.Timeout() {
			reportErr := util.NewUnavailableServerError(
				err,
				"Failed to create SubjectAccessReview for user '%s' (request: %+v) - try again later",
				userIdentity,
				resourceAttributes,
			)
			glog.Info(reportErr.Error())
			return reportErr
		} else {
			reportErr := util.NewInternalServerError(
				err,
				"Failed to create SubjectAccessReview for user '%s' (request: %+v)",
				userIdentity,
				resourceAttributes,
			)
			glog.Info(reportErr.Error())
			return reportErr
		}
	}
	// KFP deliberately fails closed on incomplete authorization evaluation for
	// every resource, even when Kubernetes also returns an allow/deny decision.
	// Audit mode may relax policy denials, never authorization-service failures.
	if result.Status.EvaluationError != "" {
		return util.NewInternalServerError(errors.New("SubjectAccessReview evaluation failed"), "Authorization could not be evaluated; retry after restoring the authorization service")
	}
	if !result.Status.Allowed {
		err := util.NewPermissionDeniedError(
			errors.New("Unauthorized access"),
			"User '%s' is not authorized with reason: %s (request: %+v)",
			userIdentity,
			result.Status.Reason,
			resourceAttributes,
		)
		glog.Info(err.Error())
		return err
	}
	glog.Infof("Authorized user '%s': %+v", userIdentity, resourceAttributes)
	return nil
}

// Fetches namespace that an experiment belongs to.
func (r *ResourceManager) GetNamespaceFromExperimentId(experimentId string) (string, error) {
	if experimentId == "" {
		return "", nil
	}
	experiment, err := r.GetExperiment(experimentId)
	if err != nil {
		return "", util.Wrapf(err, "Failed to fetch namespace from experiment %v", experimentId)
	}
	if experiment.Namespace == "" {
		if common.IsMultiUserMode() {
			namespaceRef, err := r.resourceReferenceStore.GetResourceReference(experimentId, model.ExperimentResourceType, model.NamespaceResourceType)
			if err != nil {
				return "", util.Wrapf(err, "Failed to fetch namespace from experiment %v due to resource references fetching error", experimentId)
			}
			if namespaceRef == nil || namespaceRef.ReferenceUUID == "" {
				return "", util.NewInternalServerError(util.NewNotFoundError(errors.New("Namespace is empty"), "Experiment's namespace was not found"), "Failed to fetch a namespace for experiment %v in multi-user mode", experimentId)
			}
			experiment.Namespace = namespaceRef.ReferenceUUID
		} else {
			experiment.Namespace = ""
		}
	}
	return experiment.Namespace, nil
}

// Fetches namespace that a run belongs to.
func (r *ResourceManager) getNamespaceFromRunId(runId string) (string, error) {
	run, err := r.GetRun(runId)
	if err != nil {
		return "", util.Wrapf(err, "Failed to fetch namespace from run %v due to fetching error", runId)
	}
	return r.getNamespaceFromRun(run)
}

// getNamespaceFromRun uses persisted run ownership, falling back to legacy experiment references.
func (r *ResourceManager) getNamespaceFromRun(run *model.Run) (string, error) {
	if !r.IsEmptyNamespace(run.Namespace) {
		return run.Namespace, nil
	}
	namespace, err := r.GetNamespaceFromExperimentId(run.ExperimentId)
	if err != nil {
		return "", util.Wrapf(err, "Failed to fetch namespace from run %v", run.UUID)
	}
	return namespace, nil
}

// Returns parent namespace for a pipeline id.
func (r *ResourceManager) FetchNamespaceFromPipelineId(pipelineId string) (string, error) {
	pipeline, err := r.GetPipeline(pipelineId)
	if err != nil {
		return "", util.Wrapf(err, "Failed to get namespace for pipeline id %v", pipelineId)
	}
	return pipeline.Namespace, nil
}

// Returns parent namespace for a pipeline version id.
func (r *ResourceManager) FetchNamespaceFromPipelineVersionId(versionId string) (string, error) {
	pipelineVersion, err := r.GetPipelineVersion(versionId)
	if err != nil {
		return "", util.Wrapf(err, "Failed to get namespace for pipeline version id %v", versionId)
	}
	return r.FetchNamespaceFromPipelineId(pipelineVersion.PipelineId)
}

// Checks if the namespace is empty or equal to `-`.
func (r *ResourceManager) IsEmptyNamespace(namespace string) bool {
	if namespace == "" || namespace == model.NoNamespace {
		return true
	}
	return false
}

// Replaces the namespace to a default value for single-user mode.
func (r *ResourceManager) ReplaceNamespace(namespace string) string {
	if common.IsMultiUserMode() {
		return namespace
	} else {
		return ""
	}
}

// Validates that the provided experiment belongs to the namespace. Returns error otherwise.
// Returns an error in multi-user mode when experimentId and namespace are both empty.
func (r *ResourceManager) CheckExperimentBelongsToNamespace(experimentId string, namespace string) error {
	if experimentId == "" || r.IsEmptyNamespace(namespace) {
		if common.IsMultiUserMode() {
			return util.NewInvalidInputError("Resource cannot have an empty namespace and experiment id in multi-user mode")
		}
		return nil
	}
	experimentNamespace, err := r.GetNamespaceFromExperimentId(experimentId)
	if err != nil {
		return util.Wrapf(err, "Failed to validate the namespace of experiment %s", experimentId)
	}
	if experimentNamespace != "" && experimentNamespace != namespace {
		return util.NewInvalidInputError("Failed to validate the namespace of experiment: experiment %s belongs to namespace '%s' (claimed a different namespace '%s')",
			experimentId, experimentNamespace, namespace)
	}
	return nil
}

// Validates the provided experimentId and namespace. Returns valid values if the provided ones are empty.
// For multi-user more at least one of the input must be non-empty, otherwise, returns an error.
//  1. Validates that given experimentId belongs to namespace if both are not empty
//  2. If experimentId is empty, replaces it with the default experimentId from the given namespace.
//     Creates the default experiment in the given namespace (could be empty in single-user mode) if it is missing.
//  3. Replaces empty namespace with the parent namespace of the given experimentId.
func (r *ResourceManager) GetValidExperimentNamespacePair(ctx context.Context, experimentID string, namespace string) (string, string, error) {
	if experimentID != "" {
		ns, err := r.GetNamespaceFromExperimentId(experimentID)
		if err != nil {
			return "", "", util.Wrapf(err, "Failed to fetch namespace for experiment %v", experimentID)
		}
		if namespace != "" && namespace != ns {
			return "", "", util.NewInvalidInputError("Experiment %v belongs to namespace '%v' instead of '%v'", experimentID, ns, namespace)
		}
		namespace = ns
	} else {
		// The default experiment is per-namespace in multi-user mode, so a
		// namespace is needed to resolve one.
		if common.IsMultiUserMode() && namespace == "" {
			return "", "", util.NewInvalidInputError("A namespace is required when experiment id is empty in multi-user mode")
		}
		// Returns the namespace's default experiment, creating it if missing.
		defExpID, err := r.CreateDefaultExperiment(ctx, namespace)
		if err != nil {
			return "", "", util.Wrapf(err, "Experiment id is empty. Failed to resolve the default experiment in namespace %v", namespace)
		}
		experimentID = defExpID
	}
	return experimentID, namespace, nil
}

// GetTask Fetches a task entry.
func (r *ResourceManager) GetTask(taskId string) (*model.Task, error) {
	task, err := r.taskStore.GetTask(taskId)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to fetch task %v", taskId)
	}
	return task, nil
}

func (r *ResourceManager) authorizeServiceAccount(ctx context.Context, serviceAccount, namespace string) error {
	mode, err := common.GetServiceAccountAuthorizationMode()
	if err != nil {
		return util.NewInternalServerError(err, "Invalid service-account authorization configuration")
	}
	if strings.Contains(serviceAccount, "{{") {
		return util.NewInvalidInputError("service account %q is templated; use a literal name so it can be authorized before execution", serviceAccount)
	}
	return r.authorizeServiceAccountWithPolicy(ctx, serviceAccount, namespace, mode == "audit", func(reason string) { logServiceAccountAuditDenial(reason, serviceAccount, namespace) })
}

// Audit relaxes policy denials only; authorization infrastructure errors still block.
func (r *ResourceManager) authorizeServiceAccountWithPolicy(ctx context.Context, serviceAccount, namespace string, audit bool, recordViolation func(string)) error {
	if serviceAccount == "" {
		return nil
	}
	if strings.Contains(serviceAccount, "{{") {
		if audit {
			recordViolation("inspection_incomplete")
			return nil
		}
		return util.NewInvalidInputError("service account %q is templated; use a literal name so it can be authorized before execution", serviceAccount)
	}
	if err := common.ValidateServiceAccountAllowList(serviceAccount); err != nil {
		if !audit {
			return util.NewInvalidInputError("%s", err)
		}
		recordViolation("account_not_allowed")
	}
	defaultServiceAccount := common.GetStringConfigWithDefault(common.DefaultPipelineRunnerServiceAccountFlag, common.DefaultPipelineRunnerServiceAccount)
	if serviceAccount == defaultServiceAccount {
		return nil
	}
	err := r.IsAuthorized(ctx, &authorizationv1.ResourceAttributes{
		Verb: common.RbacResourceVerbUse, Namespace: namespace, Resource: "serviceaccounts", Name: serviceAccount,
	})
	if audit && util.IsUserErrorCodeMatch(err, codes.PermissionDenied) {
		recordViolation("account_denied")
		return nil
	}
	return err
}

func logServiceAccountAuditDenial(reason, serviceAccount, namespace string) {
	glog.Warningf("security_audit control=service_account mode=audit operation=authorize_service_account reason=%s namespace=%q service_account=%q disposition=allow_policy_violation", reason, namespace, serviceAccount)
}

// GetTasksByIDs fetches tasks keyed by task ID without hydrating artifacts.
func (r *ResourceManager) GetTasksByIDs(taskIDs []string) (map[string]*model.Task, error) {
	tasksByID, err := r.taskStore.GetTasksByIDs(taskIDs)
	if err != nil {
		return nil, util.Wrap(err, "Failed to fetch task batch")
	}
	return tasksByID, nil
}

// GetTaskChildren fetches all immediate child tasks of the given task UUID.
func (r *ResourceManager) GetTaskChildren(taskID string) ([]*model.Task, error) {
	children, err := r.taskStore.GetChildTasks(taskID)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to fetch children of task %v", taskID)
	}
	return children, nil
}

// GetTaskChildrenByParentIDs fetches child task summaries for a batch of parent task IDs.
func (r *ResourceManager) GetTaskChildrenByParentIDs(parentTaskIDs []string) (map[string][]*model.Task, error) {
	childrenByParent, err := r.taskStore.GetChildTasksByParentIDs(parentTaskIDs)
	if err != nil {
		return nil, util.Wrap(err, "Failed to fetch children for parent task batch")
	}
	return childrenByParent, nil
}

// ListArtifactTasks Fetches artifact tasks with given filtering and listing options.
func (r *ResourceManager) ListArtifactTasks(filterContexts []*model.FilterContext, ioType *model.IOType, opts *list.Options) ([]*model.ArtifactTask, int, string, error) {
	artifactTasks, totalSize, nextPageToken, err := r.artifactTaskStore.ListArtifactTasks(filterContexts, ioType, opts)
	if err != nil {
		return nil, 0, "", util.Wrap(err, "Failed to list artifact tasks")
	}
	return artifactTasks, totalSize, nextPageToken, nil
}

// CreateArtifactTask Creates an artifact-task relationship entry.
func (r *ResourceManager) CreateArtifactTask(artifactTask *model.ArtifactTask) (*model.ArtifactTask, error) {
	if err := r.checkArtifactTasksAllowRuntimeWrites([]*model.ArtifactTask{artifactTask}); err != nil {
		return nil, err
	}
	newAT, err := r.artifactTaskStore.CreateArtifactTask(artifactTask)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create artifact-task relationship")
	}
	return newAT, nil
}

// CreateArtifactTasks Creates multiple artifact-task relationship entries in bulk.
func (r *ResourceManager) CreateArtifactTasks(artifactTasks []*model.ArtifactTask) ([]*model.ArtifactTask, error) {
	if err := r.checkArtifactTasksAllowRuntimeWrites(artifactTasks); err != nil {
		return nil, err
	}
	newATs, err := r.artifactTaskStore.CreateArtifactTasks(artifactTasks)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create artifact-task relationships in bulk")
	}
	return newATs, nil
}

// GetArtifact Fetches an artifact with a given id.
func (r *ResourceManager) GetArtifact(artifactID string) (*model.Artifact, error) {
	artifact, err := r.artifactStore.GetArtifact(artifactID)
	if err != nil {
		return nil, util.Wrapf(err, "Failed to fetch artifact %v", artifactID)
	}
	return artifact, nil
}

// GetArtifactsByIDs fetches a batch of artifacts keyed by artifact UUID.
func (r *ResourceManager) GetArtifactsByIDs(artifactIDs []string) (map[string]*model.Artifact, error) {
	artifactsByID, err := r.artifactStore.GetArtifactsByIDs(artifactIDs)
	if err != nil {
		return nil, util.Wrap(err, "Failed to fetch artifact batch")
	}
	return artifactsByID, nil
}

// CreateArtifact Creates an artifact entry.
func (r *ResourceManager) CreateArtifact(artifact *model.Artifact) (*model.Artifact, error) {
	newArtifact, err := r.artifactStore.CreateArtifact(artifact)
	if err != nil {
		return nil, util.Wrap(err, "Failed to create artifact")
	}
	return newArtifact, nil
}

// CreateArtifactWithTask atomically creates an artifact row and its output link.
// The artifact APIs surface a single logical create operation, so this method keeps
// the artifact and artifact_task tables in sync and prevents orphaned artifacts if
// the second insert fails after the artifact row has been written.
func (r *ResourceManager) CreateArtifactWithTask(
	artifact *model.Artifact,
	artifactTask *model.ArtifactTask,
	operationID string,
) (*model.Artifact, *model.ArtifactTask, error) {
	if err := r.checkArtifactTasksAllowRuntimeWrites([]*model.ArtifactTask{artifactTask}); err != nil {
		return nil, nil, err
	}

	newArtifact, newArtifactTask, err := r.artifactStore.CreateArtifactWithTask(
		artifact,
		artifactTask,
		operationID,
	)
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to create artifact and artifact-task")
	}
	return newArtifact, newArtifactTask, nil
}

// FindOrCreateArtifactWithTask reuses a matching artifact or creates one, then links it.
// Used by CreateArtifact when reuse_if_exists is set so concurrent importers share one row.
func (r *ResourceManager) FindOrCreateArtifactWithTask(artifact *model.Artifact, artifactTask *model.ArtifactTask) (*model.Artifact, *model.ArtifactTask, error) {
	if err := r.checkArtifactTasksAllowRuntimeWrites([]*model.ArtifactTask{artifactTask}); err != nil {
		return nil, nil, err
	}
	newArtifact, newArtifactTask, err := r.artifactStore.FindOrCreateArtifactWithTask(artifact, artifactTask)
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to find or create artifact and artifact-task")
	}
	return newArtifact, newArtifactTask, nil
}

// CreateArtifactsWithTasks atomically creates a bulk set of artifacts and output links.
// The slices are index-aligned, and the method is intentionally all-or-nothing so a
// later artifact_task failure cannot leave earlier artifacts committed without links.
func (r *ResourceManager) CreateArtifactsWithTasks(
	artifacts []*model.Artifact,
	artifactTasks []*model.ArtifactTask,
	operationIDs []string,
) ([]*model.Artifact, []*model.ArtifactTask, error) {
	if err := r.checkArtifactTasksAllowRuntimeWrites(artifactTasks); err != nil {
		return nil, nil, err
	}

	createdArtifacts, createdArtifactTasks, err := r.artifactStore.CreateArtifactsWithTasks(
		artifacts,
		artifactTasks,
		operationIDs,
	)
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to create artifacts and artifact-tasks")
	}
	return createdArtifacts, createdArtifactTasks, nil
}

// ListArtifacts Fetches artifacts with given filtering and listing options.
func (r *ResourceManager) ListArtifacts(filterContexts []*model.FilterContext, opts *list.Options) ([]*model.Artifact, int, string, error) {
	// Use the first filter context for now (artifacts are typically filtered by namespace)
	var filterContext *model.FilterContext
	if len(filterContexts) > 0 {
		filterContext = filterContexts[0]
	}

	artifacts, totalSize, nextPageToken, err := r.artifactStore.ListArtifacts(filterContext, opts)
	if err != nil {
		return nil, 0, "", util.Wrap(err, "Failed to list artifacts")
	}
	return artifacts, totalSize, nextPageToken, nil
}

// GetArtifactsByURI fetches artifacts with exact Namespace + URI equality using
// a dedicated store lookup (no pagination / COUNT loop). An empty namespace is
// valid in single-user mode where persisted namespaces are cleared.
func (r *ResourceManager) GetArtifactsByURI(namespace, uri string) ([]*model.Artifact, error) {
	artifacts, err := r.artifactStore.GetArtifactsByURI(namespace, uri)
	if err != nil {
		return nil, util.Wrap(err, "Failed to get artifacts by URI")
	}
	return artifacts, nil
}

// podNamesFromTask returns the pod names recorded in task.Pods.
func podNamesFromTask(task *model.Task) []string {
	var names []string
	for _, pod := range task.Pods {
		podMap, ok := pod.(map[string]interface{})
		if !ok {
			continue
		}
		if name, ok := podMap["name"].(string); ok && name != "" {
			names = append(names, name)
		}
	}
	return names
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// lifecycleMessageForTask matches a task to its pod node(s) (executor or driver) via pod identity
// and returns the resolved message and phase from the most recently created pod. matched is true
// when at least one node was attributed to this task by pod name.
//
// A pod that is stuck before the launcher starts (image pull failure, unschedulable) never gets
// registered on the task, so the task only knows the shared driver pod. In that case the task is
// matched through its Argo task node instead, see lifecycleMessageForTaskNode. tasksByUUID holds the
// run's tasks and is used to check that node against the task's parent scope.
func lifecycleMessageForTask(task *model.Task, nodes map[string]util.NodeStatus, resolved map[string]string, tasksByUUID map[string]*model.Task) (msg, phase string, matched bool) {
	if task == nil {
		return "", "", false
	}
	podNames := podNamesFromTask(task)
	type podMatch struct {
		msg        string
		phase      string
		createTime int64
	}
	var matches []podMatch
	for id, node := range nodes {
		if !containsString(podNames, node.ID) {
			continue
		}
		matches = append(matches, podMatch{msg: resolved[id], phase: node.State, createTime: node.CreateTime})
	}
	if len(matches) == 0 {
		return lifecycleMessageForTaskNode(task, nodes, resolved, tasksByUUID)
	}
	// Pick the message from the most recently created pod so that a recovered retry
	// (no lifecycle event) overrides a stale failure from an earlier attempt.
	sort.Slice(matches, func(i, j int) bool {
		return matches[i].createTime > matches[j].createTime
	})
	return matches[0].msg, matches[0].phase, true
}

// lifecycleMessageForTaskNode matches a task to the Argo Retry node named after it. That node sits
// above the task's executor pod (task Retry -> task DAG -> executor Retry -> executor Pod), and
// resolved already carries the executor pod's message up to it, following only the latest attempt.
// The phase is the state of that node. The task name alone is not unique across sub-DAGs, so a node
// only counts when it sits inside the same enclosing tasks as the task does, and a name that is
// still ambiguous is left unmatched rather than guessed. Without that scope check, a skipped task
// would pick up the failure of a same-named task that ran in another sub-DAG, since the skipped
// one has no node of its own.
func lifecycleMessageForTaskNode(task *model.Task, nodes map[string]util.NodeStatus, resolved map[string]string, tasksByUUID map[string]*model.Task) (msg, phase string, matched bool) {
	if task.Name == "" {
		return "", "", false
	}
	scope, ok := parentTaskScope(task, tasksByUUID)
	if !ok {
		return "", "", false
	}
	var nodeID string
	count := 0
	for id, node := range nodes {
		if node.Type != "Retry" || node.DisplayName != task.Name {
			continue
		}
		if !nodeInScope(id, scope, nodes) {
			continue
		}
		nodeID = id
		count++
	}
	if count != 1 {
		return "", "", false
	}
	return resolved[nodeID], nodes[nodeID].State, true
}

// parentTaskScope returns the names of the tasks enclosing task, nearest first, leaving out the
// root DAG task that every run has. A top-level task has an empty scope. It reports false when
// the parent chain cannot be followed, so the caller does not guess.
func parentTaskScope(task *model.Task, tasksByUUID map[string]*model.Task) (scope []string, ok bool) {
	seen := map[string]bool{task.UUID: true}
	current := task
	for current.ParentTaskUUID != nil && *current.ParentTaskUUID != "" {
		parent, found := tasksByUUID[*current.ParentTaskUUID]
		if !found || seen[parent.UUID] {
			return nil, false
		}
		seen[parent.UUID] = true
		if parent.ParentTaskUUID == nil || *parent.ParentTaskUUID == "" {
			// The root DAG task is the top of every run, not a scope of its own.
			break
		}
		scope = append(scope, parent.Name)
		current = parent
	}
	return scope, true
}

// retryAttemptDisplayName matches an Argo retry attempt's display name, e.g. "my-task(2)", and
// captures the task name of the Retry node it belongs to.
var retryAttemptDisplayName = regexp.MustCompile(`^(.+)\(\d+\)$`)

// nodeParent returns the node that structurally contains id, using BoundaryID rather than
// Children. Argo also uses Children to record dependency ordering between sibling tasks (a
// predecessor's last attempt pointing at a dependent's Retry node), so a reversed Children map
// can misread a plain dependency edge as containment. BoundaryID has no such ambiguity: the
// execution engine sets it from the workflow's actual template nesting.
//
// A Retry node and its attempts (displayed as "name(0)", "name(1)", ...) share the same
// BoundaryID, so an attempt's structural parent is its Retry node, found by matching that name
// and boundary, not the boundary node itself. Anything else, including a Retry node, is directly
// contained by its BoundaryID. A node with no BoundaryID has no enclosing node, which is the case
// for a top-level task hanging off the workflow's own root.
func nodeParent(id string, nodes map[string]util.NodeStatus) (string, bool) {
	node, ok := nodes[id]
	if !ok {
		return "", false
	}
	if m := retryAttemptDisplayName.FindStringSubmatch(node.DisplayName); m != nil {
		taskName := m[1]
		for retryID, retryNode := range nodes {
			if retryNode.Type == "Retry" && retryNode.DisplayName == taskName && retryNode.BoundaryID == node.BoundaryID {
				return retryID, true
			}
		}
	}
	if node.BoundaryID == "" {
		return "", false
	}
	return node.BoundaryID, true
}

// nodeInScope reports whether the nearest Retry ancestors of the node are the enclosing tasks in
// scope, nearest first, and nothing more. Once scope is exhausted (including the empty, top-level
// case), any further Retry ancestor before the root means the node is nested deeper than the task
// actually is, so it is rejected rather than treated as a match.
//
// Two compiler-inserted wrappers are the exception. KFP's neutralizeDAGRetries gives every DAG
// template a zero-limit retry strategy, and the compiler always wraps the entrypoint DAG in its
// own Retry node, which itself invokes a second, reserved "root" task (compiler.RootComponentName)
// that in turn invokes the pipeline's real root DAG. Neither is a real task or sits inside any
// task's own scope, so both disqualify nothing. They are identified structurally, not by name,
// since "root" is also a name a user's own nested pipeline step can legitimately have: the
// outermost wrapper is the Retry with no parent of its own; the inner "root" wrapper is the Retry
// exactly two hops below that outermost one (its own parent's parent has no parent). A real task
// that merely happens to be named "root" sits somewhere else in the tree and fails that structural
// test, so it is still rejected like any other extra nesting.
func nodeInScope(id string, scope []string, nodes map[string]util.NodeStatus) bool {
	seen := map[string]bool{id: true}
	current := id
	for next := 0; next < len(scope); {
		parentID, ok := nodeParent(current, nodes)
		if !ok || seen[parentID] {
			return false
		}
		seen[parentID] = true
		current = parentID
		if node := nodes[parentID]; node.Type == "Retry" {
			if node.DisplayName != scope[next] {
				return false
			}
			next++
		}
	}
	for {
		parentID, ok := nodeParent(current, nodes)
		if !ok {
			return true
		}
		if seen[parentID] {
			return false
		}
		seen[parentID] = true
		current = parentID
		if nodes[parentID].Type == "Retry" {
			hop1, hasHop1 := nodeParent(parentID, nodes)
			if !hasHop1 {
				// No parent of its own: this is the outermost compiler wrapper, structurally
				// equivalent to the true root.
				return true
			}
			if hop2, hasHop2 := nodeParent(hop1, nodes); hasHop2 {
				if _, hasHop3 := nodeParent(hop2, nodes); !hasHop3 {
					// Exactly two hops below a parentless Retry: this is the compiler's reserved
					// "root" wrapper by structural position, not a real task boundary.
					continue
				}
			}
			return false
		}
	}
}

// persistTaskLifecycleMessages resolves pod lifecycle messages from the workflow and writes them
// to the provided tasks. tasks should be the hydrated tasks already loaded for the run
// (e.g. from run.Tasks) to avoid an additional database query.
func (r *ResourceManager) persistTaskLifecycleMessages(tasks []*model.Task, execSpec util.ExecutionSpec) error {
	if execSpec == nil || execSpec.ExecutionStatus() == nil || len(tasks) == 0 {
		return nil
	}
	nodes := execSpec.ExecutionStatus().NodeStatuses()
	if len(nodes) == 0 {
		return nil
	}
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasksByUUID := make(map[string]*model.Task, len(tasks))
	for _, task := range tasks {
		if task != nil {
			tasksByUUID[task.UUID] = task
		}
	}
	var reconcileErrs []error
	for _, task := range tasks {
		// A failure reconciling one task's state must not stop lifecycle messages from being
		// persisted for every other task in the run, so keep going. The error itself is
		// collected and returned below instead of being swallowed: ReportWorkflow calls this
		// before marking the workflow persisted or deleting it, and once the workflow is gone
		// the persistence agent stops retrying, so a caller that saw success here would have no
		// other chance to reconcile this task. Returning the error keeps that from happening.
		if _, err := r.reconcileTaskFailure(task, nodes, resolved); err != nil {
			reconcileErrs = append(reconcileErrs, fmt.Errorf("reconciling task %q: %w", task.UUID, err))
		}
		msg, phase, matched := lifecycleMessageForTask(task, nodes, resolved, tasksByUUID)
		if !matched {
			continue
		}
		// An empty message is recovery: clear the category instead of storing "unknown".
		category := ""
		if msg != "" {
			category = string(util.ClassifyPodFailure(msg, phase).Category)
		}
		currentMsg := ""
		if task.LifecycleMessage != nil {
			currentMsg = string(*task.LifecycleMessage)
		}
		currentCategory := ""
		if task.LifecycleCategory != nil {
			currentCategory = *task.LifecycleCategory
		}
		if currentMsg == msg && currentCategory == category {
			continue
		}
		lm := model.LargeText(msg)
		if _, err := r.taskStore.UpdateTask(&model.Task{
			UUID:              task.UUID,
			LifecycleMessage:  &lm,
			LifecycleCategory: &category,
		}); err != nil {
			return err
		}
	}
	if len(reconcileErrs) > 0 {
		msgs := make([]string, len(reconcileErrs))
		for i, e := range reconcileErrs {
			msgs[i] = e.Error()
		}
		return fmt.Errorf("failed to reconcile %d task(s): %s", len(reconcileErrs), strings.Join(msgs, "; "))
	}
	return nil
}

func (r *ResourceManager) authorizeExecutionServiceAccounts(ctx context.Context, executionSpec util.ExecutionSpec, allowCompilerPodSpecPatch bool, namespace, operation string) error {
	mode, err := common.GetWorkflowIdentityMode()
	if err != nil {
		return util.NewInternalServerError(err, "Invalid workflow identity configuration")
	}
	audit := mode == "audit"
	mainServiceAccount := executionSpec.ServiceAccount()
	if mainServiceAccount == "" {
		mainServiceAccount = "default"
	}
	// Main and expanded identity policies remain independent, including when
	// a dynamic patch prevents additional identity collection.
	if err := r.authorizeServiceAccount(ctx, mainServiceAccount, namespace); err != nil {
		return err
	}
	serviceAccounts, err := executionSpec.ServiceAccounts(allowCompilerPodSpecPatch)
	if err != nil {
		if audit {
			logWorkflowServiceAccountAudit(executionSpec, namespace, operation, "", "inspection_incomplete")
			return nil
		}
		return err
	}
	for _, serviceAccount := range serviceAccounts {
		if serviceAccount == mainServiceAccount {
			continue
		}
		recordViolation := func(reason string) {
			logWorkflowServiceAccountAudit(executionSpec, namespace, operation, serviceAccount, reason)
		}
		if err := r.authorizeServiceAccountWithPolicy(ctx, serviceAccount, namespace, audit, recordViolation); err != nil {
			return err
		}
	}
	return nil
}

func logWorkflowServiceAccountAudit(executionSpec util.ExecutionSpec, namespace, operation, serviceAccount, finding string) {
	meta := executionSpec.ExecutionObjectMeta()
	// Parser errors can contain patch values. Log metadata and a finding code,
	// never the manifest, patch contents, or raw authorization error.
	glog.Warningf("security_audit control=workflow_identity mode=audit operation=%q namespace=%q workflow=%q generate_name=%q run_id=%q service_account=%q reason=%q disposition=allow_policy_violation",
		operation, namespace, meta.Name, meta.GenerateName, meta.Labels[util.LabelKeyWorkflowRunId], serviceAccount, finding)
}
