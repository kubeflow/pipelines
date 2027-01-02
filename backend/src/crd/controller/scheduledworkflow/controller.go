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

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	api "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	commonutil "github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/crd/controller/scheduledworkflow/client"
	"github.com/kubeflow/pipelines/backend/src/crd/controller/scheduledworkflow/util"
	swfregister "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	swfclientset "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned"
	swfScheme "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/scheme"
	swfinformers "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/informers/externalversions"
	wraperror "github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/transport"
	"k8s.io/client-go/util/workqueue"
)

const (
	Workflow          = "Workflow"
	ScheduledWorkflow = "ScheduledWorkflow"
)

var (
	processNextItemDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "process_scheduled_workflow_duration_seconds",
		Help: "The duration of scheduled workflow handling in seconds",
	}, []string{"status"})

	processNextItemOperationDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "scheduled_workflow_duration_operation_seconds",
		Help: "The duration of scheduled workflow handling in seconds",
	}, []string{"operation", "status"})

	queueSizeGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "scheduled_workflow_queue_size",
		Help: "Current number of workflows in the queue",
	})

	processedWorkflowThroughput = promauto.NewCounter(prometheus.CounterOpts{
		Name: "scheduled_workflow_throughput_total",
		Help: "Total number of workflows processed (throughput)",
	})
)

var (
	// DefaultJobBackOff is the max backoff period
	DefaultJobBackOff = 10 * time.Second
	// MaxJobBackOff is the max backoff period
	MaxJobBackOff = 360 * time.Second
)

// Controller is the controller implementation for ScheduledWorkflow resources
type Controller struct {
	kubeClient     *client.KubeClient
	swfClient      *client.ScheduledWorkflowClient
	workflowClient *client.WorkflowClient
	runClient      api.RunServiceClient
	multiUser      bool

	// workqueue is a rate limited work queue. This is used to queue work to be
	// processed instead of performing it as soon as a change happens. This
	// means we can ensure we only process a fixed amount of resources at a
	// time, and makes it easy to ensure we are never processing the same item
	// simultaneously in two different workers.
	workqueue workqueue.RateLimitingInterface

	// An interface to generate the current time.
	time commonutil.TimeInterface

	// the timezone loation which the scheduled will use
	location *time.Location

	// tokenSrc provides a way to get the latest refreshed token when authentication to the REST API server is enabled.
	// This will be nil when authentication is not enabled.
	tokenSrc transport.ResettableTokenSource

	// userIdentityHeader is the outgoing gRPC metadata key for user identity in multi-user mode
	// (e.g. "kubeflow-userid"). It is normalized to lowercase and validated when the controller is created.
	userIdentityHeader string
	// userIdentityValue is the value to set for the user identity gRPC metadata key.
	userIdentityValue string
}

// gRPC metadata keys are limited to lowercase ASCII letters, digits, and the
// characters '-', '_', and '.'. See google.golang.org/grpc/metadata and the
// HTTP/2 header field rules. Keys outside this set can cause outgoing requests
// to fail at the transport layer, so we validate the configured key up front.
var validGRPCMetadataKey = regexp.MustCompile(`^[a-z0-9._-]+$`)

// normalizeAndValidateMetadataKey lowercases the given gRPC metadata key (matching
// grpc-go's own normalization) and verifies it only contains characters allowed in
// a gRPC metadata key. It returns the normalized key or an error describing why the
// key is invalid, allowing callers to fail fast at startup instead of risking failed
// requests during reconciliation.
func normalizeAndValidateMetadataKey(key string) (string, error) {
	normalized := strings.ToLower(key)
	if !validGRPCMetadataKey.MatchString(normalized) {
		return "", fmt.Errorf("must match %s (lowercase letters, digits, '-', '_', '.')", validGRPCMetadataKey.String())
	}
	if strings.HasPrefix(normalized, "grpc-") {
		return "", fmt.Errorf("keys beginning with \"grpc-\" are reserved by the gRPC runtime and will be silently dropped")
	}
	return normalized, nil
}

var registerSchemeOnce sync.Once

// registerScheme adds the controller types to the default Kubernetes scheme so
// that Events can be logged for them. A scheme is only thread-safe after
// registration, so main calls this before starting anything that uses it.
func registerScheme() {
	registerSchemeOnce.Do(func() { swfScheme.AddToScheme(scheme.Scheme) })
}

