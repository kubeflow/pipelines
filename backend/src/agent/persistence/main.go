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
	"crypto/tls"
	"flag"
	"fmt"
	"math"
	"os"
	"strconv"
	"time"

	"github.com/kubeflow/pipelines/backend/src/agent/persistence/client"
	"github.com/kubeflow/pipelines/backend/src/agent/persistence/client/tokenrefresher"
	"github.com/kubeflow/pipelines/backend/src/agent/persistence/worker"
	"github.com/kubeflow/pipelines/backend/src/common/informer"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfclientset "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned"
	swfinformers "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/informers/externalversions"
	log "github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"
)

var (
	masterURL                        string
	logLevel                         string
	kubeconfig                       string
	initializeTimeout                time.Duration
	timeout                          time.Duration
	mlPipelineAPIServerName          string
	mlPipelineAPIServerBasePath      string
	mlPipelineServiceHTTPPort        string
	mlPipelineServiceGRPCPort        string
	mlPipelineServiceTLSEnabled      bool
	namespace                        string
	ttlSecondsAfterWorkflowFinish    int64
	numWorker                        int
	clientQPS                        float64
	clientBurst                      int
	executionType                    string
	saTokenRefreshIntervalInSecs     int64
	caCertPath                       string
	imagePullFailureHandlingEnabled  bool
	imagePullFailureGracePeriodInSec int64
	unschedulableHandlingEnabled     bool
	unschedulableGracePeriodInSec    int64
)

const (
	logLevelFlagName                         = "logLevel"
	kubeconfigFlagName                       = "kubeconfig"
	masterFlagName                           = "master"
	initializationTimeoutFlagName            = "initializeTimeout"
	timeoutFlagName                          = "timeout"
	mlPipelineAPIServerBasePathFlagName      = "mlPipelineAPIServerBasePath"
	mlPipelineAPIServerNameFlagName          = "mlPipelineAPIServerName"
	mlPipelineAPIServerHTTPPortFlagName      = "mlPipelineServiceHttpPort"
	mlPipelineAPIServerGRPCPortFlagName      = "mlPipelineServiceGRPCPort"
	mlPipelineAPIServerTLSEnabledFlagName    = "mlPipelineServiceTLSEnabled"
	namespaceFlagName                        = "namespace"
	ttlSecondsAfterWorkflowFinishFlagName    = "ttlSecondsAfterWorkflowFinish"
	numWorkerName                            = "numWorker"
	clientQPSFlagName                        = "clientQPS"
	clientBurstFlagName                      = "clientBurst"
	executionTypeFlagName                    = "executionType"
	saTokenRefreshIntervalFlagName           = "saTokenRefreshIntervalInSecs"
	caCertPathFlagName                       = "caCertPath"
	imagePullFailureHandlingEnabledFlagName  = "imagePullFailureHandlingEnabled"
	imagePullFailureGracePeriodInSecFlagName = "imagePullFailureGracePeriodInSec"
	unschedulableHandlingEnabledFlagName     = "unschedulableHandlingEnabled"
	unschedulableGracePeriodInSecFlagName    = "unschedulableGracePeriodInSec"
)

const (
	DefaultConnectionTimeout              = 6 * time.Minute
	DefaultSATokenRefresherIntervalInSecs = 60 * 60 // 1 Hour in seconds
	leaseName                             = "kfp-persistenceagent"
)

