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

package main

import (
	"fmt"
	"sync"
	"testing"
	"time"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	commonutil "github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	swfclientset "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned"
	swffake "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/fake"
	swfinformers "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/informers/externalversions"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/cache"
	fcache "k8s.io/client-go/tools/cache/testing"
)

const takeoverNamespace = "kubeflow"

type recordingPipelineClient struct {
	mutex              sync.Mutex
	workflows          map[string]struct{}
	scheduledWorkflows map[string]struct{}
}

func newRecordingPipelineClient() *recordingPipelineClient {
	return &recordingPipelineClient{
		workflows:          make(map[string]struct{}),
		scheduledWorkflows: make(map[string]struct{}),
	}
}

func (c *recordingPipelineClient) ReportWorkflow(workflow commonutil.ExecutionSpec) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.workflows[workflow.ExecutionNamespace()+"/"+workflow.ExecutionName()] = struct{}{}
	return nil
}

func (c *recordingPipelineClient) ReportScheduledWorkflow(swf *commonutil.ScheduledWorkflow) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.scheduledWorkflows[swf.Namespace+"/"+swf.Name] = struct{}{}
	return nil
}

func (c *recordingPipelineClient) reportedCount(targets map[string]struct{}, prefix string, count int) int {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	found := 0
	for index := 0; index < count; index++ {
		key := fmt.Sprintf("%s/%s-%d", takeoverNamespace, prefix, index)
		if _, ok := targets[key]; ok {
			found++
		}
	}
	return found
}

type fakeWorkflowInformer struct {
	source   *fcache.FakeControllerSource
	informer cache.SharedIndexInformer
	lister   cache.GenericNamespaceLister
}

func newFakeWorkflowInformer(t *testing.T) *fakeWorkflowInformer {
	t.Helper()
	source := fcache.NewFakeControllerSource()
	informer := cache.NewSharedIndexInformer(
		source,
		&workflowapi.Workflow{},
		0,
		cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
	)
	lister := cache.NewGenericLister(informer.GetIndexer(), workflowapi.Resource("workflows")).ByNamespace(takeoverNamespace)
	return &fakeWorkflowInformer{
		source:   source,
		informer: informer,
		lister:   lister,
	}
}

func (f *fakeWorkflowInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return f.informer.AddEventHandler(handler)
}

func (f *fakeWorkflowInformer) HasSynced() func() bool {
	return f.informer.HasSynced
}

func (f *fakeWorkflowInformer) Get(namespace string, name string) (commonutil.ExecutionSpec, bool, error) {
	item, exists, err := f.informer.GetIndexer().GetByKey(namespace + "/" + name)
	if err != nil || !exists {
		return nil, !exists, err
	}
	workflow, ok := item.(*workflowapi.Workflow)
	if !ok {
		return nil, false, fmt.Errorf("expected *workflowapi.Workflow, got %T", item)
	}
	return commonutil.NewWorkflow(workflow.DeepCopy()), false, nil
}

func (f *fakeWorkflowInformer) List(_ string, selector *labels.Selector) (commonutil.ExecutionSpecList, error) {
	items, err := f.lister.List(*selector)
	if err != nil {
		return nil, err
	}
	result := make(commonutil.ExecutionSpecList, 0, len(items))
	for _, item := range items {
		if workflow, ok := item.(*workflowapi.Workflow); ok {
			result = append(result, commonutil.NewWorkflow(workflow.DeepCopy()))
		}
	}
	return result, nil
}

func (f *fakeWorkflowInformer) InformerFactoryStart(stopCh <-chan struct{}) {
	f.informer.Run(stopCh)
}

type takeoverSources struct {
	swfSource          *fcache.FakeControllerSource
	swfInformerFactory swfinformers.SharedInformerFactory
	wfInformer         *fakeWorkflowInformer
	stopChannel        chan struct{}
}