// NewController returns a new sample controller
func NewController(
	kubeClientSet kubernetes.Interface,
	swfClientSet swfclientset.Interface,
	workflowClientSet commonutil.ExecutionClient,
	runClient api.RunServiceClient,
	swfInformerFactory swfinformers.SharedInformerFactory,
	executionInformer commonutil.ExecutionInformer,
	time commonutil.TimeInterface,
	location *time.Location,
	tokenSrc transport.ResettableTokenSource,
	userIdentityHeader string,
	userIdentityValue string,
	multiUser bool,
) (*Controller, error) {
	// Normalize and validate the user identity metadata key up front so the
	// controller fails fast at startup rather than risking failed requests
	// during reconciliation when an invalid key reaches the gRPC transport.
	if userIdentityHeader != "" {
		normalizedHeader, err := normalizeAndValidateMetadataKey(userIdentityHeader)
		if err != nil {
			return nil, fmt.Errorf("invalid userIdentityHeader %q: %w", userIdentityHeader, err)
		}
		userIdentityHeader = normalizedHeader
	}

	// obtain references to shared informers
	swfInformer := swfInformerFactory.Scheduledworkflow().V1beta1().ScheduledWorkflows()

	registerScheme()

	// Create event broadcaster
	log.Info("Creating event broadcaster")
	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartLogging(log.Infof)
	eventBroadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: kubeClientSet.CoreV1().Events("")})
	recorder := eventBroadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: util.ControllerAgentName})

	controller := &Controller{
		kubeClient:     client.NewKubeClient(kubeClientSet, recorder),
		swfClient:      client.NewScheduledWorkflowClient(swfClientSet, swfInformer),
		runClient:      runClient,
		multiUser:      multiUser,
		workflowClient: client.NewWorkflowClient(workflowClientSet, executionInformer),
		workqueue: workqueue.NewNamedRateLimitingQueue(
			workqueue.NewItemExponentialFailureRateLimiter(DefaultJobBackOff, MaxJobBackOff), swfregister.Kind),
		time:               time,
		location:           location,
		tokenSrc:           tokenSrc,
		userIdentityHeader: userIdentityHeader,
		userIdentityValue:  userIdentityValue,
	}

	log.Info("Setting up event handlers")

	// Set up an event handler for when the Scheduled Workflow changes
	_, err := controller.swfClient.AddEventHandler(&cache.ResourceEventHandlerFuncs{
		AddFunc: controller.enqueueScheduledWorkflow,
		UpdateFunc: func(old, new interface{}) {
			controller.enqueueScheduledWorkflow(new)
		},
		DeleteFunc: controller.enqueueScheduledWorkflowForDelete,
	})
	if err != nil {
		return nil, err
	}

	// Set up an event handler for when WorkflowHistory resources change. This
	// handler will lookup the owner of the given WorkflowHistory, and if it is
	// owned by a ScheduledWorkflow, it will enqueue that ScheduledWorkflow for
	// processing. This way, we don't need to implement custom logic for
	// handling WorkflowHistory resources. More info on this pattern:
	// https://github.com/kubernetes/community/blob/8cafef897a22026d42f5e5bb3f104febe7e29830/contributors/devel/controllers.md
	_, err = controller.workflowClient.AddEventHandler(&cache.ResourceEventHandlerFuncs{
		AddFunc: controller.handleWorkflow,
		UpdateFunc: func(old, new interface{}) {
			newWorkflow := new.(*workflowapi.Workflow)
			oldWorkflow := old.(*workflowapi.Workflow)
			if newWorkflow.ResourceVersion == oldWorkflow.ResourceVersion {
				// Periodic resync will send update events for all known Workflows.
				// Two different versions of the same WorkflowHistory will always have different RVs.
				return
			}
			controller.handleWorkflow(new)
		},
		DeleteFunc: controller.handleWorkflow,
	})
	if err != nil {
		return nil, err
	}

	return controller, nil
}

// Run will set up the event handlers for types we are interested in, as well
// as syncing informer caches and starting workers. It will block until stopCh
// is closed, at which point it will shutdown the workqueue and wait for
// workers to finish processing their current work items.
func (c *Controller) Run(threadiness int, stopCh <-chan struct{}) error {
	defer runtime.HandleCrash()
	defer c.workqueue.ShutDown()

	// Start the informer factories to begin populating the informer caches
	log.Info("Starting ScheduledWorkflow controller")

	// Wait for the caches to be synced before starting workers
	log.Info("Waiting for informer caches to sync")

	if ok := cache.WaitForCacheSync(stopCh,
		c.workflowClient.HasSynced(),
		c.swfClient.HasSynced()); !ok {
		return fmt.Errorf("Failed to wait for caches to sync")
	}

	// Launch multiple workers to process ScheduledWorkflows
	log.Info("Starting workers")
	for i := 0; i < threadiness; i++ {
		go wait.Until(c.runWorker, time.Second, stopCh)
	}
	log.Info("Started workers")

	log.Info("Wait for shut down")
	<-stopCh
	log.Info("Shutting down workers")

	return nil
}

