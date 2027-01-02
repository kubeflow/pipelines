// Copyright 2022 The Kubeflow Authors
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

package util

import (
	"context"
	"fmt"
	"time"

	argoclient "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	argoinformer "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions"
	"github.com/cenkalti/backoff"
	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/common/informer"
	"github.com/pkg/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

type ExecutionSpecList []ExecutionSpec

// ExecutionClient is used to get a ExecutionInterface in specific namespace scope
type ExecutionClient interface {
	Execution(namespace string) ExecutionInterface
	Compare(old, new interface{}) bool
}

// Mini version of ExecutionSpec informer
// only contains functions that are needed in current code base
// ExecutionInformerEventHandler only has AddEventHandler function
// ExecutionInformer has all functions we need in current code base
type ExecutionInformerEventHandler interface {
	AddEventHandler(funcs cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error)
}
type ExecutionInformer interface {
	ExecutionInformerEventHandler
	// returns the HasSynced function of the informer
	// HasSynced returns true if the shared informer's store has been
	// informed by at least one full LIST of the authoritative state
	// of the informer's object collection.  This is unrelated to "resync".
	HasSynced() func() bool
	// Use Lister interface to get a specific ExecutionSpec under a namespace
	// second return value indicates if no ExecutionSpec is found
	Get(namespace string, name string) (ExecutionSpec, bool, error)
	// List all ExecutionSpecs in the given namespace that match the label selector
	List(namespace string, labels *labels.Selector) (ExecutionSpecList, error)
	// Start initializes the informer.
	InformerFactoryStart(stopCh <-chan struct{})
}

// ExecutionInterface has methods to work with Execution resources.
type ExecutionInterface interface {
	// Create an ExecutionSpec
	Create(ctx context.Context, execution ExecutionSpec, opts v1.CreateOptions) (ExecutionSpec, error)
	// Update an ExecutionSpec
	Update(ctx context.Context, execution ExecutionSpec, opts v1.UpdateOptions) (ExecutionSpec, error)
	// Delete an ExecutionSpec
	Delete(ctx context.Context, name string, opts v1.DeleteOptions) error
	// Delete a collection of ExecutionSpec
	DeleteCollection(ctx context.Context, opts v1.DeleteOptions, listOpts v1.ListOptions) error
	// Retrieve an ExecutionSpec
	Get(ctx context.Context, name string, opts v1.GetOptions) (ExecutionSpec, error)
	// Retrieve a list of ExecutionSpecs
	List(ctx context.Context, opts v1.ListOptions) (*ExecutionSpecList, error)
	// Path an ExecutionSpec
	Patch(ctx context.Context, name string, pt types.PatchType, data []byte, opts v1.PatchOptions, subresources ...string) (ExecutionSpec, error)
}

// NewExecutionClientFromConfig creates an ExecutionClient from an existing rest.Config.
// This ensures the client uses the same configuration as other clients in the process.
func NewExecutionClientFromConfig(execType ExecutionType, cfg *rest.Config) (ExecutionClient, error) {
	if execType != ArgoWorkflow {
		return nil, fmt.Errorf("not supported type of Execution: %s", execType)
	}
	argoProjClient, err := newWorkflowClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create Argo client: %w", err)
	}
	return &WorkflowClient{client: argoProjClient}, nil
}

// Create an ExecutionClient for the specified ExecutionType
func NewExecutionClientOrFatal(execType ExecutionType, initConnectionTimeout time.Duration, clientParams ClientParameters) ExecutionClient {
	switch execType {
	case ArgoWorkflow:
		b := backoff.NewExponentialBackOff()
		b.MaxElapsedTime = initConnectionTimeout
		client, err := newArgoExecutionClient(clientParams, GetKubernetesConfig, b)
		if err != nil {
			glog.Fatalf("Failed to create ExecutionClient for Argo. Error: %v", err)
		}
		return client
	default:
		glog.Fatalf("Not supported type of Execution")
	}
	return nil
}

func newArgoExecutionClient(params ClientParameters, getConfig func() (*rest.Config, error), policy backoff.BackOff) (ExecutionClient, error) {
	var cfg *rest.Config
	err := backoff.Retry(func() error {
		var err error
		cfg, err = getConfig()
		return err
	}, policy)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to initialize the RestConfig")
	}

	// Retrying discovery cannot fix invalid client settings.
	cfg.QPS = float32(params.QPS)
	cfg.Burst = params.Burst
	return NewExecutionClientFromConfig(ArgoWorkflow, cfg)
}

// Create an ExecutionInformer for the specified Executiontype
func NewExecutionInformerOrFatal(execType ExecutionType, namespace string,
	initConnectionTimeout time.Duration, clientParams ClientParameters,
) ExecutionInformer {
	switch execType {
	case ArgoWorkflow:
		var argoInformer argoinformer.SharedInformerFactory
		operation := func() error {
			restConfig, err := GetKubernetesConfig()
			if err != nil {
				return errors.Wrap(err, "Failed to initialize the RestConfig")
			}
			restConfig.QPS = float32(clientParams.QPS)
			restConfig.Burst = clientParams.Burst
			argoProjClient := argoclient.NewForConfigOrDie(restConfig)
			if namespace == "" {
				argoInformer = argoinformer.NewSharedInformerFactory(argoProjClient, time.Second*30)
			} else {
				argoInformer = argoinformer.NewFilteredSharedInformerFactory(
					argoProjClient, time.Second*30, namespace, nil)
			}
			watcher, err := informer.NewDynamicClient(restConfig)
			if err != nil {
				return errors.Wrap(err, "Failed to initialize the workflow informer client")
			}
			return registerWorkflowInformer(argoInformer, watcher, namespace)
		}

		b := backoff.NewExponentialBackOff()
		b.MaxElapsedTime = initConnectionTimeout
		err := backoff.Retry(operation, b)
		if err != nil {
			glog.Fatalf("Failed to create ExecutionInformer for Argo. Error: %v", err)
		}
		return &WorkflowInformer{
			informer: argoInformer.Argoproj().V1alpha1().Workflows(), factory: argoInformer,
		}
	default:
		glog.Fatalf("Not supported type of Execution")
	}
	return nil
}