func main() {
	flag.Parse()

	leaderElect, leaderElectError := leaderElectionEnabled(os.Getenv("LEADER_ELECT"))
	if leaderElectError != nil {
		log.Fatal(leaderElectError)
	}

	// Register before informers and leader election start: they use the
	// scheme, and the agent is created later, when this replica leads.
	registerScheme()

	// set up signals so we handle the first shutdown signal gracefully
	ctx := signals.SetupSignalHandler()
	stopCh := ctx.Done()

	// Use the util to store the ExecutionType
	util.SetExecutionType(util.ExecutionType(executionType))

	cfg, err := clientcmd.BuildConfigFromFlags(masterURL, kubeconfig)
	if err != nil {
		log.Fatalf("Error building kubeconfig: %s", err.Error())
	}
	cfg.QPS = float32(clientQPS)
	cfg.Burst = clientBurst

	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Fatalf("Error building Kubernetes clientset: %s", err.Error())
	}

	swfClient, err := swfclientset.NewForConfig(cfg)
	if err != nil {
		log.Fatalf("Error building schedule clientset: %s", err.Error())
	}

	if logLevel == "" {
		logLevel = "info"
	}

	level, err := log.ParseLevel(logLevel)
	if err != nil {
		log.Fatal("Invalid log level:", err)
	}
	log.SetLevel(level)

	clientParam := util.ClientParameters{QPS: float64(cfg.QPS), Burst: cfg.Burst}
	execInformer := util.NewExecutionInformerOrFatal(util.CurrentExecutionType(), namespace, time.Second*30, clientParam)

	var swfInformerFactory swfinformers.SharedInformerFactory
	if namespace == "" {
		swfInformerFactory = swfinformers.NewSharedInformerFactory(swfClient, time.Second*30)
	} else {
		swfInformerFactory = swfinformers.NewFilteredSharedInformerFactory(swfClient, time.Second*30, namespace, nil)
	}
	watcher, err := informer.NewDynamicClient(cfg)
	if err != nil {
		log.Fatalf("Failed to create the ScheduledWorkflow informer client: %v", err)
	}
	if err := util.RegisterScheduledWorkflowInformer(swfInformerFactory, watcher, namespace); err != nil {
		log.Fatalf("Error registering the ScheduledWorkflow informer: %v", err)
	}

	tokenRefresher := tokenrefresher.NewTokenRefresher(time.Duration(saTokenRefreshIntervalInSecs)*time.Second, nil)
	err = tokenRefresher.StartTokenRefreshTicker()
	if err != nil {
		log.Fatalf("Error starting Service Account Token Refresh Ticker due to: %v", err)
	}

	var tlsCfg *tls.Config
	if mlPipelineServiceTLSEnabled {
		tlsCfg, err = util.GetTLSConfig(caCertPath)
		if err != nil {
			log.Fatalf("Error creating tls config: %s", err.Error())
		}
	}

	pipelineClient, err := client.NewPipelineClient(
		initializeTimeout,
		timeout,
		tokenRefresher,
		mlPipelineAPIServerBasePath,
		mlPipelineAPIServerName,
		mlPipelineServiceHTTPPort,
		mlPipelineServiceGRPCPort,
		tlsCfg)
	if err != nil {
		log.Fatalf("Error creating ML pipeline API Server client: %v", err)
	}

	// Each stuck pod condition is opt-in and has its own grace period. A grace
	// period that is negative, or large enough to overflow time.Duration, would
	// make the first observed failure count as already expired and terminate
	// workflows immediately, so both are rejected at startup.
	var stuckPodConditions []worker.StuckPodCondition
	if imagePullFailureHandlingEnabled {
		gracePeriod, err := gracePeriodFromSeconds(
			imagePullFailureGracePeriodInSecFlagName, imagePullFailureGracePeriodInSec)
		if err != nil {
			log.Fatal(err)
		}
		stuckPodConditions = append(stuckPodConditions, worker.ImagePullCondition(gracePeriod))
	}
	if unschedulableHandlingEnabled {
		gracePeriod, err := gracePeriodFromSeconds(
			unschedulableGracePeriodInSecFlagName, unschedulableGracePeriodInSec)
		if err != nil {
			log.Fatal(err)
		}
		stuckPodConditions = append(stuckPodConditions, worker.UnschedulableCondition(gracePeriod))
	}

	var stuckPodChecker worker.StuckPodChecker
	if len(stuckPodConditions) > 0 {
		executionClient, err := util.NewExecutionClientFromConfig(
			util.CurrentExecutionType(), cfg)
		if err != nil {
			log.Fatalf("Error building execution client for stuck pod handling: %v", err)
		}

		// Create a shared informer for pods so that stuck pod checks
		// read from a local cache instead of making API calls on every check.
		// Filter to only Argo workflow pods to avoid caching every pod in the
		// cluster (or namespace) for this opt-in feature.
		argoPodLabelSelector := func(opts *metav1.ListOptions) {
			opts.LabelSelector = worker.ArgoWorkflowLabelKey
		}
		podInformerFactory := informers.NewSharedInformerFactoryWithOptions(
			kubeClient, time.Second*30,
			informers.WithNamespace(namespace),
			informers.WithTweakListOptions(argoPodLabelSelector),
		)
		podInformer := podInformerFactory.Core().V1().Pods().Informer()
		// Index pods by workflow so each check only touches that workflow's
		// pods. The index must be registered before the informer starts.
		if err := worker.AddWorkflowPodIndex(podInformer); err != nil {
			log.Fatalf("Failed to register workflow pod index for stuck pod handling: %v", err)
		}
		go podInformerFactory.Start(stopCh)
		// Bound the initial sync. Without the opt-in RBAC the informer's list
		// is forbidden forever; an unbounded wait would leave the agent alive
		// but persisting nothing, with no crash to surface the misconfiguration.
		syncCtx, cancelSync := context.WithTimeout(ctx, initializeTimeout)
		synced := cache.WaitForCacheSync(syncCtx.Done(), podInformer.HasSynced)
		cancelSync()
		if !synced {
			if ctx.Err() != nil {
				log.Info("Shutdown requested before the pod informer cache synced")
				return
			}
			log.Fatalf("Timed out after %v waiting for the pod informer to sync for stuck pod handling. "+
				"Check that the persistence agent's service account may get, list and watch pods. "+
				"The image-pull-failure-handling kustomize components grant that; the Kustomize manifests README "+
				"(Unschedulable pod handling) shows how to grant it without enabling image pull handling.", initializeTimeout)
		}

		stuckPodChecker = worker.NewStuckPodChecker(
			podInformer.GetIndexer(), worker.ClientsetPodGetter(kubeClient), executionClient, stuckPodConditions...)
		log.Infof("Stuck pod handling enabled (image pull: %v, unschedulable: %v)",
			imagePullFailureHandlingEnabled, unschedulableHandlingEnabled)
	}

	newAgent := func() *PersistenceAgent {
		agent, agentErr := NewPersistenceAgent(
			swfInformerFactory,
			execInformer,
			pipelineClient,
			util.NewRealTime(),
			stuckPodChecker)
		if agentErr != nil {
			log.Fatalf("Failed to instantiate the controller: %v", agentErr)
		}
		return agent
	}

	// Request both informers so that the factories start them now: with leader
	// election, the agent is created only when this replica becomes leader.
	swfInformerFactory.Scheduledworkflow().V1beta1().ScheduledWorkflows().Informer()
	execInformer.HasSynced()

	go swfInformerFactory.Start(stopCh)
	go execInformer.InformerFactoryStart(stopCh)

	if !leaderElect {
		if err = newAgent().Run(numWorker, stopCh); err != nil {
			log.Fatalf("Error running controller: %s", err.Error())
		}
		return
	}

	leaseNamespace := os.Getenv("POD_NAMESPACE")
	if leaseNamespace == "" {
		log.Fatal("LEADER_ELECT is true but POD_NAMESPACE is not set: set POD_NAMESPACE from the Pod's metadata.namespace, or set LEADER_ELECT to false")
	}
	identity, identityError := util.LeaderElectionIdentity()
	if identityError != nil {
		log.Fatalf("Error getting the leader election identity: %v", identityError)
	}
	electionError := util.RunWithLeaderElection(ctx, kubeClient, util.LeaderElectionConfig{
		LeaseName: leaseName,
		Namespace: leaseNamespace,
		Identity:  identity,
		Run: func(leaderContext context.Context) {
			// A standby creates no agent, so it queues no work. Adding the
			// event handlers to the running informers replays every current
			// object, so the new leader starts with all resources queued.
			if err := newAgent().Run(numWorker, leaderContext.Done()); err != nil {
				log.Fatalf("Error running controller: %s", err.Error())
			}
		},
		OnLost: func() {
			// Exit so that Kubernetes restarts the container as a standby. The
			// work queue has been shut down and cannot be reused, and workers
			// may still have requests in flight.
			log.Fatal("Lost the leader lease, exiting")
		},
	})
	if electionError != nil {
		log.Fatalf("Error running leader election: %v", electionError)
	}
}