// runWorker is a long-running function that will continually call the
// processNextWorkItem function in order to read and process a message on the
// workqueue. It enforces that the syncHandler is never invoked concurrently with the same key.
func (c *Controller) runWorker() {
	for c.processNextWorkItem() {
	}
}

// enqueueScheduledWorkflow takes a ScheduledWorkflow and converts it into a namespace/name
// string which is then put onto the work queue. This method should *not* be
// passed resources of any type other than ScheduledWorkflow.
func (c *Controller) enqueueScheduledWorkflow(obj interface{}) {
	var key string
	var err error
	if key, err = cache.MetaNamespaceKeyFunc(obj); err != nil {
		runtime.HandleError(fmt.Errorf("Equeuing object: error: %v: %+v", err, obj))
		return
	}
	queueSizeGauge.Set(float64(c.workqueue.Len()))
	c.workqueue.AddRateLimited(key)
}

func (c *Controller) enqueueScheduledWorkflowForDelete(obj interface{}) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err == nil {
		c.workqueue.Add(key)
	}
}

// handleWorkflow will take any resource implementing metav1.Object and attempt
// to find the ScheduledWorkflow that 'owns' it. It does this by looking at the
// objects metadata.ownerReferences field for an appropriate OwnerReference.
// It then enqueues that ScheduledWorkflow to be processed. If the object does not
// have an appropriate OwnerReference, it will simply be skipped.
func (c *Controller) handleWorkflow(obj interface{}) {
	var object metav1.Object
	var ok bool
	if object, ok = obj.(metav1.Object); !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			runtime.HandleError(fmt.Errorf("Error decoding object, invalid type."))
			return
		}
		object, ok = tombstone.Obj.(metav1.Object)
		if !ok {
			runtime.HandleError(fmt.Errorf("Error decoding object tombstone, invalid type."))
			return
		}
		log.WithFields(log.Fields{
			Workflow: object.GetName(),
		}).Infof("Recovered deleted object '%s' from tombstone.", object.GetName())
	}

	if ownerRef := metav1.GetControllerOf(object); ownerRef != nil {
		// If this object is not owned by a ScheduledWorkflow, we should not do anything more
		// with it.
		if ownerRef.Kind != swfregister.Kind {
			log.WithFields(log.Fields{
				Workflow: object.GetName(),
			}).Infof("Processing object (%s): owner is not a Scheduled Workflow.", object.GetName())
			return
		}

		swf, err := c.swfClient.Get(object.GetNamespace(), ownerRef.Name)
		if err != nil {
			log.WithFields(log.Fields{
				Workflow: object.GetName(),
			}).Infof("Processing object (%s): ignoring orphaned object of scheduled Workflow (%s).",
				object.GetName(), ownerRef.Name)
			return
		}

		log.WithFields(log.Fields{
			Workflow:          object.GetName(),
			ScheduledWorkflow: ownerRef.Name,
		}).Infof("Processing object (%s): owner is a ScheduledWorkflow (%s).", object.GetName(),
			ownerRef.Name)
		c.enqueueScheduledWorkflow(swf.Get())
		return
	}
	log.WithFields(log.Fields{
		Workflow: object.GetName(),
	}).Infof("Processing object (%s): object has no owner.", object.GetName())
	return
}