func newTakeoverSources(t *testing.T) *takeoverSources {
	t.Helper()
	swfSource := fcache.NewFakeControllerSource()
	swfInformerFactory := swfinformers.NewSharedInformerFactory(swffake.NewSimpleClientset(), 0)
	// The generated fake clientset cannot list ScheduledWorkflows, so attach a
	// fake-source informer matching scheduledworkflow_takeover_test.go.
	swfInformerFactory.InformerFor(&swfapi.ScheduledWorkflow{}, func(swfclientset.Interface, time.Duration) cache.SharedIndexInformer {
		return cache.NewSharedIndexInformer(swfSource, &swfapi.ScheduledWorkflow{}, 0,
			cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	})
	wfInformer := newFakeWorkflowInformer(t)
	stopChannel := make(chan struct{})
	t.Cleanup(func() { close(stopChannel) })
	return &takeoverSources{
		swfSource:          swfSource,
		swfInformerFactory: swfInformerFactory,
		wfInformer:         wfInformer,
		stopChannel:        stopChannel,
	}
}

func (s *takeoverSources) start(t *testing.T) {
	t.Helper()
	swfInformer := s.swfInformerFactory.Scheduledworkflow().V1beta1().ScheduledWorkflows().Informer()
	hasSynced := s.wfInformer.HasSynced()
	go s.swfInformerFactory.Start(s.stopChannel)
	go s.wfInformer.InformerFactoryStart(s.stopChannel)
	require.True(t, cache.WaitForCacheSync(s.stopChannel, swfInformer.HasSynced, hasSynced))
}

func (s *takeoverSources) createAndDelete(t *testing.T, liveCount, churnCount int) {
	t.Helper()
	for index := 0; index < churnCount; index++ {
		swf := &swfapi.ScheduledWorkflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("deleted-%d", index),
				Namespace: takeoverNamespace,
			},
		}
		s.swfSource.Add(swf)
		s.swfSource.Delete(swf.DeepCopy())

		wf := &workflowapi.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("deleted-%d", index),
				Namespace: takeoverNamespace,
				Labels:    map[string]string{commonutil.LabelKeyWorkflowRunId: fmt.Sprintf("deleted-run-%d", index)},
			},
		}
		s.wfInformer.source.Add(wf)
		s.wfInformer.source.Delete(wf.DeepCopy())
	}
	for index := 0; index < liveCount; index++ {
		s.swfSource.Add(&swfapi.ScheduledWorkflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("live-%d", index),
				Namespace: takeoverNamespace,
			},
		})
		s.wfInformer.source.Add(&workflowapi.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("live-%d", index),
				Namespace: takeoverNamespace,
				Labels:    map[string]string{commonutil.LabelKeyWorkflowRunId: fmt.Sprintf("live-run-%d", index)},
			},
		})
	}
	swfLister := s.swfInformerFactory.Scheduledworkflow().V1beta1().ScheduledWorkflows().Lister()
	require.Eventually(t, func() bool {
		cachedSwfs, err := swfLister.List(labels.Everything())
		if err != nil || len(cachedSwfs) != liveCount {
			return false
		}
		cachedWfs, err := s.wfInformer.List(takeoverNamespace, func() *labels.Selector { sel := labels.Everything(); return &sel }())
		return err == nil && len(cachedWfs) == liveCount
	}, 5*time.Second, 10*time.Millisecond)
}

// A standby creates no agent, so deletion churn before takeover must leave
// nothing from deleted resources queued or persisted when it becomes leader.
func TestTakeoverPersistsOnlyCurrentResources(t *testing.T) {
	const liveCount, churnCount = 2, 100
	sources := newTakeoverSources(t)
	sources.start(t)
	sources.createAndDelete(t, liveCount, churnCount)

	pipelineClient := newRecordingPipelineClient()
	agent, err := NewPersistenceAgent(
		sources.swfInformerFactory,
		sources.wfInformer,
		pipelineClient,
		commonutil.NewRealTime(),
		nil,
	)
	require.NoError(t, err)

	agentStop := make(chan struct{})
	agentDone := make(chan error, 1)
	go func() {
		agentDone <- agent.Run(1, agentStop)
	}()
	t.Cleanup(func() {
		close(agentStop)
		<-agentDone
	})

	require.Eventually(t, func() bool {
		return pipelineClient.reportedCount(pipelineClient.scheduledWorkflows, "live", liveCount) == liveCount &&
			pipelineClient.reportedCount(pipelineClient.workflows, "live", liveCount) == liveCount
	}, 5*time.Second, 10*time.Millisecond, "the new leader should persist every current workflow and scheduled workflow")

	assert.Equal(t, 0, pipelineClient.reportedCount(pipelineClient.scheduledWorkflows, "deleted", churnCount),
		"the new leader must not persist deleted scheduled workflows")
	assert.Equal(t, 0, pipelineClient.reportedCount(pipelineClient.workflows, "deleted", churnCount),
		"the new leader must not persist deleted workflows")
}

// The leader election loop uses the Kubernetes scheme while a new leader
// creates its agent, so creating the agent after startup registration must
// not modify the scheme. Run with -race to detect a write.
func TestTakeoverDoesNotModifyScheme(t *testing.T) {
	registerScheme()
	sources := newTakeoverSources(t)
	sources.start(t)

	stopReading := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stopReading:
				return
			default:
				_, _, _ = scheme.Scheme.ObjectKinds(&coordinationv1.Lease{})
			}
		}
	}()

	agent, err := NewPersistenceAgent(
		sources.swfInformerFactory,
		sources.wfInformer,
		newRecordingPipelineClient(),
		commonutil.NewRealTime(),
		nil,
	)
	close(stopReading)
	<-readerDone
	require.NoError(t, err)
	agent.swfWorker.Shutdown()
	agent.workflowWorker.Shutdown()
}