// leaderElectionEnabled parses the LEADER_ELECT environment variable. It is
// read from the environment instead of a flag so that it also applies when a
// deployment overrides the image command, as the TLS install does.
func leaderElectionEnabled(value string) (bool, error) {
	if value == "" {
		return false, nil
	}
	enabled, parseError := strconv.ParseBool(value)
	if parseError != nil {
		return false, fmt.Errorf("invalid LEADER_ELECT value %q: set it to \"true\" or \"false\"", value)
	}
	return enabled, nil
}

func init() {
	flag.StringVar(&kubeconfig, kubeconfigFlagName, "", "Path to a kubeconfig. Only required if out-of-cluster.")
	flag.StringVar(&masterURL, masterFlagName, "", "The address of the Kubernetes API server. Overrides any value in kubeconfig. Only required if out-of-cluster.")
	flag.StringVar(&logLevel, logLevelFlagName, "", "Defines the log level for the application.")
	flag.DurationVar(&initializeTimeout, initializationTimeoutFlagName, 2*time.Minute, "Duration to wait for initialization of the ML pipeline API server.")
	flag.DurationVar(&timeout, timeoutFlagName, 1*time.Minute, "Duration to wait for calls to complete.")
	flag.StringVar(&mlPipelineAPIServerName, mlPipelineAPIServerNameFlagName, "ml-pipeline", "Name of the ML pipeline API server.")
	flag.StringVar(&mlPipelineServiceHTTPPort, mlPipelineAPIServerHTTPPortFlagName, "8888", "Http Port of the ML pipeline API server.")
	flag.StringVar(&mlPipelineServiceGRPCPort, mlPipelineAPIServerGRPCPortFlagName, "8887", "GRPC Port of the ML pipeline API server.")
	flag.BoolVar(&mlPipelineServiceTLSEnabled, mlPipelineAPIServerTLSEnabledFlagName, false, "Set to true if ML pipeline API server serves over TLS.")
	flag.StringVar(&mlPipelineAPIServerBasePath, mlPipelineAPIServerBasePathFlagName,
		"/apis/v2", "The base path for the ML pipeline API server.")
	flag.StringVar(&namespace, namespaceFlagName, "", "The namespace name used for Kubernetes informers to obtain the listers.")
	flag.Int64Var(&ttlSecondsAfterWorkflowFinish, ttlSecondsAfterWorkflowFinishFlagName, 604800 /* 7 days */, "The TTL for Argo workflow to persist after workflow finish.")
	flag.IntVar(&numWorker, numWorkerName, 2, "Number of worker for sync job.")
	// Use default value of client QPS (5) & burst (10) defined in
	// k8s.io/client-go/rest/config.go#RESTClientFor
	flag.Float64Var(&clientQPS, clientQPSFlagName, 5, "The maximum QPS to the master from this client.")
	flag.IntVar(&clientBurst, clientBurstFlagName, 10, "Maximum burst for throttle from this client.")
	flag.StringVar(&executionType, executionTypeFlagName, "Workflow", "Custom Resource's name of the backend Orchestration Engine")
	// TODO use viper/config file instead. Sync `saTokenRefreshIntervalFlagName` with the value from manifest file by using ENV var.
	flag.Int64Var(&saTokenRefreshIntervalInSecs, saTokenRefreshIntervalFlagName, DefaultSATokenRefresherIntervalInSecs, "Persistence agent service account token read interval in seconds. "+
		"Defines how often `/var/run/secrets/kubeflow/tokens/kubeflow-persistent_agent-api-token` to be read")
	flag.StringVar(&caCertPath, caCertPathFlagName, "", "The path to the CA certificate to trust on connections to the ML pipeline API server.")
	flag.BoolVar(&imagePullFailureHandlingEnabled, imagePullFailureHandlingEnabledFlagName, false,
		"Enable detection of image pull failures (ImagePullBackOff/ErrImagePull) on workflow pods. "+
			"When enabled, workflows with pods stuck in image pull failure will be terminated after the grace period.")
	flag.Int64Var(&imagePullFailureGracePeriodInSec, imagePullFailureGracePeriodInSecFlagName, 300,
		"Grace period in seconds before terminating a workflow due to image pull failure. Default: 300 (5 minutes).")
	flag.BoolVar(&unschedulableHandlingEnabled, unschedulableHandlingEnabledFlagName, false,
		"Enable detection of unschedulable workflow pods (for example a pod requesting more CPU or memory than any node has). "+
			"When enabled, workflows with pods that stay unschedulable are terminated after the grace period. "+
			"Disabled by default because a pod may legitimately wait for resources such as a GPU or an autoscaled node.")
	flag.Int64Var(&unschedulableGracePeriodInSec, unschedulableGracePeriodInSecFlagName, 3600,
		"Grace period in seconds before terminating a workflow due to an unschedulable pod. Default: 3600 (1 hour).")
}

// maxGracePeriodInSec is the largest whole number of seconds that still fits in
// a time.Duration, which counts nanoseconds in an int64.
const maxGracePeriodInSec = int64(math.MaxInt64 / int64(time.Second))

// gracePeriodFromSeconds converts a grace period flag value to a time.Duration.
// It rejects values that are negative or would overflow when multiplied by
// time.Second. Zero is valid and means terminate on the first observation.
func gracePeriodFromSeconds(flagName string, seconds int64) (time.Duration, error) {
	if seconds < 0 || seconds > maxGracePeriodInSec {
		return 0, fmt.Errorf("invalid --%s=%d: the grace period must be between 0 and %d seconds",
			flagName, seconds, maxGracePeriodInSec)
	}
	return time.Duration(seconds) * time.Second, nil
}