// processNextWorkItem will read a single work item off the workqueue and
// attempt to process it, by calling the syncHandler.
func (c *Controller) processNextWorkItem() bool {
	startTime := time.Now()
	var err error
	defer func() {
		if err != nil {
			processNextItemDuration.WithLabelValues("error").Observe(time.Since(startTime).Seconds())
		} else {
			processNextItemDuration.WithLabelValues("ok").Observe(time.Since(startTime).Seconds())
			processedWorkflowThroughput.Inc()
		}
	}()
	obj, shutdown := c.workqueue.Get()

	if shutdown {
		return false
	}

	// We wrap this block in a func so we can defer c.workqueue.Done.
	return func(obj interface{}) bool {
		// We call Done here so the workqueue knows we have finished
		// processing this item. We also must remember to call Forget if we
		// do not want this work item being re-queued. For example, we do
		// not call Forget if a transient error occurs, instead the item is
		// put back on the workqueue and attempted again after a back-off
		// period.
		defer c.workqueue.Done(obj)
		var key string
		var ok bool
		// We expect strings to come off the workqueue. These are of the
		// form namespace/name. We do this as the delayed nature of the
		// workqueue means the items in the informer cache may actually be
		// more up to date that when the item was initially put onto the
		// workqueue.
		if key, ok = obj.(string); !ok {
			// As the item in the workqueue is actually invalid, we call
			// Forget here else we'd go into a loop of attempting to
			// process a work item that is invalid.
			c.workqueue.Forget(obj)
			runtime.HandleError(fmt.Errorf("Expected string in workqueue but got %#v", obj))
			return true
		}

		// Notes on workqueues:
		// - when using: workqueue.Forget
		//   The item is reprocessed after the next SharedInformerFactory defaultResync.
		// - when using: workqueue.Forget && workqueue.Add()
		//   The item is reprocessed immediately.
		//   This is not recommended as the status changes may not have propagated, leading to
		//   a (recoverable) versioning error.
		// - when using: workqueue.Forget && workqueue.AddAfter(X seconds)
		//   The item is reprocessed after X seconds.
		//   It can be re-processes earlier depending on SharedInformerFactory defaultResync.
		//   Deleting and recreating the resource using kubectl does not trigger early processing.
		// - when using: workqueue.Forget && workqueue.AddRateLimited()
		//   The item is reprocessed after the baseDelay
		// - when using: workqueue.AddRateLimited()
		//   The item is reprocessed following the exponential backoff strategy:
		//   baseDelay * 10^(failure count)
		//   It is not reprocessed earlier due to SharedInformerFactory defaultResync.
		//   It is not reprocessed earlier even if the resource is deleted/re-created.
		// - when using: workqueue.Add()
		//   The item is reprocessed immediately (not recommended)
		// - when using: workqueue.AddAfter(X seconds)
		//   The item is reprocessed immediately
		// - when using: nothing
		//   The item is reprocessed using the exponential backoff strategy.

		// Run the syncHandler, passing it the namespace/name string of the
		// ScheduledWorkflow to be synced.
		ctx := context.Background()
		syncAgain, retryOnError, swf, syncError := c.syncHandler(ctx, key)
		err = syncError
		if err != nil && retryOnError {
			// Transient failure. We will retry.
			c.workqueue.AddRateLimited(obj) // Exponential backoff.
			runtime.HandleError(fmt.Errorf("Transient failure: %+v", err))
			if swf != nil {
				c.kubeClient.RecordSyncFailure(swf.Get(),
					fmt.Sprintf("Transient failure: %v", err.Error()))
			}
			return true
		} else if err != nil && !retryOnError {
			// Permanent failure. We won't retry.
			// Will resync after the SharedInformerFactory defaultResync delay.
			c.workqueue.Forget(obj)
			runtime.HandleError(fmt.Errorf("Permanent failure: %+v", err))
			if swf != nil {
				c.kubeClient.RecordSyncFailure(swf.Get(),
					fmt.Sprintf("Permanent failure: %v", err.Error()))
			}
			return true
		} else if err == nil && !syncAgain {
			// Success.
			// Will resync after the SharedInformerFactory defaultResync delay.
			c.workqueue.Forget(obj)
			if swf != nil {
				c.kubeClient.RecordSyncSuccess(swf.Get(), "All done")
			}
			return true
		} else {
			// Success and sync again soon.
			c.workqueue.Forget(obj)
			c.workqueue.AddAfter(obj, 10*time.Second) // Need status changes to propagate.
			if swf != nil {
				c.kubeClient.RecordSyncSuccess(swf.Get(), "Partially done, syncing again soon")
			}
			return true
		}
	}(obj)
}

// syncHandler compares the actual state with the desired, and attempts to
// converge the two. It then updates the Status block of the ScheduledWorkflow
// with the current status of the resource.
func (c *Controller) syncHandler(ctx context.Context, key string) (
	syncAgain bool, retryOnError bool, swf *util.ScheduledWorkflow, err error) {

	// Convert the namespace/name string into a distinct namespace and name
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		// Permanent failure.
		return false, false, nil,
			wraperror.Wrapf(err, "Invalid resource key (%s): %v", key, err)
	}

	// Get the ScheduledWorkflow with this namespace/name
	startTime := time.Now()
	swf, err = c.swfClient.Get(namespace, name)
	if err != nil {
		// Permanent failure.
		// The ScheduledWorkflow may no longer exist, we stop processing and do not retry.
		processNextItemOperationDuration.WithLabelValues("swfget", "error").Observe(time.Since(startTime).Seconds())
		return false, false, nil,
			wraperror.Wrapf(err, "ScheduledWorkflow (%s) in work queue no longer exists: %v", key, err)
	} else {
		processNextItemOperationDuration.WithLabelValues("swfget", "ok").Observe(time.Since(startTime).Seconds())
	}

	// The workflows of a ScheduledWorkflow are labeled with, and selected by, its name.
	// Kubernetes accepts object names that are not valid label values (e.g. longer than
	// 63 characters), and such an object can never have workflows.
	if problems := validation.IsValidLabelValue(swf.Name); len(problems) > 0 {
		// Permanent failure.
		// Retrying cannot help: the name of an object does not change.
		return false, false, swf,
			fmt.Errorf("ScheduledWorkflow (%s) cannot be scheduled: its name is not a valid label value: %s",
				key, strings.Join(problems, "; "))
	}

	// Get the current time
	// NOTE: call time.Now() only once per event so that all the functions have a consistent
	// number for the current time.
	nowEpoch := c.time.Now().Unix()

	// Get active workflows for this ScheduledWorkflow.
	startTime = time.Time{}
	active, err := c.workflowClient.List(
		swf.Namespace,
		swf.Name,
		// active workflow
		false,
		// retrieve all workflows
		0,
	)
	if err != nil {
		processNextItemOperationDuration.WithLabelValues("swflist", "error").Observe(time.Since(startTime).Seconds())
		return false, true, swf,
			wraperror.Wrapf(err, "Syncing ScheduledWorkflow (%v): transient failure, can't fetch active workflows: %v", name, err)
	} else {
		processNextItemOperationDuration.WithLabelValues("swflist", "ok").Observe(time.Since(startTime).Seconds())
	}

	startTime = time.Now()
	// Get completed workflows for this ScheduledWorkflow.
	completed, err := c.workflowClient.List(swf.Namespace,
		swf.Name,
		true, /* completed workflows */
		swf.MinIndex())
	if err != nil {
		processNextItemOperationDuration.WithLabelValues("swflistcompleted", "error").Observe(time.Since(startTime).Seconds())
		return false, true, swf,
			wraperror.Wrapf(err, "Syncing ScheduledWorkflow (%v): transient failure, can't fetch completed workflows: %v", name, err)
	} else {
		processNextItemOperationDuration.WithLabelValues("swflistcompleted", "ok").Observe(time.Since(startTime).Seconds())
	}
	startTime = time.Now()
	submitted, nextScheduledEpoch, err := c.submitNextWorkflowIfNeeded(ctx, swf, len(active), nowEpoch)
	if err != nil {
		processNextItemOperationDuration.WithLabelValues("swfsubmit", "error").Observe(time.Since(startTime).Seconds())
		return false, true, swf,
			wraperror.Wrapf(err, "Syncing ScheduledWorkflow (%v): transient failure, can't fetch completed workflows: %v", name, err)
	} else {
		processNextItemOperationDuration.WithLabelValues("swfsubmit", "ok").Observe(time.Since(startTime).Seconds())
	}

	err = c.updateStatus(ctx, swf, submitted, active, completed, nextScheduledEpoch)
	if err != nil {
		return false, true, swf,
			wraperror.Wrapf(err, "Syncing ScheduledWorkflow (%v): transient failure, can't update swf status: %v", name, err)
	}

	if submitted {
		// Success. Since we created a new workflow, sync again soon since there might be one more
		// resource to create.
		log.WithFields(log.Fields{
			ScheduledWorkflow: name,
		}).Infof("Syncing ScheduledWorkflow (%v): success, requeuing for further processing.", name)
		return true, false, swf, nil
	}

	// Success. We did not create any new resource. We can sync again when something changes.
	log.WithFields(log.Fields{
		ScheduledWorkflow: name,
	}).Infof("Syncing ScheduledWorkflow (%v): success, processing complete.", name)
	return false, false, swf, nil
}

// Submits the next workflow if a workflow is due to execute. Returns the submitted workflow,
// an error (if any), and a boolean indicating (in case of an error) whether handling the
// ScheduledWorkflow should be attempted again at a later time.
func (c *Controller) submitNextWorkflowIfNeeded(ctx context.Context, swf *util.ScheduledWorkflow,
	activeWorkflowCount int, nowEpoch int64) (
	submitted bool, nextScheduledEpoch int64, err error) {
	// Compute the next scheduled time.
	nextScheduledEpoch, shouldRunNow := swf.GetNextScheduledEpoch(
		int64(activeWorkflowCount), nowEpoch, *c.location)

	if !shouldRunNow {
		log.WithFields(log.Fields{
			ScheduledWorkflow: swf.Name,
		}).Infof("Submitting workflow for ScheduledWorkflow (%v): nothing to submit (next scheduled at: %v)",
			swf.Name, commonutil.FormatTimeForLogging(nextScheduledEpoch))
		return false, nextScheduledEpoch, nil
	}

	var workflowName string
	submitted, workflowName, nextScheduledEpoch, err = c.submitNewWorkflowIfNotAlreadySubmitted(ctx, swf, nextScheduledEpoch, nowEpoch)
	if err != nil {
		log.WithFields(log.Fields{
			ScheduledWorkflow: swf.Name,
		}).Errorf("Submitting workflow for ScheduledWorkflow (%v): transient error while submitting workflow: %v",
			swf.Name, err)
		// There was an error submitting a new workflow.
		// We should attempt to handle the schedule again at a later time.
		return false, nextScheduledEpoch, err
	}
	log.WithFields(log.Fields{
		ScheduledWorkflow: swf.Name,
		Workflow:          workflowName,
	}).Infof("Submitting workflow for ScheduledWorkflow (%v): workflow (%v) successfully submitted (scheduled at: %v)",
		swf.Name, workflowName, commonutil.FormatTimeForLogging(nextScheduledEpoch))
	return submitted, nextScheduledEpoch, nil
}

func (c *Controller) submitNewWorkflowIfNotAlreadySubmitted(
	ctx context.Context,
	swf *util.ScheduledWorkflow, nextScheduledEpoch int64, nowEpoch int64) (
	bool, string, int64, error) {

	workflowName := swf.NextResourceName()

	// Multi-user recovery must reconcile through the API server, which verifies
	// persisted recurring-run state and returns the authoritative scheduled time.
	// A namespace-editable Workflow is not proof of an authorized submission.
	if !c.multiUser {
		_, isNotFoundError, err := c.workflowClient.Get(swf.Namespace, workflowName)
		if err == nil {
			// Recover a single-user submission whose status update was interrupted.
			return true, workflowName, nextScheduledEpoch, nil
		}
		if !isNotFoundError {
			return false, "", nextScheduledEpoch, err
		}
	}

	// If the workflow is not found, we need to create it.
	if !c.multiUser && swf.Spec.Workflow != nil && swf.Spec.Workflow.Spec != nil {
		// Only IR-compiled execution templates are supported. This marker check
		// distinguishes formats; Kubernetes RBAC still controls CRD access.
		if hasUnsupportedWorkflowTemplate(swf) {
			return false, "", nextScheduledEpoch, fmt.Errorf(
				"namespace %s has a legacy workflow template; recreate the recurring run from a KFP IR pipeline", swf.Namespace)
		}
		newWorkflow, err := swf.NewWorkflow(nextScheduledEpoch, nowEpoch)
		if err != nil {
			return false, "", nextScheduledEpoch, err
		}

		createdWorkflow, err := c.workflowClient.Create(ctx, swf.Namespace, newWorkflow)
		if err != nil {
			return false, "", nextScheduledEpoch, err
		}
		return true, createdWorkflow.ExecutionName(), nextScheduledEpoch, nil
	}

	if c.tokenSrc != nil {
		token, err := c.tokenSrc.Token()
		if err != nil {
			return false, "", nextScheduledEpoch, fmt.Errorf("failed to get a token to communicate with the REST API: %w", err)
		}

		ctx = metadata.AppendToOutgoingContext(ctx, "Authorization", "Bearer "+token.AccessToken)
	}

	// Inject user identity header for multi-user mode authorization.
	if c.userIdentityHeader != "" && c.userIdentityValue != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, c.userIdentityHeader, c.userIdentityValue)
	}

	if c.multiUser {
		// ScheduledWorkflow objects are editable by namespace users. The API server
		// restores execution inputs from the authorized, persisted recurring run.
		return c.createRun(ctx, swf, nextScheduledEpoch, &api.CreateRunRequest{Run: &api.Run{
			RecurringRunId: string(swf.UID),
			DisplayName:    workflowName,
			ScheduledAt:    timestamppb.New(time.Unix(nextScheduledEpoch, 0)),
		}})
	}

	var runtimeConfig *api.RuntimeConfig

	if swf.Spec.Workflow != nil {
		runtimeConfig = &api.RuntimeConfig{
			Parameters:    map[string]*structpb.Value{},
			PipelineRoot:  swf.Spec.Workflow.PipelineRoot,
			EnableCaching: swf.Spec.Workflow.EnableCaching,
		}

		// Expand recurring-run macros such as [[ScheduledTime]], [[Index]] and
		// [[CurrentTime]] with the trigger's epochs and index, matching the
		// substitution the embedded-workflow path performs in NewWorkflow. The run
		// UUID is not known yet, so [[RunUUID]] is left for the API server to expand.
		formatter := commonutil.NewSWFParameterFormatter("", nextScheduledEpoch, nowEpoch, swf.NextIndex())

		for _, param := range swf.Spec.Workflow.Parameters {
			val := &structpb.Value{}

			err := val.UnmarshalJSON([]byte(param.Value))
			if err != nil {
				return false, "", nextScheduledEpoch, err
			}

			if stringValue, ok := val.GetKind().(*structpb.Value_StringValue); ok {
				val = structpb.NewStringValue(formatter.Format(stringValue.StringValue))
			}

			runtimeConfig.Parameters[param.Name] = val
		}
	}

	// Convert PluginsInput from the SWF spec (map[string]apiextensionsv1.JSON)
	// to the protobuf map expected by the CreateRun request.
	var pluginsInput map[string]*structpb.Struct
	if len(swf.Spec.PluginsInput) > 0 {
		var err error
		pluginsInput, err = crdPluginsInputToProto(swf.Spec.PluginsInput)
		if err != nil {
			return false, "", nextScheduledEpoch, fmt.Errorf("failed to parse plugins_input from SWF spec: %w", err)
		}
	}

	return c.createRun(ctx, swf, nextScheduledEpoch, &api.CreateRunRequest{
		ExperimentId: swf.Spec.ExperimentId,
		Run: &api.Run{
			ExperimentId:   swf.Spec.ExperimentId,
			DisplayName:    swf.NextResourceName(),
			RecurringRunId: string(swf.UID),
			RuntimeConfig:  runtimeConfig,
			PluginsInput:   pluginsInput,
			// Record the time the run was due, not the time it was created. Without
			// this the API server falls back to the creation time, which is wrong
			// whenever the two differ -- most visibly when catch-up is enabled and
			// the controller deliberately triggers for epochs in the past.
			ScheduledAt: timestamppb.New(time.Unix(nextScheduledEpoch, 0)),
			PipelineSource: &api.Run_PipelineVersionReference{
				PipelineVersionReference: &api.PipelineVersionReference{
					PipelineId: swf.Spec.PipelineId,
					// This can be empty, which causes the pipeline's default version to be selected.
					PipelineVersionId: swf.Spec.PipelineVersionId,
				},
			},
			ServiceAccount: swf.Spec.ServiceAccount,
		},
	})
}

func (c *Controller) createRun(ctx context.Context, swf *util.ScheduledWorkflow, nextScheduledEpoch int64, request *api.CreateRunRequest) (bool, string, int64, error) {
	run, err := c.runClient.CreateRun(ctx, request)
	if err != nil {
		return false, "", nextScheduledEpoch, fmt.Errorf(
			"failed to create a run from the scheduled workflow (%s/%s): %w", swf.Namespace, swf.Name, err,
		)
	}

	if c.multiUser {
		if run.GetScheduledAt() == nil || run.GetScheduledAt().CheckValid() != nil {
			return false, "", nextScheduledEpoch, fmt.Errorf("API returned no valid scheduled time for scheduled workflow (%s/%s)", swf.Namespace, swf.Name)
		}
		nextScheduledEpoch = run.GetScheduledAt().AsTime().Unix()
	}
	return true, run.DisplayName, nextScheduledEpoch, nil
}

func (c *Controller) updateStatus(
	ctx context.Context,
	swf *util.ScheduledWorkflow,
	submitted bool,
	active []swfapi.WorkflowStatus,
	completed []swfapi.WorkflowStatus,
	nextScheduledEpoch int64) error {
	// NEVER modify objects from the store. It's a read-only, local cache.
	// You can use DeepCopy() to make a deep copy of original object and modify this copy
	// Or create a copy manually for better performance
	swfCopy := util.NewScheduledWorkflow(swf.Get().DeepCopy())
	swfCopy.UpdateStatus(submitted, nextScheduledEpoch, active, completed, c.location)

	// Pre-update check: determine if the Workflow (wf) object has actually changed
	// by comparing its Status.Conditions, Status.WorkflowHistory, Status.Trigger, and Labels
	// with the previous copy (swfCopy). `updated` will be true if any of these
	// fields were modified.
	//
	// This check prevents unconditional updates: the controller will only
	// attempt to update the Workflow if meaningful fields have changed, avoiding
	// unnecessary writes to the Kubernetes API
	conditionsWasUpdated := !equality.Semantic.DeepEqual(swf.Status.Conditions, swfCopy.Status.Conditions)
	workHistoryWasUpdated := !equality.Semantic.DeepEqual(swf.Status.WorkflowHistory, swfCopy.Status.WorkflowHistory)
	triggerWasUpdated := !equality.Semantic.DeepEqual(swf.Status.Trigger, swfCopy.Status.Trigger)
	labelsWasUpdated := !equality.Semantic.DeepEqual(swf.Labels, swfCopy.Labels)
	observedGenerationWasUpdated := swf.Status.ObservedGeneration != swfCopy.Status.ObservedGeneration
	statusWasUpdated := conditionsWasUpdated ||
		workHistoryWasUpdated ||
		triggerWasUpdated ||
		observedGenerationWasUpdated

	// Persist metadata labels via Update (without altering metadata.generation) and
	// status changes via the /status subresource so status writes do not bump
	// metadata.generation.
	if labelsWasUpdated {
		desiredStatus := swfCopy.Status.DeepCopy()
		startTime := time.Now()
		err := c.swfClient.Update(ctx, swf.Namespace, swfCopy)
		if err != nil {
			processNextItemOperationDuration.WithLabelValues("swfupdate", "error").Observe(time.Since(startTime).Seconds())
			return err
		}
		processNextItemOperationDuration.WithLabelValues("swfupdate", "ok").Observe(time.Since(startTime).Seconds())
		if desiredStatus != nil {
			swfCopy.Status = *desiredStatus
		}
	}
	if statusWasUpdated {
		startTime := time.Now()
		err := c.swfClient.UpdateStatus(ctx, swf.Namespace, swfCopy)
		if err != nil {
			processNextItemOperationDuration.WithLabelValues("swfupdate", "error").Observe(time.Since(startTime).Seconds())
		} else {
			processNextItemOperationDuration.WithLabelValues("swfupdate", "ok").Observe(time.Since(startTime).Seconds())
		}
		return err
	}
	return nil
}

// hasUnsupportedWorkflowTemplate rejects embedded templates without the marker
// emitted by the IR compiler, including old v2-compatible pipeline templates.
func hasUnsupportedWorkflowTemplate(swf *util.ScheduledWorkflow) bool {
	if swf == nil {
		return false
	}

	if swf.Spec.Workflow == nil || swf.Spec.Workflow.Spec == nil {
		return false
	}

	var raw []byte
	switch v := swf.Spec.Workflow.Spec.(type) {
	case string:
		raw = []byte(v)
	default:
		var err error
		raw, err = json.Marshal(v)
		if err != nil {
			log.Warnf("Failed to marshal SWF spec to JSON: %v", err)
			return true
		}
	}

	var wf workflowapi.Workflow
	if err := commonutil.UnmarshalWorkflowJSON(raw, &wf); err != nil {
		log.Warnf("Failed to unmarshal SWF spec to JSON: %v", err)
		return true
	}

	if hasV2ComponentMarker(wf.Spec.PodMetadata) {
		return false
	}

	// Fall back because older ScheduledWorkflow specs may embed a WorkflowSpec without
	// the top-level Workflow wrapper.
	var workflowSpec workflowapi.WorkflowSpec
	if err := commonutil.UnmarshalWorkflowJSON(raw, &workflowSpec); err != nil {
		log.Warnf("Failed to unmarshal SWF spec to JSON: %v", err)
		return true
	}

	if hasV2ComponentMarker(workflowSpec.PodMetadata) {
		return false
	}

	return true
}

func hasV2ComponentMarker(podMetadata *workflowapi.Metadata) bool {
	if podMetadata == nil {
		return false
	}

	return podMetadata.Labels[commonutil.V2ComponentKey] == "true" || podMetadata.Annotations[commonutil.V2ComponentKey] == "true"
}

// crdPluginsInputToProto converts the CRD's map[string]apiextensionsv1.JSON
// representation into the protobuf map expected by the CreateRun request.
func crdPluginsInputToProto(input map[string]apiextensionsv1.JSON) (map[string]*structpb.Struct, error) {
	result := make(map[string]*structpb.Struct, len(input))
	for key, val := range input {
		s := &structpb.Struct{}
		if err := protojson.Unmarshal(val.Raw, s); err != nil {
			return nil, fmt.Errorf("invalid plugins_input entry %q: %w", key, err)
		}
		result[key] = s
	}
	return result, nil
}
