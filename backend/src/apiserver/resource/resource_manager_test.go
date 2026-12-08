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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/file"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/archive"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	apiserverPlugins "github.com/kubeflow/pipelines/backend/src/apiserver/plugins"
	apiservermlflow "github.com/kubeflow/pipelines/backend/src/apiserver/plugins/mlflow"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/apiserver/template"

	"github.com/kubeflow/pipelines/backend/src/common/util"
	k8sapi "github.com/kubeflow/pipelines/backend/src/crd/kubernetes/v2beta1"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	swfclientv1beta1 "github.com/kubeflow/pipelines/backend/src/crd/pkg/client/clientset/versioned/typed/scheduledworkflow/v1beta1"
	"github.com/pkg/errors"
	dto "github.com/prometheus/client_model/go"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type duplicateRecurringRunStore struct {
	storage.RunStoreInterface
	firstGet    bool
	existingRun *model.Run
}

func (s *duplicateRecurringRunStore) GetRun(string, bool) (*model.Run, error) {
	if s.firstGet {
		s.firstGet = false
		return nil, util.NewResourceNotFoundError("run", "concurrent-run")
	}
	return s.existingRun, nil
}

func (s *duplicateRecurringRunStore) CreateRun(*model.Run) (*model.Run, error) {
	return s.existingRun, nil
}

func initEnvVars() {
	viper.Set(common.PodNamespace, "ns1")
	proxy.InitializeConfigWithEmptyForTests()
}

// setupTestSAToken writes a temp kubeconfig with the given bearer token and
// sets the KUBECONFIG env var so util.GetKubernetesConfig() picks it up.
func setupTestSAToken(t *testing.T, token string) {
	t.Helper()
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://localhost
  name: test
contexts:
- context:
    cluster: test
    user: test
  name: test
current-context: test
users:
- name: test
  user:
    token: %s
`, token)
	p := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(p, []byte(kubeconfig), 0600))
	t.Setenv("KUBECONFIG", p)
}

// setupMLflowViperConfig sets plugins.mlflow in Viper and restores the original
// value when the test completes.
func setupMLflowViperConfig(t *testing.T, endpoint string) {
	t.Helper()
	origConfig := viper.Get("plugins.mlflow")
	hadConfig := viper.IsSet("plugins.mlflow")
	viper.Set("plugins.mlflow", map[string]interface{}{
		"endpoint": endpoint,
		"timeout":  "10s",
	})
	t.Cleanup(func() {
		if hadConfig {
			viper.Set("plugins.mlflow", origConfig)
		} else {
			viper.Set("plugins.mlflow", nil)
		}
	})
}

type FakeBadObjectStore struct{}

func (m *FakeBadObjectStore) GetPipelineKey(pipelineID string) string {
	return pipelineID
}

func (m *FakeBadObjectStore) AddFile(ctx context.Context, template []byte, filePath string) error {
	return util.NewInternalServerError(errors.New("Error"), "bad object store")
}

func (m *FakeBadObjectStore) DeleteFile(ctx context.Context, filePath string) error {
	return errors.New("Not implemented")
}

func (m *FakeBadObjectStore) AddAsYamlFile(ctx context.Context, o interface{}, filePath string) error {
	return util.NewInternalServerError(errors.New("Error"), "bad object store")
}

func (m *FakeBadObjectStore) GetFromYamlFile(ctx context.Context, o interface{}, filePath string) error {
	return util.NewInternalServerError(errors.New("Error"), "bad object store")
}

func (m *FakeBadObjectStore) GetFileReader(context.Context, string) (io.ReadCloser, error) {
	return nil, util.NewInternalServerError(errors.New("Error"), "bad object store")
}

type readerOnlyObjectStore struct {
	files              map[string][]byte
	getFileReaderPaths []string
}

func (m *readerOnlyObjectStore) GetPipelineKey(pipelineID string) string {
	return "pipelines/" + pipelineID
}

func (m *readerOnlyObjectStore) AddFile(ctx context.Context, template []byte, filePath string) error {
	if m.files == nil {
		m.files = map[string][]byte{}
	}
	m.files[filePath] = template
	return nil
}

func (m *readerOnlyObjectStore) DeleteFile(ctx context.Context, filePath string) error {
	delete(m.files, filePath)
	return nil
}

func (m *readerOnlyObjectStore) AddAsYamlFile(ctx context.Context, o interface{}, filePath string) error {
	return nil
}

func (m *readerOnlyObjectStore) GetFromYamlFile(ctx context.Context, o interface{}, filePath string) error {
	return nil
}

func (m *readerOnlyObjectStore) GetFileReader(ctx context.Context, filePath string) (io.ReadCloser, error) {
	m.getFileReaderPaths = append(m.getFileReaderPaths, filePath)
	content, ok := m.files[filePath]
	if !ok {
		return nil, util.NewInternalServerError(errors.New("not found"), "file not found")
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

func createPipelineV1(name string) *model.Pipeline {
	return &model.Pipeline{
		Name:   name,
		Status: model.PipelineReady,
	}
}

func createPipeline(name string, description string, namespace string) *model.Pipeline {
	return &model.Pipeline{
		Name:        name,
		Description: model.LargeText(description),
		Status:      model.PipelineReady,
		Namespace:   namespace,
	}
}

func createPipelineVersion(pipelineId string, name string, description string, url string, pipelineSpec string, pipelineSpecURI string, namespace string) *model.PipelineVersion {
	if namespace == "" {
		namespace = "default"
	}
	paramsJSON := "[{\"name\":\"param1\"}]"
	spec := pipelineSpec
	tmpl, err := template.New([]byte(pipelineSpec), template.TemplateOptions{})
	if err != nil {
		spec = pipelineSpec
	} else {
		paramsJSON, _ = tmpl.ParametersJSON()
		spec = string(tmpl.Bytes())
	}
	return &model.PipelineVersion{
		Name:            name,
		Parameters:      model.LargeText(paramsJSON),
		PipelineId:      pipelineId,
		CodeSourceUrl:   url,
		Description:     model.LargeText(description),
		Status:          model.PipelineVersionReady,
		PipelineSpec:    model.LargeText(spec),
		PipelineSpecURI: model.LargeText(pipelineSpecURI),
	}
}

var testWorkflow = util.NewWorkflow(&v1alpha1.Workflow{
	TypeMeta:   v1.TypeMeta{APIVersion: "argoproj.io/v1alpha1", Kind: "Workflow"},
	ObjectMeta: v1.ObjectMeta{Name: "hello-world-0", UID: "workflow1", Namespace: "ns1"},
	Spec: v1alpha1.WorkflowSpec{
		PodMetadata: &v1alpha1.Metadata{Labels: map[string]string{"pipelines.kubeflow.org/v2_component": "true"}},
		Entrypoint:  "testy",
		Templates: []v1alpha1.Template{{
			Name: "testy",
			Container: &corev1.Container{
				Image:   "docker/whalesay",
				Command: []string{"cowsay"},
				Args:    []string{"hello world"},
			},
		}},
		Arguments: v1alpha1.Arguments{Parameters: []v1alpha1.Parameter{{Name: "param1"}}},
	},
	Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
})

func testWorkflowWithoutStatus() *util.Workflow {
	workflow := testWorkflow.DeepCopy()
	workflow.Status = v1alpha1.WorkflowStatus{}
	return util.NewWorkflow(workflow)
}

type retryDuringTerminalReportDispatcher struct {
	apiserverPlugins.NoOpDispatcher
	manager  *ResourceManager
	runID    string
	retryErr error
}

func (d *retryDuringTerminalReportDispatcher) OnBeforeRunCreation(context.Context, *apiserverPlugins.PendingRun, util.ExecutionSpec) error {
	return nil
}

func (d *retryDuringTerminalReportDispatcher) OnRunEnd(ctx context.Context, _ *apiserverPlugins.PersistedRun) bool {
	d.retryErr = d.manager.RetryRun(ctx, d.runID)
	return true
}

func (d *retryDuringTerminalReportDispatcher) OnRunRetry(context.Context, *apiserverPlugins.PersistedRun) error {
	return nil
}

func (d *retryDuringTerminalReportDispatcher) PluginsRegistered() bool {
	return true
}

type countingTerminalReportDispatcher struct {
	apiserverPlugins.NoOpDispatcher
	onRunEndCalls int
}

func (d *countingTerminalReportDispatcher) OnBeforeRunCreation(context.Context, *apiserverPlugins.PendingRun, util.ExecutionSpec) error {
	return nil
}

func (d *countingTerminalReportDispatcher) OnRunEnd(context.Context, *apiserverPlugins.PersistedRun) bool {
	d.onRunEndCalls++
	return true
}

func (d *countingTerminalReportDispatcher) OnRunRetry(context.Context, *apiserverPlugins.PersistedRun) error {
	return nil
}

func (d *countingTerminalReportDispatcher) PluginsRegistered() bool {
	return true
}

type serviceAccountMutatingDispatcher struct {
	apiserverPlugins.NoOpDispatcher
	output       *apiv2.PluginOutput
	endedRuns    []*apiserverPlugins.PersistedRun
	rejectedRuns []*apiserverPlugins.PendingRun
}

func (serviceAccountMutatingDispatcher) PluginsRegistered() bool {
	return true
}

func (d *serviceAccountMutatingDispatcher) OnBeforeRunCreation(_ context.Context, run *apiserverPlugins.PendingRun, executionSpec util.ExecutionSpec) error {
	executionSpec.SetServiceAccount("plugin-sa")
	return apiserverPlugins.SetPendingRunPluginOutput(run, apiservermlflow.PluginName, d.output)
}

func (d *serviceAccountMutatingDispatcher) OnRunEnd(_ context.Context, run *apiserverPlugins.PersistedRun) bool {
	d.endedRuns = append(d.endedRuns, run)
	return true
}

func (d *serviceAccountMutatingDispatcher) OnRunCreationRejected(_ context.Context, run *apiserverPlugins.PendingRun) error {
	d.rejectedRuns = append(d.rejectedRuns, run)
	return nil
}

type patchCountingSwfClient struct {
	client.SwfClientInterface
	patchCalls int
}

func (c *patchCountingSwfClient) ScheduledWorkflow(namespace string) swfclientv1beta1.ScheduledWorkflowInterface {
	return &patchCountingScheduledWorkflowClient{
		ScheduledWorkflowInterface: c.SwfClientInterface.ScheduledWorkflow(namespace),
		patchCalls:                 &c.patchCalls,
	}
}

type patchCountingScheduledWorkflowClient struct {
	swfclientv1beta1.ScheduledWorkflowInterface
	patchCalls *int
}

func (c *patchCountingScheduledWorkflowClient) Patch(ctx context.Context, name string, patchType types.PatchType, data []byte, subresources ...string) (*swfapi.ScheduledWorkflow, error) {
	*c.patchCalls++
	return c.ScheduledWorkflowInterface.Patch(ctx, name, patchType, data, subresources...)
}

func TestReadRunLogFromArchiveStreamsObjectStoreFile(t *testing.T) {
	logArchive := archive.NewLogArchive("/logs", "main.log")
	execSpec, err := util.NewExecutionSpecJSON(util.CurrentExecutionType(), []byte(testWorkflow.ToStringForStore()))
	require.NoError(t, err)
	logPath, err := logArchive.GetLogObjectKey(execSpec, "node-id")
	require.NoError(t, err)

	objectStore := &readerOnlyObjectStore{
		files: map[string][]byte{
			logPath: []byte("archived log line\n"),
		},
	}
	manager := &ResourceManager{
		objectStore: objectStore,
		logArchive:  logArchive,
	}

	var dst bytes.Buffer
	err = manager.readRunLogFromArchive(context.Background(), testWorkflow.ToStringForStore(), "node-id", &dst)

	require.NoError(t, err)
	assert.Equal(t, []string{logPath}, objectStore.getFileReaderPaths)
	assert.Equal(t, "archived log line\n", dst.String())
}

// cancelAwareObjectStore wraps readerOnlyObjectStore but actually checks the
// context it's given, the way a real network-backed object store would.
type cancelAwareObjectStore struct {
	*readerOnlyObjectStore
}

func (m *cancelAwareObjectStore) GetFileReader(ctx context.Context, filePath string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.readerOnlyObjectStore.GetFileReader(ctx, filePath)
}

func TestReadRunLogFromArchivePropagatesCanceledContext(t *testing.T) {
	logArchive := archive.NewLogArchive("/logs", "main.log")
	execSpec, err := util.NewExecutionSpecJSON(util.CurrentExecutionType(), []byte(testWorkflow.ToStringForStore()))
	require.NoError(t, err)
	logPath, err := logArchive.GetLogObjectKey(execSpec, "node-id")
	require.NoError(t, err)

	objectStore := &cancelAwareObjectStore{
		readerOnlyObjectStore: &readerOnlyObjectStore{
			files: map[string][]byte{
				logPath: []byte("archived log line\n"),
			},
		},
	}
	manager := &ResourceManager{
		objectStore: objectStore,
		logArchive:  logArchive,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var dst bytes.Buffer
	err = manager.readRunLogFromArchive(ctx, testWorkflow.ToStringForStore(), "node-id", &dst)

	require.Error(t, err)
	assert.Contains(t, err.Error(), context.Canceled.Error())
}

func TestReadPipelineSpecFromObjectStoreUsesReaderAndLimit(t *testing.T) {
	objectStore := &readerOnlyObjectStore{
		files: map[string][]byte{
			"pipeline-spec.yaml": []byte("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\n"),
		},
	}
	manager := &ResourceManager{objectStore: objectStore}

	pipelineSpec, err := manager.readPipelineSpecFromObjectStore(context.Background(), "pipeline-spec.yaml")

	require.NoError(t, err)
	assert.Equal(t, []string{"pipeline-spec.yaml"}, objectStore.getFileReaderPaths)
	assert.Equal(t, "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\n", string(pipelineSpec))
}

func TestReadPipelineSpecFromObjectStoreRejectsOversizedFile(t *testing.T) {
	objectStore := &readerOnlyObjectStore{
		files: map[string][]byte{
			"pipeline-spec.yaml": bytes.Repeat([]byte("x"), common.MaxFileLength+1),
		},
	}
	manager := &ResourceManager{objectStore: objectStore}

	_, err := manager.readPipelineSpecFromObjectStore(context.Background(), "pipeline-spec.yaml")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Pipeline spec file size too large")
	assert.Equal(t, []string{"pipeline-spec.yaml"}, objectStore.getFileReaderPaths)
}

func TestReadPipelineSpecConfiguredLimit(t *testing.T) {
	objectStore := &readerOnlyObjectStore{files: map[string][]byte{"pipeline-spec.yaml": []byte("0123456789")}}
	manager := &ResourceManager{objectStore: objectStore}
	t.Setenv(common.MaxPipelineSpecBytesEnv, "10")
	got, err := manager.readPipelineSpecFromObjectStore(context.Background(), "pipeline-spec.yaml")
	require.NoError(t, err)
	require.Len(t, got, 10)
	t.Setenv(common.MaxPipelineSpecBytesEnv, "9")
	_, err = manager.readPipelineSpecFromObjectStore(context.Background(), "pipeline-spec.yaml")
	require.ErrorContains(t, err, common.MaxPipelineSpecBytesEnv)
	t.Setenv(common.MaxPipelineSpecBytesEnv, "invalid")
	_, err = manager.readPipelineSpecFromObjectStore(context.Background(), "pipeline-spec.yaml")
	require.ErrorContains(t, err, "Invalid pipeline size limit configuration")
}

func TestFetchTemplateFromPipelineVersionPropagatesCanceledContext(t *testing.T) {
	objectStore := &cancelAwareObjectStore{
		readerOnlyObjectStore: &readerOnlyObjectStore{
			files: map[string][]byte{
				"spec-uri.yaml": []byte(v2SpecHelloWorld),
			},
		},
	}
	manager := &ResourceManager{objectStore: objectStore}

	pv := &model.PipelineVersion{
		PipelineSpecURI: "spec-uri.yaml",
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := manager.fetchTemplateFromPipelineVersion(ctx, pv)
	require.Error(t, err)
	assert.Contains(t, err.Error(), context.Canceled.Error())
}

func TestFetchTemplateFromPipelineSpecPropagatesCanceledContext(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	objectStore := &cancelAwareObjectStore{
		readerOnlyObjectStore: &readerOnlyObjectStore{
			files: map[string][]byte{
				"spec-uri.yaml": []byte(v2SpecHelloWorld),
			},
		},
	}
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	manager.objectStore = objectStore

	p, err := store.PipelineStore().CreatePipeline(createPipelineV1("test-p"))
	require.NoError(t, err)

	pv := &model.PipelineVersion{
		PipelineId:      p.UUID,
		Name:            "v1",
		Status:          model.PipelineVersionReady,
		PipelineSpecURI: "spec-uri.yaml",
	}
	pvCreated, err := store.PipelineStore().CreatePipelineVersion(pv)
	require.NoError(t, err)

	spec := &model.PipelineSpec{
		PipelineId:        p.UUID,
		PipelineVersionId: pvCreated.UUID,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err = manager.fetchTemplateFromPipelineSpec(ctx, spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), context.Canceled.Error())
}

func TestGetPipelineLatestTemplatePropagatesCanceledContext(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	objectStore := &cancelAwareObjectStore{
		readerOnlyObjectStore: &readerOnlyObjectStore{
			files: map[string][]byte{
				"spec-uri.yaml": []byte(v2SpecHelloWorld),
			},
		},
	}
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	manager.objectStore = objectStore

	p, err := store.PipelineStore().CreatePipeline(createPipelineV1("test-p"))
	require.NoError(t, err)

	pv := &model.PipelineVersion{
		PipelineId:      p.UUID,
		Name:            "v1",
		Status:          model.PipelineVersionReady,
		PipelineSpecURI: "spec-uri.yaml",
	}
	_, err = store.PipelineStore().CreatePipelineVersion(pv)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = manager.getPipelineLatestTemplate(ctx, p.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), context.Canceled.Error())
}

func TestPrepareJobWorkflowUnpinnedPipelinePropagatesCanceledContext(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	objectStore := &cancelAwareObjectStore{
		readerOnlyObjectStore: &readerOnlyObjectStore{
			files: map[string][]byte{
				"spec-uri.yaml": []byte(v2SpecHelloWorld),
			},
		},
	}
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	manager.objectStore = objectStore

	p, err := store.PipelineStore().CreatePipeline(createPipelineV1("test-p"))
	require.NoError(t, err)

	pv := &model.PipelineVersion{
		PipelineId:      p.UUID,
		Name:            "v1",
		Status:          model.PipelineVersionReady,
		PipelineSpecURI: "spec-uri.yaml",
	}
	_, err = store.PipelineStore().CreatePipelineVersion(pv)
	require.NoError(t, err)

	job := &model.Job{
		DisplayName: "test-job",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineId: p.UUID,
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = manager.prepareJobWorkflow(ctx, job)
	require.Error(t, err)
	assert.Contains(t, err.Error(), context.Canceled.Error())
}

type fallbackCancelObjectStore struct {
	*readerOnlyObjectStore
	onGetFileReader func(ctx context.Context, filePath string) (io.ReadCloser, error)
}

func (m *fallbackCancelObjectStore) GetFileReader(ctx context.Context, filePath string) (io.ReadCloser, error) {
	if m.onGetFileReader != nil {
		return m.onGetFileReader(ctx, filePath)
	}
	return m.readerOnlyObjectStore.GetFileReader(ctx, filePath)
}

func TestFetchTemplateFromPipelineVersionPropagatesCanceledContextOnFallback(t *testing.T) {
	pv := &model.PipelineVersion{
		PipelineId:      "pipeline-1",
		UUID:            "version-1",
		PipelineSpecURI: "missing-uri.yaml",
	}

	readerStore := &readerOnlyObjectStore{
		files: map[string][]byte{},
	}
	versionKey := readerStore.GetPipelineKey(pv.UUID)
	pipelineKey := readerStore.GetPipelineKey(pv.PipelineId)

	versionStarted := make(chan struct{})
	objectStore := &fallbackCancelObjectStore{
		readerOnlyObjectStore: readerStore,
		onGetFileReader: func(ctx context.Context, filePath string) (io.ReadCloser, error) {
			readerStore.getFileReaderPaths = append(readerStore.getFileReaderPaths, filePath)
			if filePath == versionKey {
				close(versionStarted)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, util.NewInternalServerError(errors.New("not found"), "file not found")
		},
	}
	manager := &ResourceManager{objectStore: objectStore}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		<-versionStarted
		cancel()
	}()

	_, _, err := manager.fetchTemplateFromPipelineVersion(ctx, pv)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{"missing-uri.yaml", versionKey}, readerStore.getFileReaderPaths)
	assert.NotContains(t, readerStore.getFileReaderPaths, pipelineKey)
}

func TestCreateJobUnpinnedPipelineOversizedTemplatePreservesInvalidArgument(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()

	t.Setenv(common.MaxPipelineSpecBytesEnv, "16")
	objectStore := &readerOnlyObjectStore{
		files: map[string][]byte{
			"spec-uri.yaml": bytes.Repeat([]byte("x"), 32),
		},
	}
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	manager.objectStore = objectStore

	p, err := store.PipelineStore().CreatePipeline(createPipelineV1("test-p"))
	require.NoError(t, err)

	pv := &model.PipelineVersion{
		PipelineId:      p.UUID,
		Name:            "v1",
		Status:          model.PipelineVersionReady,
		PipelineSpecURI: "spec-uri.yaml",
	}
	pvCreated, err := store.PipelineStore().CreatePipelineVersion(pv)
	require.NoError(t, err)

	job := &model.Job{
		DisplayName: "test-job",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineId: p.UUID,
		},
	}

	_, err = manager.CreateJob(context.Background(), job)
	require.Error(t, err)
	grpcErr := util.ToGRPCError(err)
	assert.Equal(t, codes.InvalidArgument, status.Code(grpcErr))
	assert.Equal(
		t,
		[]string{
			"spec-uri.yaml",
			objectStore.GetPipelineKey(pvCreated.UUID),
			objectStore.GetPipelineKey(p.UUID),
		},
		objectStore.getFileReaderPaths,
	)
}

// Util function to create an initial state with pipeline uploaded
func initWithPipeline(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Pipeline, *model.PipelineVersion) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	p1 := createPipeline("p1", "", "ns1")
	p, _ := manager.CreatePipeline(p1)
	pv1 := createPipelineVersion(
		p.UUID,
		"p1/v1",
		"v1",
		"url://namespaces/ns1/pipelines/p1/versions/v1",
		v2SpecHelloWorld,
		"uri://namespaces/ns1/pipelines/p1/versions/v1/p1v1.yaml",
		"ns1",
	)
	pv, err := manager.CreatePipelineVersion(pv1)
	assert.Nil(t, err)
	return store, manager, p, pv
}

func initWithExperiment(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Experiment) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	apiExperiment := &model.Experiment{Name: "e1", Namespace: "ns1"}
	experiment, err := manager.CreateExperiment(apiExperiment)
	assert.Nil(t, err)
	return store, manager, experiment
}

func initWithExperimentAndPipeline(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Experiment, *model.Pipeline, *model.PipelineVersion) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	apiExperiment := &model.Experiment{Name: "e1"}
	experiment, err := manager.CreateExperiment(apiExperiment)
	assert.Nil(t, err)
	p1 := createPipeline("p1", "", "ns1")
	p, _ := manager.CreatePipeline(p1)
	pv1 := createPipelineVersion(
		p.UUID,
		"p1/v1",
		"v1",
		"url://namespaces/ns1/pipelines/p1/versions/v1",
		v2SpecHelloWorld,
		"uri://namespaces/ns1/pipelines/p1/versions/v1/p1v1.yaml",
		"ns1",
	)
	pv, err := manager.CreatePipelineVersion(pv1)
	assert.Nil(t, err)
	return store, manager, experiment, p, pv
}

// Util function to create an initial state with pipeline uploaded
func initWithJob(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Job) {
	store, manager, exp := initWithExperiment(t)
	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
		ExperimentId: exp.UUID,
	}
	j, err := manager.CreateJob(context.Background(), job)
	assert.Nil(t, err)

	return store, manager, j
}

// Util function to create an initial state with pipeline uploaded
func initWithJobV2(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Job) {
	store, manager, exp := initWithExperiment(t)
	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   "{\"text\":\"world\"}",
				PipelineRoot: "job-1-root",
			},
		},
		ExperimentId: exp.UUID,
	}
	j, err := manager.CreateJob(context.Background(), job)
	assert.Nil(t, err)

	return store, manager, j
}

func initWithOneTimeRun(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Run) {
	store, manager, exp := initWithExperiment(t)
	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: exp.UUID,
	}
	runDetail, err := manager.CreateRun(context.Background(), apiRun)
	assert.Nil(t, err)
	return store, manager, runDetail
}

func syncWorkflowReportWithFakeCluster(t *testing.T, store *FakeClientManager, workflow *util.Workflow) {
	t.Helper()
	ctx := context.Background()
	workflowClient := store.ExecClient().Execution(workflow.ExecutionNamespace())
	liveWorkflow, err := workflowClient.Get(ctx, workflow.ExecutionName(), v1.GetOptions{})
	if util.IsNotFound(err) {
		_, err = workflowClient.Create(ctx, workflow, v1.CreateOptions{})
		require.NoError(t, err)
		return
	}
	require.NoError(t, err)
	workflow.ExecutionObjectMeta().UID = liveWorkflow.ExecutionObjectMeta().UID
	workflow.SetVersion(liveWorkflow.Version())
	_, err = workflowClient.Update(ctx, workflow, v1.UpdateOptions{})
	require.NoError(t, err)
}

func storedWorkflowUID(t *testing.T, run *model.Run) types.UID {
	t.Helper()
	manifest := run.WorkflowRuntimeManifest
	if manifest == "" {
		manifest = run.PipelineRuntimeManifest
	}
	workflow, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(manifest))
	require.NoError(t, err)
	require.NoError(t, workflow.Decompress())
	return workflow.ExecutionObjectMeta().UID
}

func persistLegacyRuntimeManifestWithoutUID(t *testing.T, store *FakeClientManager, run *model.Run, clearNamespace bool) {
	t.Helper()
	workflow, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.WorkflowRuntimeManifest))
	require.NoError(t, err)
	legacyManifest := util.NewWorkflow(workflow.(*util.Workflow).DeepCopy())
	legacyManifest.UID = ""
	namespace := run.Namespace
	if clearNamespace {
		legacyManifest.Namespace = ""
		namespace = model.NoNamespace
	}
	_, err = store.DB().Exec(
		`UPDATE run_details SET Namespace = ?, WorkflowRuntimeManifest = ? WHERE UUID = ?`,
		namespace, legacyManifest.ToStringForStore(), run.UUID)
	require.NoError(t, err)
	if clearNamespace {
		_, err = store.DB().Exec(
			`DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = ? AND ReferenceType = ?`,
			run.UUID,
			model.RunResourceType,
			model.NamespaceResourceType,
		)
		require.NoError(t, err)
	}
}

type createNameCollisionWorkflowClient struct {
	util.ExecutionInterface
}

func (c *createNameCollisionWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	if _, err := c.Get(ctx, execSpec.ExecutionName(), v1.GetOptions{}); err == nil {
		return nil, apierrors.NewAlreadyExists(
			schema.GroupResource{Group: "argoproj.io", Resource: "workflows"},
			execSpec.ExecutionName())
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	return c.ExecutionInterface.Create(ctx, execSpec, opts)
}

func initWithOneTimeRunV2(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Run) {
	store, manager, exp := initWithExperiment(t)
	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig: model.RuntimeConfig{
				Parameters: "{\"text\":\"world\"}",
			},
		},
		ExperimentId: exp.UUID,
	}
	runDetail, err := manager.CreateRun(context.Background(), apiRun)
	assert.Nil(t, err)
	return store, manager, runDetail
}

func initWithOneTimeFailedRun(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Run) {
	store, manager, exp := initWithExperiment(t)
	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: exp.UUID,
	}
	ctx := context.Background()
	runDetail, err := manager.CreateRun(ctx, apiRun)
	assert.Nil(t, err)
	updatedWorkflow := util.NewWorkflow(testWorkflow.DeepCopy())
	updatedWorkflow.SetServiceAccount(runDetail.ServiceAccount)
	updatedWorkflow.SetLabels(util.LabelKeyWorkflowRunId, runDetail.UUID)
	updatedWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	updatedWorkflow.Status.Nodes = map[string]v1alpha1.NodeStatus{"node1": {Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed}}
	syncWorkflowReportWithFakeCluster(t, store, updatedWorkflow)
	_, err = manager.ReportWorkflowResource(ctx, updatedWorkflow)
	assert.Nil(t, err)
	return store, manager, runDetail
}

func initWithOneTimeFailedRunCompressed(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Run) {
	store, manager, exp := initWithExperiment(t)
	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: exp.UUID,
	}
	ctx := context.Background()
	runDetail, err := manager.CreateRun(ctx, apiRun)
	assert.Nil(t, err)
	updatedWorkflow := util.NewWorkflow(testWorkflow.DeepCopy())
	updatedWorkflow.SetServiceAccount(runDetail.ServiceAccount)
	updatedWorkflow.SetLabels(util.LabelKeyWorkflowRunId, runDetail.UUID)
	updatedWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	nodes := map[string]v1alpha1.NodeStatus{"node1": {Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed}}
	nodeData, err := json.Marshal(nodes)
	assert.Nil(t, err)
	updatedWorkflow.Status.CompressedNodes = file.CompressEncodeString(ctx, string(nodeData))
	syncWorkflowReportWithFakeCluster(t, store, updatedWorkflow)
	_, err = manager.ReportWorkflowResource(ctx, updatedWorkflow)
	assert.Nil(t, err)
	return store, manager, runDetail
}

func initWithOneTimeFailedRunOffloaded(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Run) {
	store, manager, exp := initWithExperiment(t)
	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: exp.UUID,
	}
	ctx := context.Background()
	runDetail, err := manager.CreateRun(ctx, apiRun)
	assert.Nil(t, err)
	updatedWorkflow := util.NewWorkflow(testWorkflow.DeepCopy())
	updatedWorkflow.SetServiceAccount(runDetail.ServiceAccount)
	updatedWorkflow.SetLabels(util.LabelKeyWorkflowRunId, runDetail.UUID)
	updatedWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	updatedWorkflow.Status.OffloadNodeStatusVersion = "offload-hash"
	syncWorkflowReportWithFakeCluster(t, store, updatedWorkflow)

	// Persist an offloaded terminal snapshot without ReportWorkflowResource's
	// hydrate-on-finalize gate so RetryRun tests can exercise hydrate-at-retry
	// (and the CanRetry rejection when hydration is unavailable).
	runDetail.WorkflowRuntimeManifest = model.LargeText(updatedWorkflow.ToStringForStore())
	runDetail.Conditions = string(v1alpha1.WorkflowFailed)
	runDetail.State = model.RuntimeStateFailed
	runDetail.FinishedAtInSec = 1
	require.NoError(t, manager.runStore.UpdateRun(runDetail))
	return store, manager, runDetail
}

type retryWorkflowExecClient struct {
	workflowClient util.ExecutionInterface
}

func (c *retryWorkflowExecClient) Execution(namespace string) util.ExecutionInterface {
	return c.workflowClient
}

func (c *retryWorkflowExecClient) Compare(old, new interface{}) bool {
	return false
}

type recordingCreateWorkflowClient struct {
	*client.FakeWorkflowClient
	createdSpec                *v1alpha1.Workflow
	serverCreationTimestamp    v1.Time
	updateSawCreationTimestamp bool
}

func (c *recordingCreateWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	workflow, ok := execSpec.(*util.Workflow)
	if !ok {
		return nil, fmt.Errorf("expected Workflow create, got %T", execSpec)
	}
	c.createdSpec = workflow.DeepCopy()
	created, err := c.FakeWorkflowClient.Create(ctx, execSpec, opts)
	if err != nil {
		return nil, err
	}
	created.ExecutionObjectMeta().CreationTimestamp = c.serverCreationTimestamp
	return created, nil
}

func (c *recordingCreateWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	c.updateSawCreationTimestamp = execSpec.ExecutionObjectMeta().CreationTimestamp.Equal(&c.serverCreationTimestamp)
	return c.FakeWorkflowClient.Update(ctx, execSpec, opts)
}

type deleteOnFirstUpdateWorkflowClient struct {
	*client.FakeWorkflowClient
	deleteOnNextUpdate bool
}

func (c *deleteOnFirstUpdateWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	if c.deleteOnNextUpdate {
		c.deleteOnNextUpdate = false
		if err := c.Delete(ctx, execSpec.ExecutionName(), v1.DeleteOptions{}); err != nil {
			return nil, err
		}
		return nil, apierrors.NewNotFound(
			schema.GroupResource{Group: "argoproj.io", Resource: "workflows"},
			execSpec.ExecutionName(),
		)
	}
	return c.FakeWorkflowClient.Update(ctx, execSpec, opts)
}

type replaceOnFirstUpdateWorkflowClient struct {
	*client.FakeWorkflowClient
	replaceOnNextUpdate bool
}

func (c *replaceOnFirstUpdateWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	if c.replaceOnNextUpdate {
		c.replaceOnNextUpdate = false
		if err := c.Delete(ctx, execSpec.ExecutionName(), v1.DeleteOptions{}); err != nil {
			return nil, err
		}
		suspend := true
		labels := map[string]string{}
		annotations := map[string]string{}
		meta := execSpec.ExecutionObjectMeta()
		if meta != nil && meta.Labels != nil {
			for key, value := range meta.Labels {
				labels[key] = value
			}
		}
		// Simulate our own create-only placeholder for this claim: it omits
		// retry-generation but carries the placeholder-claim marker.
		if meta != nil {
			runID := labels[util.LabelKeyWorkflowRunId]
			nonce := ""
			if meta.Annotations != nil {
				nonce = meta.Annotations[util.AnnotationKeyRetryClaimNonce]
			}
			if generationRaw, ok := meta.Annotations[util.AnnotationKeyRetryGeneration]; ok && runID != "" && nonce != "" {
				if generation, err := strconv.ParseInt(generationRaw, 10, 64); err == nil && generation > 0 {
					annotations[util.AnnotationKeyRetryPlaceholderClaim] = util.RetryPlaceholderClaimValue(runID, generation, nonce)
					annotations[util.AnnotationKeyRetryClaimNonce] = nonce
				}
			}
		}
		_, err := c.Create(ctx, util.NewWorkflow(&v1alpha1.Workflow{
			ObjectMeta: v1.ObjectMeta{
				Name:        execSpec.ExecutionName(),
				Namespace:   execSpec.ExecutionNamespace(),
				Labels:      labels,
				Annotations: annotations,
			},
			Spec: v1alpha1.WorkflowSpec{Suspend: &suspend},
		}), v1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		return nil, apierrors.NewConflict(
			schema.GroupResource{Group: "argoproj.io", Resource: "workflows"},
			execSpec.ExecutionName(), errors.New("workflow replaced"),
		)
	}
	return c.FakeWorkflowClient.Update(ctx, execSpec, opts)
}

type updateConflictWorkflowClient struct {
	*client.FakeWorkflowClient
	updateConflictsRemaining int
	createCalls              int
}

func (c *updateConflictWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	if c.updateConflictsRemaining > 0 {
		c.updateConflictsRemaining--
		return nil, apierrors.NewConflict(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, execSpec.ExecutionName(), errors.New("stale workflow"))
	}
	return c.FakeWorkflowClient.Update(ctx, execSpec, opts)
}

func (c *updateConflictWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	c.createCalls++
	return nil, apierrors.NewAlreadyExists(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, execSpec.ExecutionName())
}

type persistentConflictWorkflowClient struct {
	*client.FakeWorkflowClient
	updateCalls int
	createCalls int
}

func (c *persistentConflictWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	c.updateCalls++
	return nil, apierrors.NewConflict(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, execSpec.ExecutionName(), errors.New("stale workflow"))
}

func (c *persistentConflictWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	c.createCalls++
	return c.FakeWorkflowClient.Create(ctx, execSpec, opts)
}

type createAlreadyExistsWorkflowClient struct {
	*client.FakeWorkflowClient
	updateNotFoundRemaining      int
	createAlreadyExistsRemaining int
}

func (c *createAlreadyExistsWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	if c.updateNotFoundRemaining > 0 {
		c.updateNotFoundRemaining--
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, execSpec.ExecutionName())
	}
	return c.FakeWorkflowClient.Update(ctx, execSpec, opts)
}

func (c *createAlreadyExistsWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	if c.createAlreadyExistsRemaining > 0 {
		c.createAlreadyExistsRemaining--
		return nil, apierrors.NewAlreadyExists(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, execSpec.ExecutionName())
	}
	return c.FakeWorkflowClient.Create(ctx, execSpec, opts)
}

type retryableGetFailureWorkflowClient struct {
	*client.FakeWorkflowClient
	getFailuresRemaining int
	createCalls          int
}

func (c *retryableGetFailureWorkflowClient) Get(ctx context.Context, name string, options v1.GetOptions) (util.ExecutionSpec, error) {
	if c.getFailuresRemaining > 0 {
		c.getFailuresRemaining--
		return nil, apierrors.NewServiceUnavailable("apiserver temporarily unavailable")
	}
	return c.FakeWorkflowClient.Get(ctx, name, options)
}

func (c *retryableGetFailureWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	c.createCalls++
	return c.FakeWorkflowClient.Create(ctx, execSpec, opts)
}

type retryableUpdateFailureWorkflowClient struct {
	*client.FakeWorkflowClient
	updateFailuresRemaining int
	updateCalls             int
	createCalls             int
}

func (c *retryableUpdateFailureWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	c.updateCalls++
	if c.updateFailuresRemaining > 0 {
		c.updateFailuresRemaining--
		return nil, apierrors.NewServiceUnavailable("apiserver temporarily unavailable")
	}
	return c.FakeWorkflowClient.Update(ctx, execSpec, opts)
}

// terminateAfterActivationWorkflowClient invokes onActivated once after an
// Update that stamps retry-generation (activation), modeling TerminateRun
// racing the retry persist write.
type terminateAfterActivationWorkflowClient struct {
	*client.FakeWorkflowClient
	onActivated func()
	activated   bool
}

func (c *terminateAfterActivationWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	updated, err := c.FakeWorkflowClient.Update(ctx, execSpec, opts)
	if err != nil || c.activated || c.onActivated == nil || updated == nil {
		return updated, err
	}
	if _, ok := updated.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration]; ok {
		c.activated = true
		c.onActivated()
	}
	return updated, err
}

func (c *retryableUpdateFailureWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	c.createCalls++
	return c.FakeWorkflowClient.Create(ctx, execSpec, opts)
}

type genericUpdateFailureWorkflowClient struct {
	*client.FakeWorkflowClient
	createCalls int
}

// applyThenErrorOnUpdateWorkflowClient commits the Update into the fake store,
// then returns an error so RetryRun exercises post-apply adoption.
type applyThenErrorOnUpdateWorkflowClient struct {
	*client.FakeWorkflowClient
	updateErr   error
	updateCalls int
}

func (c *applyThenErrorOnUpdateWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	c.updateCalls++
	updated, err := c.FakeWorkflowClient.Update(ctx, execSpec, opts)
	if err != nil {
		return nil, err
	}
	if c.updateErr != nil {
		return updated, c.updateErr
	}
	return updated, errors.New("applied update returned error")
}

// terminalReportBeforeRetryPersistStore simulates a same-generation terminal
// report for the pre-retry Workflow winning the persist CAS.
type terminalReportBeforeRetryPersistStore struct {
	storage.RunStoreInterface
	oldManifest model.LargeText
}

func (s *terminalReportBeforeRetryPersistStore) UpdateRunIfClaimStillPending(run *model.Run) (bool, error) {
	existing, err := s.GetRun(run.UUID, false)
	if err != nil {
		return false, err
	}
	existing.State = model.RuntimeStateSucceeded
	existing.Conditions = string(model.RuntimeStateSucceeded.ToExecutionPhase())
	existing.FinishedAtInSec = 777
	existing.WorkflowRuntimeManifest = s.oldManifest
	if err := s.UpdateRun(existing); err != nil {
		return false, err
	}
	return s.RunStoreInterface.UpdateRunIfClaimStillPending(run)
}

// forbiddenCreateWorkflowClient returns NotFound on Get and Forbidden on Create
// so RetryRun takes the definitive-unapplied rollback path.
type forbiddenCreateWorkflowClient struct {
	*client.FakeWorkflowClient
	onCreate func()
}

func (c *forbiddenCreateWorkflowClient) Get(ctx context.Context, name string, opts v1.GetOptions) (util.ExecutionSpec, error) {
	return nil, apierrors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, name)
}

func (c *forbiddenCreateWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	if c.onCreate != nil {
		c.onCreate()
		c.onCreate = nil
	}
	return nil, apierrors.NewForbidden(
		schema.GroupResource{Group: "argoproj.io", Resource: "workflows"},
		execSpec.ExecutionName(),
		errors.New("denied"),
	)
}

type deleteFailureWorkflowClient struct {
	*client.FakeWorkflowClient
}

func (c *deleteFailureWorkflowClient) Delete(context.Context, string, v1.DeleteOptions) error {
	return errors.New("failed to delete workflow")
}

type countingWorkflowClient struct {
	*client.FakeWorkflowClient
	getCalls int
}

func (c *countingWorkflowClient) Get(ctx context.Context, name string, options v1.GetOptions) (util.ExecutionSpec, error) {
	c.getCalls++
	return c.FakeWorkflowClient.Get(ctx, name, options)
}

type transientDeleteFailureWorkflowClient struct {
	*client.FakeWorkflowClient
	deleteFailuresRemaining int
	deleteCalls             int
}

func (c *transientDeleteFailureWorkflowClient) Delete(ctx context.Context, name string, options v1.DeleteOptions) error {
	c.deleteCalls++
	if c.deleteFailuresRemaining > 0 {
		c.deleteFailuresRemaining--
		return apierrors.NewServiceUnavailable("apiserver temporarily unavailable")
	}
	return c.FakeWorkflowClient.Delete(ctx, name, options)
}

type disappearBeforeDeleteLookupWorkflowClient struct {
	*client.FakeWorkflowClient
	getCalls int
}

func (c *disappearBeforeDeleteLookupWorkflowClient) Get(ctx context.Context, name string, options v1.GetOptions) (util.ExecutionSpec, error) {
	c.getCalls++
	if c.getCalls == 2 {
		if err := c.Delete(ctx, name, v1.DeleteOptions{}); err != nil {
			return nil, err
		}
	}
	return c.FakeWorkflowClient.Get(ctx, name, options)
}

type notFoundOnOrphanDeleteWorkflowClient struct {
	*client.FakeWorkflowClient
	getCalls    int
	deleteCalls int
}

func (c *notFoundOnOrphanDeleteWorkflowClient) Get(ctx context.Context, name string, options v1.GetOptions) (util.ExecutionSpec, error) {
	c.getCalls++
	return c.FakeWorkflowClient.Get(ctx, name, options)
}

func (c *notFoundOnOrphanDeleteWorkflowClient) Delete(ctx context.Context, name string, options v1.DeleteOptions) error {
	c.deleteCalls++
	if err := c.FakeWorkflowClient.Delete(ctx, name, options); err != nil {
		return err
	}
	return apierrors.NewNotFound(
		schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, name)
}

type updateBeforeFirstDeleteWorkflowClient struct {
	*client.FakeWorkflowClient
	deleteCalls int
}

func (c *updateBeforeFirstDeleteWorkflowClient) Delete(ctx context.Context, name string, options v1.DeleteOptions) error {
	c.deleteCalls++
	if c.deleteCalls == 1 {
		workflow, err := c.Get(ctx, name, v1.GetOptions{})
		if err != nil {
			return err
		}
		if _, err := c.Update(ctx, workflow, v1.UpdateOptions{}); err != nil {
			return err
		}
	}
	return c.FakeWorkflowClient.Delete(ctx, name, options)
}

type replaceBeforeOrphanDeleteLookupWorkflowClient struct {
	*client.FakeWorkflowClient
	getCalls int
}

func (c *replaceBeforeOrphanDeleteLookupWorkflowClient) Get(ctx context.Context, name string, options v1.GetOptions) (util.ExecutionSpec, error) {
	c.getCalls++
	if c.getCalls != 2 {
		return c.FakeWorkflowClient.Get(ctx, name, options)
	}

	current, err := c.FakeWorkflowClient.Get(ctx, name, options)
	if err != nil {
		return nil, err
	}
	metadata := current.ExecutionObjectMeta()
	if err := c.Delete(ctx, name, v1.DeleteOptions{}); err != nil {
		return nil, err
	}
	replacement := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              name,
			Namespace:         current.ExecutionNamespace(),
			Labels:            metadata.Labels,
			CreationTimestamp: metadata.CreationTimestamp,
		},
	})
	return c.Create(ctx, replacement, v1.CreateOptions{})
}

type retryBeforeDeleteWorkflowClient struct {
	*client.FakeWorkflowClient
	manager        *ResourceManager
	runID          string
	retryAttempted bool
	retryErr       error
}

func (c *retryBeforeDeleteWorkflowClient) Delete(ctx context.Context, name string, options v1.DeleteOptions) error {
	if !c.retryAttempted {
		c.retryAttempted = true
		c.retryErr = c.manager.RetryRun(ctx, c.runID)
	}
	return c.FakeWorkflowClient.Delete(ctx, name, options)
}

func (c *genericUpdateFailureWorkflowClient) Update(ctx context.Context, execSpec util.ExecutionSpec, opts v1.UpdateOptions) (util.ExecutionSpec, error) {
	return nil, errors.New("transient update failure")
}

func (c *genericUpdateFailureWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	c.createCalls++
	return nil, apierrors.NewAlreadyExists(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, execSpec.ExecutionName())
}

func seedRetryWorkflow(t *testing.T, manager *ResourceManager, runID string, workflowClient util.ExecutionInterface) {
	t.Helper()
	run, err := manager.GetRun(runID)
	require.NoError(t, err)
	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.WorkflowRuntimeManifest))
	require.NoError(t, err)
	require.NoError(t, execSpec.Decompress())
	require.NoError(t, execSpec.Hydrate(context.Background()))
	retryExecSpec, _, err := execSpec.GenerateRetryExecution()
	require.NoError(t, err)
	_, err = workflowClient.Create(context.Background(), retryExecSpec, v1.CreateOptions{})
	require.NoError(t, err)
}

// Tests CreatePipeline and CreatePipelineVersion
func TestCreatePipeline(t *testing.T) {
	tt := []struct {
		msg            string
		name           string // optional
		description    string // optional
		template       string // pipeline template
		badObjectStore bool   // optional, object requests always fail
		badDB          bool   // optional, DB request always fail
		// The following are expected results.
		model        *model.Pipeline        // optional, expected pipeline model when success
		modelVersion *model.PipelineVersion // optional, expected pipeline model when success
		// To verify an error, set the errorCode and
		// optionally set errorMsg and errorIs based on the test's needs.
		errorCode codes.Code
		errorMsg  string // error message
		errorIs   error  // verify a wrapped error is specific instance
	}{
		{
			msg:         "HappyCase",
			template:    v2SpecHelloWorld,
			name:        "p_v",
			description: "test",
			model:       createPipeline("p_v", "test", "user1"),
		},
		{
			msg:      "ComplexPipeline",
			template: v2SpecHelloWorld,
			name:     "complex",
			model:    createPipeline("complex", "", "user1"),
		},
		{
			msg:       "InvalidTemplate",
			template:  "I am invalid yaml",
			model:     createPipeline("InvalidYAML", "", "user1"),
			errorCode: codes.InvalidArgument,
			errorIs:   template.ErrorInvalidPipelineSpec,
		},
		{
			msg:       "BadDB",
			template:  v2SpecHelloWorld,
			badDB:     true,
			errorCode: codes.Internal,
			errorMsg:  "database is closed",
			model:     createPipeline("BadDB", "", "user1"),
		},
		{
			msg:      "V2PipelineSpec",
			template: v2SpecHelloWorld,
			name:     "v2spec",
			model:    createPipeline("v2 spec", "", "user1"),
		},
	}
	for _, test := range tt {
		t.Run(test.msg, func(t *testing.T) {
			var pipelineVersion, pv *model.PipelineVersion
			// setup
			store := NewFakeClientManagerOrFatalV2()
			defer store.Close()
			manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
			if test.badObjectStore {
				manager.objectStore = &FakeBadObjectStore{}
			}
			if test.badDB {
				store.DB().Close()
			}

			// start test
			if test.name == "" {
				test.name = "my_pipeline_name"
			}
			pipeline, err := manager.CreatePipeline(
				test.model,
			)
			if err == nil {
				pv = createPipelineVersion(
					pipeline.UUID,
					pipeline.Name,
					string(pipeline.Description),
					fmt.Sprintf("url://%v", pipeline.Name),
					test.template,
					fmt.Sprintf("uri://pipelines/%v/versions/v1/spec.yaml", pipeline.Name),
					pipeline.Namespace,
				)
				pipelineVersion, err = manager.CreatePipelineVersion(
					pv,
				)
			}

			// verify result
			if test.errorCode != 0 {
				require.NotNil(t, err)
				assert.Equal(t, test.errorCode, err.(*util.UserError).ExternalStatusCode())
				if test.errorMsg != "" {
					assert.Contains(t, err.Error(), test.errorMsg)
				}
				if test.errorIs != nil {
					assert.ErrorIs(t, err, test.errorIs)
				}
				return
			}
			require.Nil(t, err)

			test.model.CreatedAtInSec = 1
			test.model.Status = "READY"
			test.model.UUID = pipeline.UUID
			assert.Equal(t, test.model, pipeline)

			pv.UUID = pipelineVersion.UUID
			pv.PipelineId = pipelineVersion.PipelineId
			pv.CreatedAtInSec = 2
			pv.Status = "READY"
			pv.Parameters = pipelineVersion.Parameters
			assert.Equal(t, pv, pipelineVersion)
		})
	}
}

// Tests CreatePipelineVersion
func TestCreatePipelineVersion(t *testing.T) {
	initEnvVars()
	tt := []struct {
		msg            string
		template       string                 // pipeline template
		version        *model.PipelineVersion // optional
		badObjectStore bool                   // optional, object requests always fail
		badDB          bool                   // optional, DB request always fail
		// The following are expected results.
		model *model.PipelineVersion // optional, expected version model when success
		// To verify an error, set the errorCode and
		// optionally set errorMsg and errorIs based on the test's needs.
		errorCode codes.Code
		errorMsg  string // error message
		errorIs   error  // verify a wrapped error is specific instance
	}{
		{
			msg:      "HappyCase",
			template: v2SpecHelloWorld,
			version: &model.PipelineVersion{
				Name:        "p_v",
				Description: model.LargeText("test"),
			},
			model: &model.PipelineVersion{
				Name:         "p_v",
				Parameters:   "[{\"name\":\"param1\"}]",
				Description:  model.LargeText("test"),
				PipelineSpec: model.LargeText(v2SpecHelloWorld),
			},
		},
		{
			msg:      "ComplexPipeline",
			template: v2SpecHelloWorld,
			version: &model.PipelineVersion{
				Name: "complex",
			},
			model: &model.PipelineVersion{
				Name:         "complex",
				Parameters:   "[{\"name\":\"output\"},{\"name\":\"project\"},{\"name\":\"schema\",\"value\":\"gs://ml-pipeline-playground/tfma/taxi-cab-classification/schema.json\"},{\"name\":\"train\",\"value\":\"gs://ml-pipeline-playground/tfma/taxi-cab-classification/train.csv\"},{\"name\":\"evaluation\",\"value\":\"gs://ml-pipeline-playground/tfma/taxi-cab-classification/eval.csv\"},{\"name\":\"preprocess-mode\",\"value\":\"local\"},{\"name\":\"preprocess-module\",\"value\":\"gs://ml-pipeline-playground/tfma/taxi-cab-classification/preprocessing.py\"},{\"name\":\"target\",\"value\":\"tips\"},{\"name\":\"learning-rate\",\"value\":\"0.1\"},{\"name\":\"hidden-layer-size\",\"value\":\"1500\"},{\"name\":\"steps\",\"value\":\"3000\"},{\"name\":\"workers\",\"value\":\"0\"},{\"name\":\"pss\",\"value\":\"0\"},{\"name\":\"predict-mode\",\"value\":\"local\"},{\"name\":\"analyze-mode\",\"value\":\"local\"},{\"name\":\"analyze-slice-column\",\"value\":\"trip_start_hour\"}]",
				PipelineSpec: model.LargeText(v2SpecHelloWorld),
			},
		},
		{
			msg:       "InvalidTemplate",
			template:  "I am invalid yaml",
			errorCode: codes.InvalidArgument,
			errorIs:   template.ErrorInvalidPipelineSpec,
		},
		{
			msg:       "BadDB",
			template:  v2SpecHelloWorld,
			badDB:     true,
			errorCode: codes.Internal,
			errorMsg:  "database is closed",
		},
		{
			msg:      "V2PipelineSpec",
			template: v2SpecHelloWorld,
			version: &model.PipelineVersion{
				Name: "v2spec",
			},
			model: &model.PipelineVersion{
				Name: "v2spec",
				// TODO(v2): when parameter extraction is implemented, this won't be empty.
				Parameters:   "[{\"name\":\"param1\"}]",
				PipelineSpec: model.LargeText(v2SpecHelloWorld),
			},
		},
	}
	for _, test := range tt {
		t.Run(test.msg, func(t *testing.T) {
			store := NewFakeClientManagerOrFatalV2()
			defer store.Close()
			manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

			// Create a pipeline before versions.
			p0 := createPipelineV1("my_pipeline")
			pv0 := createPipelineVersion(
				"",
				"my_pipeline",
				"",
				"",
				v2SpecHelloWorld,
				"",
				"",
			)
			pipeline, err := manager.CreatePipeline(p0)
			require.Nil(t, err)
			pv0.PipelineId = pipeline.UUID
			_, err = manager.CreatePipelineVersion(pv0)
			require.Nil(t, err)

			// Override bad dependencies after create pipeline request succeeds.
			if test.badObjectStore {
				manager.objectStore = &FakeBadObjectStore{}
			}
			if test.badDB {
				store.DB().Close()
			}
			// Create a version under the above pipeline.
			var pv *model.PipelineVersion
			if test.model == nil {
				pv = createPipelineVersion(
					pipeline.UUID,
					"my_pipeline_version_name",
					"",
					"",
					test.template,
					"",
					"",
				)
			} else {
				pv = test.model
				pv.PipelineId = pipeline.UUID
			}
			version, err := manager.CreatePipelineVersion(pv)
			if test.errorCode != 0 {
				require.NotNil(t, err)
				assert.Equal(t, test.errorCode, err.(*util.UserError).ExternalStatusCode())
				if test.errorMsg != "" {
					assert.Contains(t, err.Error(), test.errorMsg)
				}
				if test.errorIs != nil {
					assert.ErrorIs(t, err, test.errorIs)
				}
				return
			}
			require.Nil(t, err)

			version.UUID = ""
			test.model.PipelineId = pipeline.UUID
			test.model.Status = model.PipelineVersionReady
			test.model.CreatedAtInSec = 3
			test.model.PipelineSpec = version.PipelineSpec
			assert.Equal(t, test.model, version)
		})
	}
}

// Tests CreatePipelineVersion, GetPipelineVersionTemplate and GetPipelineLatestTemplate
func TestCreatePipelineOrVersion_V2PipelineName(t *testing.T) {
	initEnvVars()
	tests := []struct {
		// inputs
		name      string
		namespace string
		template  string // template to upload
		// expected
		pipelineName string
	}{

		{name: "v2-spec1", namespace: "", template: v2SpecHelloWorld, pipelineName: "hello-world"},
		{name: "v2-spec2", namespace: "user", template: v2SpecHelloWorld, pipelineName: "hello-world"},
	}
	for _, test := range tests {
		testClone := test
		testClone.template = "" // template is too long for the message
		t.Run(fmt.Sprintf("%+v", testClone), func(t *testing.T) {
			store := NewFakeClientManagerOrFatalV2()
			defer store.Close()
			manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

			if test.template == "" {
				test.template = v2SpecHelloWorld
			}

			// Verify v2 pipeline name of CreatePipeline template.
			p := createPipeline(
				test.name,
				"",
				test.namespace,
			)
			createdPipeline, err := manager.CreatePipeline(p)
			require.Nil(t, err)

			// Verify v2 pipeline name of CreatePipelineVersion template.
			pv := createPipelineVersion(
				createdPipeline.UUID,
				"pipeline_version",
				"",
				"",
				test.template,
				"",
				"",
			)
			if pv.PipelineSpec == "" {
				pv.PipelineSpec = model.LargeText(v2SpecHelloWorld)
			}
			version, err := manager.CreatePipelineVersion(pv)
			require.Nil(t, err)
			bytes, err := manager.GetPipelineVersionTemplate(version.UUID)
			require.Nil(t, err)
			tmpl, err := template.New(bytes, template.TemplateOptions{CacheDisabled: true})
			require.Nil(t, err)
			assert.Equal(t, test.pipelineName, tmpl.V2PipelineName())

			bytes, err = manager.GetPipelineLatestTemplate(createdPipeline.UUID)
			require.Nil(t, err)
			tmpl, err = template.New(bytes, template.TemplateOptions{CacheDisabled: true})
			require.Nil(t, err)
			assert.Equal(t, test.pipelineName, tmpl.V2PipelineName())
		})
	}
}

func TestResourceManager_CreatePipelineAndPipelineVersion(t *testing.T) {
	tests := []struct {
		name         string
		p            *model.Pipeline
		pv           *model.PipelineVersion
		wantPipeline *model.Pipeline
		wantVersion  *model.PipelineVersion
		wantErr      bool
		errorMsg     string
	}{
		{
			"Valid - pipeline v2",
			&model.Pipeline{
				Name:        "pipeline v2",
				Description: model.LargeText("pipeline two"),
				Namespace:   "user1",
			},
			&model.PipelineVersion{
				Name:            "pipeline v2 version 1",
				Description:     model.LargeText("pipeline v2 version description"),
				CodeSourceUrl:   "gs://my-bucket/pipeline_v2.py",
				PipelineSpec:    model.LargeText(v2SpecHelloWorld),
				PipelineSpecURI: model.LargeText("pipeline_version_two.yaml"),
			},
			&model.Pipeline{
				UUID:           DefaultFakePipelineIdTwo,
				CreatedAtInSec: 1,
				Name:           "pipeline v2",
				DisplayName:    "pipeline v2",
				Description:    model.LargeText("pipeline two"),
				Namespace:      "user1",
				Status:         model.PipelineReady,
			},
			&model.PipelineVersion{
				UUID:            DefaultFakePipelineIdTwo,
				CreatedAtInSec:  2,
				Name:            "pipeline v2 version 1",
				DisplayName:     "pipeline v2 version 1",
				Description:     model.LargeText("pipeline v2 version description"),
				PipelineId:      DefaultFakePipelineIdTwo,
				Status:          model.PipelineVersionReady,
				CodeSourceUrl:   "gs://my-bucket/pipeline_v2.py",
				PipelineSpec:    model.LargeText(v2SpecHelloWorld),
				PipelineSpecURI: model.LargeText("pipeline_version_two.yaml"),
				Parameters:      "[]",
			},
			false,
			"",
		},
		{
			"Valid - pipeline v2 (with name and display name)",
			&model.Pipeline{
				Name:        "pipeline v2",
				DisplayName: "pipeline v2 display name",
				Description: model.LargeText("pipeline two"),
				Namespace:   "user1",
			},
			&model.PipelineVersion{
				Name:            "pipeline v2 version 1",
				DisplayName:     "pipeline v2 version 1 display name",
				Description:     model.LargeText("pipeline v2 version description"),
				CodeSourceUrl:   "gs://my-bucket/pipeline_v2.py",
				PipelineSpec:    model.LargeText(v2SpecHelloWorld),
				PipelineSpecURI: model.LargeText("pipeline_version_two.yaml"),
			},
			&model.Pipeline{
				UUID:           DefaultFakePipelineIdTwo,
				CreatedAtInSec: 1,
				Name:           "pipeline v2",
				DisplayName:    "pipeline v2 display name",
				Description:    model.LargeText("pipeline two"),
				Namespace:      "user1",
				Status:         model.PipelineReady,
			},
			&model.PipelineVersion{
				UUID:            DefaultFakePipelineIdTwo,
				CreatedAtInSec:  2,
				Name:            "pipeline v2 version 1",
				DisplayName:     "pipeline v2 version 1 display name",
				Description:     model.LargeText("pipeline v2 version description"),
				PipelineId:      DefaultFakePipelineIdTwo,
				Status:          model.PipelineVersionReady,
				CodeSourceUrl:   "gs://my-bucket/pipeline_v2.py",
				PipelineSpec:    model.LargeText(v2SpecHelloWorld),
				PipelineSpecURI: model.LargeText("pipeline_version_two.yaml"),
				Parameters:      "[]",
			},
			false,
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewFakeClientManagerOrFatalV2()
			defer store.Close()
			manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
			pipelineStore, ok := manager.pipelineStore.(*storage.PipelineStore)
			assert.True(t, ok)
			pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))

			gotPipeline, gotVersion, err := manager.CreatePipelineAndPipelineVersion(tt.p, tt.pv)
			if tt.wantErr {
				assert.NotNil(t, err)
				assert.Nil(t, gotPipeline)
				assert.Nil(t, gotVersion)
				assert.Contains(t, err.Error(), tt.errorMsg)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, tt.wantPipeline, gotPipeline)
				tt.wantVersion.PipelineSpec = gotVersion.PipelineSpec
				tt.wantVersion.Parameters = gotVersion.Parameters
				assert.Equal(t, tt.wantVersion, gotVersion)
			}
		})
	}
}

func TestCreatePipelineAndPipelineVersion_RejectsArgo(t *testing.T) {
	viper.Set(common.PodNamespace, "ns1")
	defer func() {
		viper.Set(common.PodNamespace, nil)
	}()

	store := NewFakeClientManagerOrFatalV2()
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	_, _, err := manager.CreatePipelineAndPipelineVersion(
		&model.Pipeline{Name: "v1-pipeline", Namespace: "blocked-ns"},
		&model.PipelineVersion{
			Name:         "v1-version",
			PipelineSpec: complexPipeline,
		},
	)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Argo Workflow pipelines are no longer supported")
	assert.Contains(t, err.Error(), "rewrite the pipeline with the KFP v2 SDK and upload compiled PipelineSpec IR YAML")
}

func TestCreatePipelineAndPipelineVersion_RejectsArgo_PodNamespaceFallback(t *testing.T) {
	viper.Set(common.PodNamespace, "other-ns")
	defer func() {
		viper.Set(common.PodNamespace, nil)
	}()

	store := NewFakeClientManagerOrFatalV2()
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	_, _, err := manager.CreatePipelineAndPipelineVersion(
		&model.Pipeline{Name: "v1-pipeline"},
		&model.PipelineVersion{
			Name:         "v1-version",
			PipelineSpec: complexPipeline,
		},
	)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Argo Workflow pipelines are no longer supported")
	assert.Contains(t, err.Error(), "rewrite the pipeline with the KFP v2 SDK and upload compiled PipelineSpec IR YAML")
}

func TestCreatePipelineVersion_RejectsArgo(t *testing.T) {
	viper.Set(common.PodNamespace, "ns1")
	defer func() {
		viper.Set(common.PodNamespace, nil)
	}()

	store := NewFakeClientManagerOrFatalV2()
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	p, err := manager.CreatePipeline(&model.Pipeline{Name: "test-pipeline", Namespace: "blocked-ns"})
	require.Nil(t, err)

	_, err = manager.CreatePipelineVersion(&model.PipelineVersion{
		Name:         "v1-version",
		PipelineId:   p.UUID,
		PipelineSpec: complexPipeline,
	})
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Argo Workflow pipelines are no longer supported")
	assert.Contains(t, err.Error(), "rewrite the pipeline with the KFP v2 SDK and upload compiled PipelineSpec IR YAML")
}

// Tests GetPipelineByNameAndNamespace
func TestGetPipelineByNameAndNamespace(t *testing.T) {
	tt := []struct {
		msg          string
		pipelineName string
		namespace    string
		badDB        bool
		errorCode    codes.Code
		errMsg       string
	}{
		{
			msg:          "OK",
			pipelineName: "p1",
			namespace:    "ns1",
			errorCode:    codes.OK,
		},
		{
			msg:          "NotFount",
			pipelineName: "doesNotExists",
			namespace:    "ns1",
			errorCode:    codes.NotFound,
		},
		{
			msg:          "SharedPipelineNotFound",
			pipelineName: "p1",
			namespace:    "wrongNamespace",
			errorCode:    codes.NotFound,
		},
		{
			msg:          "BadDB",
			pipelineName: "p1",
			namespace:    "ns1",
			badDB:        true,
			errorCode:    codes.Internal,
			errMsg:       "database is closed",
		},
	}
	for _, test := range tt {
		t.Run(test.msg, func(t *testing.T) {
			store, manager, p, _ := initWithPipeline(t)
			if test.badDB {
				store.Close()
			}

			result, err := manager.GetPipelineByNameAndNamespace(
				test.pipelineName,
				test.namespace,
			)

			// verify result
			if test.errorCode != 0 {
				require.NotNil(t, err)
				assert.Equal(t, test.errorCode, err.(*util.UserError).ExternalStatusCode())
				if test.errMsg != "" {
					assert.Contains(t, err.Error(), test.errMsg)
				}
				return
			}
			require.Nil(t, err)
			assert.Equal(t, result, p)
		})
	}
}

// Tests GetPipelineLatestTemplate (from PipelineSpec)
func TestGetDefaultPipelineVersion(t *testing.T) {
	store, manager, p, pv := initWithPipeline(t)
	defer store.Close()
	actualTemplate, err := manager.GetDefaultPipelineVersion(p.UUID)
	assert.Nil(t, err)
	assert.Equal(t, pv, actualTemplate)

	pipelineStore, ok := manager.pipelineStore.(*storage.PipelineStore)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	assert.True(t, ok)
	pv2 := createPipelineVersion(
		p.UUID,
		"new version",
		"new version desc",
		"url://pipelines/p1/versions/v2",
		v2SpecHelloWorld,
		"uri://pipelines/p1/versions/v2/spec.yaml",
		p.Namespace,
	)
	pv2expected, _ := manager.CreatePipelineVersion(pv2)
	pv2.UUID = pv2expected.UUID
	pv2.CreatedAtInSec = pv2expected.CreatedAtInSec
	pv2.Status = model.PipelineVersionReady
	actualTemplate2, err := manager.GetDefaultPipelineVersion(p.UUID)
	assert.Nil(t, err)
	assert.Equal(t, pv2, actualTemplate2)
}

// Tests GetPipelineLatestTemplate (from PipelineSpec)
func TestGetPipelineTemplate(t *testing.T) {
	store, manager, p, _ := initWithPipeline(t)
	defer store.Close()
	actualTemplate, err := manager.GetPipelineLatestTemplate(p.UUID)
	assert.Nil(t, err)
	assert.YAMLEq(t, v2SpecHelloWorld, string(actualTemplate))
}

// Tests GetPipelineLatestTemplate (from PipelineSpecURI)
func TestGetPipelineTemplate_FromPipelineURI(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	p, _ := manager.CreatePipeline(createPipelineV1("new_pipeline"))
	manager.objectStore.AddFile(context.TODO(), []byte(v2SpecHelloWorld), p.UUID)
	pv := &model.PipelineVersion{
		PipelineId:      p.UUID,
		Name:            "new_version",
		PipelineSpecURI: model.LargeText(p.UUID),
	}
	_, err := manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)

	tmpl, err := manager.GetPipelineLatestTemplate(p.UUID)
	assert.Nil(t, err)
	assert.Contains(t, string(tmpl), "pipelineInfo")
}

// Tests GetPipelineLatestTemplate (from PipelineVersionId)
func TestGetPipelineTemplate_FromPipelineVersionId(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	p, _ := manager.CreatePipeline(createPipelineV1("new_pipeline"))
	pv := &model.PipelineVersion{
		UUID:            "1000",
		PipelineId:      p.UUID,
		Name:            "new_version",
		PipelineSpecURI: model.LargeText(manager.objectStore.GetPipelineKey(p.UUID)),
	}

	pipelineStore, ok := manager.pipelineStore.(*storage.PipelineStore)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	assert.True(t, ok)

	manager.objectStore.AddFile(context.TODO(), []byte(v2SpecHelloWorld), manager.objectStore.GetPipelineKey(p.UUID))
	pv2, err := manager.CreatePipelineVersion(pv)
	require.Nil(t, err, "CreatePipelineVersion failed: %v", err)
	assert.NotEqual(t, p.UUID, pv2.UUID)

	tmpl, err := manager.GetPipelineLatestTemplate(p.UUID)
	assert.Nil(t, err)
	assert.Contains(t, string(tmpl), "pipelineInfo")
}

// Tests GetPipelineLatestTemplate (from PipelineId)
func TestGetPipelineTemplate_FromPipelineId(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	p, _ := manager.CreatePipeline(createPipelineV1("new_pipeline"))
	pv := &model.PipelineVersion{
		PipelineId:      p.UUID,
		Name:            "new_version",
		PipelineSpecURI: model.LargeText(manager.objectStore.GetPipelineKey(p.UUID)),
	}

	manager.objectStore.AddFile(context.TODO(), []byte(v2SpecHelloWorld), manager.objectStore.GetPipelineKey(p.UUID))

	pipelineStore, ok := manager.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	pv2, err := manager.CreatePipelineVersion(pv)
	require.Nil(t, err, "CreatePipelineVersion failed: %v", err)
	assert.NotEqual(t, p.UUID, pv2.UUID)

	tmpl, err := manager.GetPipelineLatestTemplate(p.UUID)
	assert.Nil(t, err)
	assert.Contains(t, string(tmpl), "pipelineInfo")
}

// Tests GetPipelineLatestTemplate (NotFound)
func TestGetPipelineTemplate_PipelineMetadataNotFound(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	template := []byte("workflow: foo")
	store.objectStore.AddFile(context.TODO(), template, store.objectStore.GetPipelineKey(fmt.Sprint(1)))
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	_, err := manager.GetPipelineLatestTemplate("1")
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Pipeline 1 not found")
}

// Tests GetPipelineLatestTemplate (pipelineSpec NotFound)
func TestGetPipelineTemplate_PipelineFileNotFound(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	pipeline, _ := store.PipelineStore().CreatePipeline(createPipelineV1("pipeline1"))
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	_, err := manager.GetPipelineLatestTemplate(pipeline.UUID)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "not found")
}

// Tests ListPipelines
func TestListPipelines(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// Create a pipeline.
	p1 := createPipelineV1(
		"pipeline1",
	)
	pnew1, err := manager.CreatePipeline(p1)
	assert.Nil(t, err)

	pv := createPipelineVersion(
		pnew1.UUID,
		"pipeline",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	_, err = manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	p2 := createPipelineV1(
		"pipeline2",
	)
	pnew2, err := manager.CreatePipeline(p2)
	assert.Nil(t, err)

	opts, err := list.NewOptions(&model.Pipeline{}, 10, "", nil)
	assert.Nil(t, err)

	_, nTotal, _, err := manager.ListPipelines(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: ""}},
		opts,
		nil,
	)
	assert.Nil(t, err)
	assert.Equal(t, 2, nTotal)

	// Delete the above pipeline.
	err = manager.DeletePipeline(pnew2.UUID, false)
	assert.Nil(t, err)

	_, nTotal, _, err = manager.ListPipelines(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: ""}},
		opts,
		nil,
	)
	assert.Nil(t, err)
	assert.Equal(t, 1, nTotal)
}

// Tests ListPipelineVersions
func TestListPipelineVersions(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// Create a pipeline.
	p1 := createPipelineV1(
		"pipeline1",
	)
	pnew1, err := manager.CreatePipeline(p1)
	assert.Nil(t, err)

	pv := createPipelineVersion(
		pnew1.UUID,
		"pipeline",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)
	pv2 := createPipelineVersion(
		pnew1.UUID,
		"pipelinev2",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	_, err = manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil))
	_, err = manager.CreatePipelineVersion(pv2)
	assert.Nil(t, err)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	p2 := createPipelineV1(
		"pipeline2",
	)
	pnew2, err := manager.CreatePipeline(p2)
	assert.Nil(t, err)

	opts, err := list.NewOptions(&model.PipelineVersion{}, 10, "", nil)
	assert.Nil(t, err)

	_, nTotal, _, err := manager.ListPipelineVersions(
		pnew1.UUID,
		opts,
		nil,
	)
	assert.Nil(t, err)
	assert.Equal(t, 2, nTotal)

	// Delete the above pipeline.
	err = manager.DeletePipeline(pnew2.UUID, false)
	assert.Nil(t, err)

	_, nTotal, _, err = manager.ListPipelineVersions(
		pnew1.UUID,
		opts,
		nil,
	)
	assert.Nil(t, err)
	assert.Equal(t, 2, nTotal)

	// Delete a pipeline version
	err = manager.DeletePipelineVersion(FakeUUIDOne)
	assert.Nil(t, err)

	_, nTotal, _, err = manager.ListPipelineVersions(
		pnew1.UUID,
		opts,
		nil,
	)
	assert.Nil(t, err)
	assert.Equal(t, 1, nTotal)
}

// Tests UpdatePipelineStatus
func TestUpdatePipelineStatus(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)

	// Create a pipeline.
	p1 := createPipelineV1(
		"pipeline1",
	)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil))
	pnew1, err := manager.CreatePipeline(p1)
	assert.Nil(t, err)
	p2 := createPipelineV1(
		"pipeline2",
	)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil))
	pnew2, err := manager.CreatePipeline(p2)
	assert.Nil(t, err)

	pv := createPipelineVersion(
		pnew1.UUID,
		"pipeline",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)
	pv2 := createPipelineVersion(
		pnew2.UUID,
		"pipelinev2",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil))
	_, err = manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil))
	_, err = manager.CreatePipelineVersion(pv2)
	assert.Nil(t, err)

	p1retrieved, err := manager.GetPipeline(DefaultFakePipelineId)
	assert.Nil(t, err)
	assert.Equal(t, model.PipelineReady, p1retrieved.Status)

	err = manager.UpdatePipelineStatus(DefaultFakePipelineId, model.PipelineCreating)
	assert.Nil(t, err)
	_, err = manager.GetPipeline(DefaultFakePipelineId)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())

	err = manager.UpdatePipelineStatus(DefaultFakePipelineId, model.PipelineDeleting)
	assert.Nil(t, err)
	_, err = manager.GetPipeline(DefaultFakePipelineId)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())

	err = manager.UpdatePipelineStatus(DefaultFakePipelineId, model.PipelineReady)
	assert.Nil(t, err)
	p1retrieved, err = manager.GetPipeline(DefaultFakePipelineId)
	assert.Nil(t, err)
	assert.Equal(t, model.PipelineReady, p1retrieved.Status)
}

// Tests that the go-swagger UpdatePipeline request body correctly serializes
// empty tags as {"tags":{}} (not omitted), so the server can distinguish
// "clear all tags" from "don't change tags".
func TestUpdatePipelineBody_EmptyTagsSerialization(t *testing.T) {
	type UpdateBody struct {
		Tags map[string]string `json:"tags"`
	}

	// Empty map must serialize to {"tags":{}}
	body := UpdateBody{Tags: map[string]string{}}
	data, err := json.Marshal(body)
	assert.Nil(t, err)
	assert.Contains(t, string(data), `"tags":{}`, "Empty tags map must be present in serialized JSON")

	// Nil map must serialize to {"tags":null}
	bodyNil := UpdateBody{Tags: nil}
	dataNil, err := json.Marshal(bodyNil)
	assert.Nil(t, err)
	assert.Contains(t, string(dataNil), `"tags":null`, "Nil tags must serialize as null")

	// Verify server-side: unmarshal null back to nil
	var decoded UpdateBody
	err = json.Unmarshal(dataNil, &decoded)
	assert.Nil(t, err)
	assert.Nil(t, decoded.Tags, "Null tags should unmarshal to nil")

	// Verify server-side: unmarshal {} back to empty (non-nil) map
	var decodedEmpty UpdateBody
	err = json.Unmarshal(data, &decodedEmpty)
	assert.Nil(t, err)
	assert.NotNil(t, decodedEmpty.Tags, "Empty tags object should unmarshal to non-nil map")
	assert.Empty(t, decodedEmpty.Tags, "Empty tags object should unmarshal to empty map")
}

// Tests UpdatePipeline clears tags when an empty map is passed.
func TestUpdatePipeline_ClearTags(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)

	// Create a pipeline with tags.
	p := &model.Pipeline{
		Name:   "pipeline-with-tags",
		Status: model.PipelineReady,
		Tags:   map[string]string{"team": "ml-ops", "env": "prod"},
	}
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil))
	createdPipeline, err := manager.CreatePipeline(p)
	assert.Nil(t, err)

	// Verify tags are set.
	retrieved, err := manager.GetPipeline(createdPipeline.UUID)
	assert.Nil(t, err)
	assert.Equal(t, map[string]string{"team": "ml-ops", "env": "prod"}, retrieved.Tags)

	// Clear tags by passing an empty map (not nil).
	updated, err := manager.UpdatePipeline(createdPipeline.UUID, "", map[string]string{})
	assert.Nil(t, err)
	assert.Empty(t, updated.Tags, "Tags should be empty after clearing with empty map")

	// Verify via GetPipeline.
	retrieved, err = manager.GetPipeline(createdPipeline.UUID)
	assert.Nil(t, err)
	assert.Empty(t, retrieved.Tags, "Tags should be empty after clearing with empty map")
}

// Tests UpdatePipeline does not modify tags when nil is passed.
func TestUpdatePipeline_NilTagsNoChange(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)

	// Create a pipeline with tags.
	p := &model.Pipeline{
		Name:   "pipeline-with-tags",
		Status: model.PipelineReady,
		Tags:   map[string]string{"team": "ml-ops"},
	}
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil))
	createdPipeline, err := manager.CreatePipeline(p)
	assert.Nil(t, err)

	// Update with nil tags should not change existing tags.
	updated, err := manager.UpdatePipeline(createdPipeline.UUID, "new-name", nil)
	assert.Nil(t, err)
	assert.Equal(t, map[string]string{"team": "ml-ops"}, updated.Tags, "Tags should remain unchanged when nil is passed")
	assert.Equal(t, "new-name", updated.DisplayName)
}

// Tests UpdatePipelineVersionStatus
func TestUpdatePipelineVersionStatus(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)

	// Create a pipeline.
	p1 := createPipelineV1(
		"pipeline1",
	)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil))
	pnew1, err := manager.CreatePipeline(p1)
	assert.Nil(t, err)
	p2 := createPipelineV1(
		"pipeline2",
	)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil))
	pnew2, err := manager.CreatePipeline(p2)
	assert.Nil(t, err)

	pv := createPipelineVersion(
		pnew1.UUID,
		"pipeline",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)
	pv2 := createPipelineVersion(
		pnew2.UUID,
		"pipelinev2",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil))
	_, err = manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil))
	_, err = manager.CreatePipelineVersion(pv2)
	assert.Nil(t, err)

	p1retrieved, err := manager.GetPipelineVersion(DefaultFakePipelineIdTwo)
	assert.Nil(t, err)
	assert.Equal(t, model.PipelineVersionReady, p1retrieved.Status)

	err = manager.UpdatePipelineVersionStatus(DefaultFakePipelineIdTwo, model.PipelineVersionCreating)
	assert.Nil(t, err)
	_, err = manager.GetPipelineVersion(DefaultFakePipelineIdTwo)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())

	err = manager.UpdatePipelineVersionStatus(DefaultFakePipelineIdTwo, model.PipelineVersionDeleting)
	assert.Nil(t, err)
	_, err = manager.GetPipelineVersion(DefaultFakePipelineIdTwo)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())

	err = manager.UpdatePipelineVersionStatus(DefaultFakePipelineIdTwo, model.PipelineVersionReady)
	assert.Nil(t, err)
	p1retrieved, err = manager.GetPipelineVersion(DefaultFakePipelineIdTwo)
	assert.Nil(t, err)
	assert.Equal(t, model.PipelineVersionReady, p1retrieved.Status)
}

func TestDeletePipelineVersion(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// Create a pipeline.
	p := createPipelineV1(
		"pipeline",
	)
	pnew, err := manager.CreatePipeline(p)
	assert.Nil(t, err)
	// Create a version under the above pipeline.
	pv := createPipelineVersion(
		pnew.UUID,
		"pipeline",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)
	_, err = manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)

	// Create a version under the above pipeline.
	pv2 := createPipelineVersion(
		pnew.UUID,
		"pipeline_version",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	pnew2, err := manager.CreatePipelineVersion(pv2)
	assert.Nil(t, err)

	// Delete the above pipeline_version.
	err = manager.DeletePipelineVersion(pnew2.UUID)
	assert.Nil(t, err)

	// Verify the version doesn't exist.
	_, err = manager.GetPipelineVersion(FakeUUIDOne)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())

	// Verify the first version exists.
	_, err = manager.GetPipelineVersion(DefaultFakeUUID)
	assert.Nil(t, err)

	// Verify the latest version
	pvLatestTeplate, err := manager.GetPipelineLatestTemplate(DefaultFakeUUID)
	assert.Nil(t, err)
	assert.YAMLEq(t, v2SpecHelloWorld, string(pvLatestTeplate))
}

// Tests DeletePipelineVersion (NotFound)
func TestDeletePipelineVersion_FileError(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// Create a pipeline.
	p := createPipelineV1(
		"pipeline",
	)
	pnew, err := manager.CreatePipeline(p)
	assert.Nil(t, err)
	// Create a version under the above pipeline.
	pv := createPipelineVersion(
		pnew.UUID,
		"pipeline",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	manager.CreatePipelineVersion(pv)

	// Switch to a bad object store
	manager.objectStore = &FakeBadObjectStore{}

	// Delete the above pipeline_version.
	err = manager.DeletePipelineVersion(FakeUUIDOne)
	assert.Nil(t, err)

	// Verify the version in deleting status.
	version, err := manager.pipelineStore.GetPipelineVersionWithStatus(FakeUUIDOne, model.PipelineVersionDeleting)
	assert.NotNil(t, err)
	assert.Nil(t, version)
}

// Tests DeletePipeline
func TestDeletePipeline(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// Create a pipeline.
	p1 := createPipelineV1(
		"pipeline1",
	)
	pnew1, err := manager.CreatePipeline(p1)
	assert.Nil(t, err)

	pv := createPipelineVersion(
		pnew1.UUID,
		"pipeline",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	_, err = manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	p2 := createPipelineV1(
		"pipeline2",
	)
	pnew2, err := manager.CreatePipeline(p2)
	assert.Nil(t, err)

	// Delete the above pipeline.
	err = manager.DeletePipeline(pnew2.UUID, false)
	assert.Nil(t, err)

	// Verify the pipeline doesn't exist.
	_, err = manager.GetPipeline(FakeUUIDOne)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())

	// Verify the first pipeline exists.
	_, err = manager.GetPipeline(DefaultFakeUUID)
	assert.Nil(t, err)

	// Must fail due to active pipeline versions
	err = manager.DeletePipeline(pnew1.UUID, false)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), fmt.Sprintf("as it has existing pipeline versions (e.g. %v)", FakeUUIDOne))
}

func TestDeletePipeline_CascadeDeletesVersions(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	p := createPipelineV1("pipeline")
	pnew, err := manager.CreatePipeline(p)
	require.Nil(t, err)

	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	require.True(t, ok)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	pv1 := createPipelineVersion(pnew.UUID, "version1", "", "", v2SpecHelloWorld, "", "")
	_, err = manager.CreatePipelineVersion(pv1)
	require.Nil(t, err)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil))
	pv2 := createPipelineVersion(pnew.UUID, "version2", "", "", v2SpecHelloWorld, "", "")
	_, err = manager.CreatePipelineVersion(pv2)
	require.Nil(t, err)

	err = manager.DeletePipeline(pnew.UUID, true)
	require.Nil(t, err)

	_, err = manager.GetPipeline(pnew.UUID)
	require.NotNil(t, err)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())

	_, err = manager.GetPipelineVersion(FakeUUIDOne)
	require.NotNil(t, err)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())

	_, err = manager.GetPipelineVersion(DefaultFakePipelineIdThree)
	require.NotNil(t, err)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
}

func TestCreateRun_ThroughWorkflowSpecV2(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRunV2(t)
	expectedExperimentUUID := runDetail.ExperimentId

	expectedRunDetail := &model.Run{
		UUID:           "123e4567-e89b-12d3-a456-426655440000",
		ExperimentId:   expectedExperimentUUID,
		DisplayName:    "run1",
		K8SName:        "hello-world-0",
		ServiceAccount: "pipeline-runner",
		Namespace:      runDetail.Namespace,
		StorageState:   model.StorageStateAvailable,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig: model.RuntimeConfig{
				Parameters: "{\"text\":\"world\"}",
			},
		},
		RunDetails: model.RunDetails{
			CreatedAtInSec:   2,
			ScheduledAtInSec: 2,
			Conditions:       "Pending",
			State:            model.RuntimeStatePending,
			StateHistory: []*model.RuntimeStatus{
				{
					UpdateTimeInSec: 3,
					State:           model.RuntimeStatePending,
				},
			},
		},
	}
	expectedRunDetail.PipelineSpecManifest = runDetail.PipelineSpecManifest
	expectedRunDetail.PipelineRuntimeManifest = runDetail.PipelineRuntimeManifest
	assert.Equal(t, expectedRunDetail.ToV2(), runDetail.ToV2(), "The CreateRun return has unexpected value")
	assert.Equal(t, 1, store.ExecClientFake.GetWorkflowCount(), "Workflow CRD is not created")
	runDetail, err := manager.GetRun(runDetail.UUID)
	assert.Nil(t, err)
	assert.Equal(t, expectedRunDetail.ToV2(), runDetail.ToV2(), "CreateRun stored invalid data in database")
}

func TestCreateRun_EmptyPipelineSpec(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	apiRun := &model.Run{
		DisplayName:  "run1",
		ExperimentId: experimentID,
		PipelineSpec: model.PipelineSpec{
			RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
	_, err := manager.CreateRun(context.Background(), apiRun)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Failed to fetch a template with an empty pipeline spec manifest")
}

func TestCreateRun_InvalidWorkflowSpec(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	apiRun := &model.Run{
		DisplayName:  "run1",
		ExperimentId: experimentID,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText("I am invalid"),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
	_, err := manager.CreateRun(context.Background(), apiRun)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "unknown template format")
}

func TestCreateRun_NullWorkflowSpec(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	apiRun := &model.Run{
		DisplayName:  "run1",
		ExperimentId: experimentID,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: "null", // this situation occurs for real when the manifest file disappears from object store in some way due to retention policy or manual deletion.
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
	_, err := manager.CreateRun(context.Background(), apiRun)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "unknown template format")
}

func TestCreateRun_OverrideParametersError(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	apiRun := &model.Run{
		DisplayName:  "run1",
		ExperimentId: experimentID,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"param2":"world"}`},
		},
	}
	_, err := manager.CreateRun(context.Background(), apiRun)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "parameter(s) provided are not required by pipeline")
}

func TestCreateRun_CreateWorkflowError(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	manager.execClient = client.NewFakeExecClientWithBadWorkflow()
	apiRun := &model.Run{
		DisplayName:  "run1",
		ExperimentId: experimentID,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
	_, err := manager.CreateRun(context.Background(), apiRun)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Failed to create a workflow")
}

func TestCreateRun_StoreRunMetadataError(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	store.DB().Close()
	apiRun := &model.Run{
		DisplayName:  "run1",
		ExperimentId: experimentID,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
	_, err := manager.CreateRun(context.Background(), apiRun)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "database is closed")
}

func TestCreateRun_WithMLflowPlugin(t *testing.T) {
	// Set up a fake MLflow server that handles experiment lookup and run creation.
	// Tags are passed inline in the CreateRun body (atomic tagging).
	var (
		experimentGetCalled bool
		runCreateCalled     bool
		createRunBody       string
	)
	mlflowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/experiments/get-by-name":
			experimentGetCalled = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"experiment":{"experiment_id":"mlflow-exp-1","name":"Default"}}`))
		case "/api/2.0/mlflow/runs/create":
			runCreateCalled = true
			defer r.Body.Close()
			body, _ := io.ReadAll(r.Body)
			createRunBody = string(body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"mlflow-parent-run-1"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mlflowServer.Close()

	setupTestSAToken(t, "test-sa-token")
	setupMLflowViperConfig(t, mlflowServer.URL)

	store, manager, exp := initWithExperiment(t)
	defer store.Close()

	// Build a run with plugins_input that triggers MLflow integration.
	pluginsInput := `{"mlflow":{"experiment_name":"Default"}}`
	pluginsInputLT := model.LargeText(pluginsInput)
	apiRun := &model.Run{
		DisplayName: "mlflow-test-run",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: exp.UUID,
		RunDetails: model.RunDetails{
			PluginsInputString: &pluginsInputLT,
		},
	}

	runDetail, err := manager.CreateRun(context.Background(), apiRun)
	require.NoError(t, err)
	require.NotNil(t, runDetail)

	// Verify MLflow API calls were made.
	assert.True(t, experimentGetCalled, "MLflow experiment lookup should have been called")
	assert.True(t, runCreateCalled, "MLflow run creation should have been called")
	assert.Contains(t, createRunBody, "kfp.pipeline_run_id", "CreateRun body should contain KFP tags")

	// Verify plugins_output is persisted on the run.
	storedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	require.NotNil(t, storedRun.PluginsOutputString, "PluginsOutputString should be set")
	assert.Contains(t, string(*storedRun.PluginsOutputString), "mlflow-parent-run-1")
	assert.Contains(t, string(*storedRun.PluginsOutputString), "mlflow-exp-1")

	// Parse and verify the plugin output structure.
	outputs, err := apiserverPlugins.DeserializePluginsOutput(storedRun.PluginsOutputString)
	require.NoError(t, err)
	output := outputs["mlflow"]
	require.NotNil(t, output)
	assert.Equal(t, apiv2.PluginState_PLUGIN_SUCCEEDED, output.State)
	assert.Equal(t, "mlflow-exp-1", output.Entries["experiment_id"].Value.GetStringValue())
	assert.Equal(t, "mlflow-parent-run-1", output.Entries[apiserverPlugins.EntryRootRunID].Value.GetStringValue())
	assert.Contains(t, output.Entries[apiserverPlugins.EntryRunURL].Value.GetStringValue(), "mlflow-parent-run-1")

}

// TestCreateRun_NoMLflowConfig verifies that run creation succeeds without
// error when no MLflow plugin config is set at either the global or namespace
// level.  The unconditional MLflow dispatcher must short-circuit cleanly.
func TestCreateRun_NoMLflowConfig(t *testing.T) {
	// Ensure no global MLflow config.
	origConfig := viper.Get("plugins.mlflow")
	viper.Set("plugins.mlflow", nil)
	t.Cleanup(func() {
		viper.Set("plugins.mlflow", origConfig)
	})

	store, manager, exp := initWithExperiment(t)
	defer store.Close()

	apiRun := &model.Run{
		DisplayName: "no-mlflow-run",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: exp.UUID,
	}

	runDetail, err := manager.CreateRun(context.Background(), apiRun)
	require.NoError(t, err)
	require.NotNil(t, runDetail)

	// Verify plugins_output is not set (no plugin ran).
	storedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.True(t,
		storedRun.PluginsOutputString == nil || *storedRun.PluginsOutputString == "",
		"PluginsOutputString should be empty when MLflow is not configured",
	)
}

func TestDeleteRun(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRun(t)
	defer store.Close()
	manager.storedWorkflowIdentities.loadOrStore(runDetail.UUID, storedWorkflowIdentity{
		name: runDetail.K8SName,
		uid:  types.UID(runDetail.UUID),
	})
	err := manager.DeleteRun(context.Background(), runDetail.UUID)
	assert.Nil(t, err)

	_, err = manager.GetRun(runDetail.UUID)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "not found")
	_, found := manager.storedWorkflowIdentities.load(runDetail.UUID)
	assert.False(t, found)
}

func TestStoredWorkflowIdentityCacheIsBounded(t *testing.T) {
	cache := storedWorkflowIdentityCache{}
	for index := 0; index < storedWorkflowIdentityCacheCapacity; index++ {
		runID := fmt.Sprintf("run-%d", index)
		cache.loadOrStore(runID, storedWorkflowIdentity{name: runID, uid: types.UID(runID)})
	}

	_, found := cache.load("run-0")
	require.True(t, found)
	cache.loadOrStore("overflow", storedWorkflowIdentity{name: "overflow", uid: "overflow"})

	cache.mu.Lock()
	assert.Len(t, cache.entries, storedWorkflowIdentityCacheCapacity)
	cache.mu.Unlock()
	_, found = cache.load("run-0")
	assert.True(t, found, "recently used identity should remain cached")
	_, found = cache.load("run-1")
	assert.False(t, found, "least recently used identity should be evicted")
}

func TestStoredWorkflowIdentityCacheRejectsOlderRetryGenerationReplacement(t *testing.T) {
	cache := storedWorkflowIdentityCache{}
	current := storedWorkflowIdentity{name: "workflow", uid: "new-uid", retryGeneration: 2}
	stale := storedWorkflowIdentity{name: "workflow", uid: "old-uid", retryGeneration: 1}

	cache.loadOrStore("run", current)
	actual := cache.loadOrStore("run", stale)

	assert.Equal(t, current, actual)
	cached, found := cache.load("run")
	require.True(t, found)
	assert.Equal(t, current, cached)
}

func TestStoredWorkflowIdentityCacheRefreshesSameGenerationManifest(t *testing.T) {
	cache := storedWorkflowIdentityCache{}
	stale := storedWorkflowIdentity{
		name:            "workflow",
		uid:             "old-uid",
		retryGeneration: 1,
		manifestDigest:  sha256.Sum256([]byte("old-manifest")),
	}
	current := storedWorkflowIdentity{
		name:            "workflow",
		uid:             "new-uid",
		retryGeneration: 1,
		manifestDigest:  sha256.Sum256([]byte("new-manifest")),
	}

	cache.loadOrStore("run", stale)
	actual := cache.loadOrStore("run", current)

	assert.Equal(t, current, actual)
	cached, found := cache.load("run")
	require.True(t, found)
	assert.Equal(t, current, cached)
}

func TestStoredWorkflowIdentityCacheRefreshesAfterPersistedAdoption(t *testing.T) {
	cache := storedWorkflowIdentityCache{}
	oldIdentity := storedWorkflowIdentity{
		name:            "workflow",
		uid:             "old-uid",
		retryGeneration: 1,
		manifestDigest:  sha256.Sum256([]byte("old-manifest")),
	}
	adoptedIdentity := storedWorkflowIdentity{
		name:            "workflow",
		uid:             "new-uid",
		retryGeneration: 1,
		manifestDigest:  sha256.Sum256([]byte("adopted-manifest")),
	}

	cache.loadOrStore("run", oldIdentity)
	cache.replaceAfterPersist("run", oldIdentity.manifestDigest, adoptedIdentity)

	actual, found := cache.load("run")
	require.True(t, found)
	assert.Equal(t, adoptedIdentity, actual)
}

func TestStoredWorkflowIdentityCacheReplaceRejectsOlderRetryGeneration(t *testing.T) {
	cache := storedWorkflowIdentityCache{}
	current := storedWorkflowIdentity{
		name:            "workflow",
		uid:             "new-uid",
		retryGeneration: 2,
		manifestDigest:  sha256.Sum256([]byte("current-manifest")),
	}
	stale := storedWorkflowIdentity{
		name:            "workflow",
		uid:             "old-uid",
		retryGeneration: 1,
		manifestDigest:  sha256.Sum256([]byte("stale-manifest")),
	}

	cache.replaceAfterPersist("run", sha256.Sum256([]byte("initial-manifest")), current)
	cache.replaceAfterPersist("run", sha256.Sum256([]byte("initial-manifest")), stale)

	cached, found := cache.load("run")
	require.True(t, found)
	assert.Equal(t, current, cached)
}

func TestStoredWorkflowIdentityCacheDelayedRefreshDoesNotReplaceNewerManifest(t *testing.T) {
	cache := storedWorkflowIdentityCache{}
	initial := storedWorkflowIdentity{retryGeneration: 1, manifestDigest: sha256.Sum256([]byte("manifest-0"))}
	first := storedWorkflowIdentity{retryGeneration: 1, manifestDigest: sha256.Sum256([]byte("manifest-1"))}
	second := storedWorkflowIdentity{retryGeneration: 1, manifestDigest: sha256.Sum256([]byte("manifest-2"))}

	cache.loadOrStore("run", initial)
	cache.replaceAfterPersist("run", initial.manifestDigest, first)
	cache.replaceAfterPersist("run", first.manifestDigest, second)
	cache.replaceAfterPersist("run", initial.manifestDigest, first)

	cached, found := cache.load("run")
	require.True(t, found)
	assert.Equal(t, second, cached)
}

func TestDeleteRun_RunNotExist(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	err := manager.DeleteRun(context.Background(), "1")
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "not found")
}

func TestDeleteRun_CrdFailure(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRun(t)
	defer store.Close()

	manager.execClient = client.NewFakeExecClientWithBadWorkflow()
	err := manager.DeleteRun(context.Background(), runDetail.UUID)
	// assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	// assert.Contains(t, err.Error(), "some error")
	// TODO(IronPan) This should return error if swf CRD doesn't cascade delete runs.
	assert.Nil(t, err)
}

func TestDeleteRun_DbFailure(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRun(t)
	defer store.Close()

	store.DB().Close()
	err := manager.DeleteRun(context.Background(), runDetail.UUID)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "database is closed")
}

func TestDeleteExperiment(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	err := manager.DeleteExperiment(experiment.UUID)
	assert.Nil(t, err)

	_, err = manager.GetExperiment(experiment.UUID)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "not found")
}

func TestDeleteExperiment_ClearsDefaultExperiment(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	// Set default experiment ID. This is not normally done manually
	err := manager.SetDefaultExperimentId(experiment.UUID)
	assert.Nil(t, err)
	// Verify that default experiment ID is set
	defaultExperimentId, err := manager.GetDefaultExperimentId()
	assert.Nil(t, err)
	assert.Equal(t, experiment.UUID, defaultExperimentId)

	err = manager.DeleteExperiment(experiment.UUID)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Experiment id cannot be equal to the default id")
}

func TestDeleteExperiment_ExperimentNotExist(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	err := manager.DeleteExperiment("1")
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "not found")
}

func TestDeleteExperiment_CrdFailure(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()

	manager.execClient = client.NewFakeExecClientWithBadWorkflow()
	err := manager.DeleteExperiment(experiment.UUID)
	assert.Nil(t, err)
}

func TestDeleteExperiment_DbFailure(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()

	store.DB().Close()
	err := manager.DeleteExperiment(experiment.UUID)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "database is closed")
}

func TestTerminateRun(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRun(t)
	defer store.Close()

	err := manager.TerminateRun(context.Background(), runDetail.UUID)
	assert.Nil(t, err)

	actualRunDetail, err := manager.GetRun(runDetail.UUID)
	assert.Nil(t, err)
	assert.Equal(t, "Terminating", actualRunDetail.Conditions)

	workflowNamespace := runDetail.Namespace
	if manager.IsEmptyNamespace(workflowNamespace) {
		workflowNamespace = common.GetPodNamespace()
	}
	isTerminated, err := store.ExecClientFake.IsTerminatedInNamespace(workflowNamespace, runDetail.K8SName)
	assert.Nil(t, err)
	assert.True(t, isTerminated)
}

func TestTerminateRun_RunNotExist(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	err := manager.TerminateRun(context.Background(), "1")
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "not found")
}

func TestTerminateRun_DbFailure(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRun(t)
	defer store.Close()

	store.DB().Close()
	err := manager.TerminateRun(context.Background(), runDetail.UUID)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "database is closed")
}

func TestRetryRun(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	actualRunDetail, err := manager.GetRun(runDetail.UUID)
	assert.Nil(t, err)
	assert.Contains(t, string(actualRunDetail.WorkflowRuntimeManifest), "Failed")

	err = manager.RetryRun(context.Background(), runDetail.UUID)
	assert.Nil(t, err)

	actualRunDetail, err = manager.GetRun(runDetail.UUID)
	assert.Nil(t, err)
	assert.Contains(t, string(actualRunDetail.WorkflowRuntimeManifest), "Running")
	assert.Equal(t, actualRunDetail.RunDetails.State, model.RuntimeStateRunning)
}

func TestRetryRun_V2CompilerPodSpecPatch(t *testing.T) {
	store, manager, run := initWithOneTimeRunV2(t)
	defer store.Close()
	executionSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.PipelineRuntimeManifest))
	require.NoError(t, err)
	require.NoError(t, executionSpec.Decompress())
	workflow := executionSpec.(*util.Workflow)
	require.Contains(t, workflow.ToStringForStore(), `{{inputs.parameters.pod-spec-patch}}`)
	workflow.Status.Phase = v1alpha1.WorkflowFailed
	run.WorkflowRuntimeManifest = model.LargeText(workflow.ToStringForStore())
	run.State = model.RuntimeStateFailed
	run.Conditions = string(model.RuntimeStateFailed.ToExecutionPhase())
	require.NoError(t, manager.runStore.UpdateRun(run))

	require.NoError(t, manager.RetryRun(context.Background(), run.UUID))
}

func TestRetryRun_ServiceAccountSAR_Unauthorized_NoWorkflowMutation(t *testing.T) {
	viper.Set(common.AllowedServiceAccountsFlag, "nested-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	run, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName:  "run1",
		PipelineSpec: pipelineSpecWithTemplateServiceAccount(t, "nested-sa"),
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)

	failedWorkflow, err := util.NewWorkflowFromBytesJSON([]byte(run.PipelineRuntimeManifest))
	require.NoError(t, err)
	failedWorkflow.SetLabels(util.LabelKeyWorkflowRunId, run.UUID)
	failedWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	failedWorkflow.Status.Nodes = map[string]v1alpha1.NodeStatus{"node1": {Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed}}
	syncWorkflowReportWithFakeCluster(t, store, failedWorkflow)
	_, err = manager.ReportWorkflowResource(context.Background(), failedWorkflow)
	require.NoError(t, err)

	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	manager.subjectAccessReviewClient = client.NewFakeSubjectAccessReviewClientUnauthorized()
	err = manager.RetryRun(multiUserContext(), run.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
	liveWorkflow, getErr := store.ExecClientFake.Execution("ns1").Get(context.Background(), run.K8SName, v1.GetOptions{})
	require.NoError(t, getErr)
	assert.Equal(t, string(v1alpha1.WorkflowFailed), string(liveWorkflow.ExecutionStatus().Condition()))
}

func TestRetryRun_PersistedIRCompiledManifest(t *testing.T) {
	for _, removeMarker := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove-pod-metadata=%t", removeMarker), func(t *testing.T) {
			store, manager, run := initWithOneTimeRun(t)
			defer store.Close()
			// Use the compiler output, rather than a hand-authored workflow fixture.
			workflow, err := util.NewWorkflowFromBytesJSON([]byte(run.PipelineRuntimeManifest))
			require.NoError(t, err)
			require.NotNil(t, workflow.Spec.PodMetadata)
			assert.NoError(t, workflow.CanRetry())
			if removeMarker {
				workflow.Spec.PodMetadata = nil
			}
			workflow.Status.Phase = v1alpha1.WorkflowFailed
			syncWorkflowReportWithFakeCluster(t, store, workflow)
			_, err = manager.ReportWorkflowResource(context.Background(), workflow)
			require.NoError(t, err)

			stored, err := manager.GetRun(run.UUID)
			require.NoError(t, err)
			persisted, err := util.NewWorkflowFromBytesJSON([]byte(stored.WorkflowRuntimeManifest))
			require.NoError(t, err)
			assert.Equal(t, workflow.Spec.PodMetadata, persisted.Spec.PodMetadata)

			err = manager.RetryRun(context.Background(), run.UUID)
			if removeMarker {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "missing the IR compiler's v2_component pod metadata marker")
				stored, err = manager.GetRun(run.UUID)
				require.NoError(t, err)
				assert.Equal(t, model.RuntimeStateFailed, stored.State)
			} else {
				require.NoError(t, err)
				stored, err = manager.GetRun(run.UUID)
				require.NoError(t, err)
				assert.Equal(t, model.RuntimeStateRunning, stored.State)
			}
		})
	}
}

func TestRetryRun_RefreshesDivergentWorkflowName(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	expectedWorkflowName := runDetail.K8SName

	storedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	storedRun.K8SName = "stale-workflow-name"
	require.NoError(t, manager.runStore.UpdateRun(storedRun))

	require.NoError(t, manager.RetryRun(context.Background(), runDetail.UUID))
	retriedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, expectedWorkflowName, retriedRun.K8SName)
}

func TestRetryRun_RetriesWorkflowUpdateConflict(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	workflowClient := client.NewWorkflowClientFake()
	seedRetryWorkflow(t, manager, runDetail.UUID, workflowClient)
	conflictWorkflowClient := &updateConflictWorkflowClient{
		FakeWorkflowClient:       workflowClient,
		updateConflictsRemaining: 1,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: conflictWorkflowClient}

	err := manager.RetryRun(context.Background(), runDetail.UUID)

	require.NoError(t, err)
	assert.Equal(t, 0, conflictWorkflowClient.updateConflictsRemaining)
	assert.Equal(t, 0, conflictWorkflowClient.createCalls)
}

func TestRetryRun_ReturnsUnavailableWhenWorkflowUpdateConflictPersists(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	workflowClient := client.NewWorkflowClientFake()
	seedRetryWorkflow(t, manager, runDetail.UUID, workflowClient)
	conflictWorkflowClient := &persistentConflictWorkflowClient{
		FakeWorkflowClient: workflowClient,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: conflictWorkflowClient}

	err := manager.RetryRun(context.Background(), runDetail.UUID)

	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "expected retryable error after persistent workflow update conflict, got: %v", err)
	assert.Greater(t, conflictWorkflowClient.updateCalls, 1)
	assert.Equal(t, 0, conflictWorkflowClient.createCalls)
}

func TestRetryRun_RetriesWorkflowUpdateAfterCreateAlreadyExists(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	workflowClient := client.NewWorkflowClientFake()
	seedRetryWorkflow(t, manager, runDetail.UUID, workflowClient)
	alreadyExistsWorkflowClient := &createAlreadyExistsWorkflowClient{
		FakeWorkflowClient:           workflowClient,
		updateNotFoundRemaining:      1,
		createAlreadyExistsRemaining: 1,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: alreadyExistsWorkflowClient}

	err := manager.RetryRun(context.Background(), runDetail.UUID)

	require.NoError(t, err)
	assert.Equal(t, 0, alreadyExistsWorkflowClient.updateNotFoundRemaining)
	assert.Equal(t, 0, alreadyExistsWorkflowClient.createAlreadyExistsRemaining)
}

func TestRetryRun_CreatesWorkflowAfterRetryableGetFailure(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	workflowClient := &retryableGetFailureWorkflowClient{
		FakeWorkflowClient:   client.NewWorkflowClientFake(),
		getFailuresRemaining: 10,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

	err := manager.RetryRun(context.Background(), runDetail.UUID)

	require.NoError(t, err)
	// Ownership precheck performs one Get before reconcile; reconcile then
	// consumes another retryable failure before creating the replacement.
	assert.Equal(t, 8, workflowClient.getFailuresRemaining)
	assert.Equal(t, 1, workflowClient.createCalls)
}

func TestRetryRun_RetriesRetryableWorkflowUpdateFailure(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	workflowClient := client.NewWorkflowClientFake()
	seedRetryWorkflow(t, manager, runDetail.UUID, workflowClient)
	retryableFailureWorkflowClient := &retryableUpdateFailureWorkflowClient{
		FakeWorkflowClient:      workflowClient,
		updateFailuresRemaining: 1,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: retryableFailureWorkflowClient}

	err := manager.RetryRun(context.Background(), runDetail.UUID)

	require.NoError(t, err)
	assert.Equal(t, 0, retryableFailureWorkflowClient.updateFailuresRemaining)
	assert.Equal(t, 0, retryableFailureWorkflowClient.createCalls)
}

func TestRetryRun_GenericWorkflowUpdateFailureDoesNotCreate(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	workflowClient := client.NewWorkflowClientFake()
	seedRetryWorkflow(t, manager, runDetail.UUID, workflowClient)
	genericFailureWorkflowClient := &genericUpdateFailureWorkflowClient{
		FakeWorkflowClient: workflowClient,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: genericFailureWorkflowClient}

	err := manager.RetryRun(context.Background(), runDetail.UUID)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "error updating workflow")
	assert.Equal(t, 0, genericFailureWorkflowClient.createCalls)
}

func TestRetryRun_PreservesRunFields(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	originalRun, err := manager.GetRun(runDetail.UUID)
	require.Nil(t, err)
	assert.Equal(t, string(v1alpha1.WorkflowFailed), string(originalRun.Conditions))

	err = manager.RetryRun(context.Background(), runDetail.UUID)
	require.Nil(t, err)

	retriedRun, err := manager.GetRun(runDetail.UUID)
	require.Nil(t, err)

	// Core identifying fields must be preserved after retry
	assert.Equal(t, originalRun.UUID, retriedRun.UUID)
	assert.Equal(t, originalRun.DisplayName, retriedRun.DisplayName)
	assert.Equal(t, originalRun.ExperimentId, retriedRun.ExperimentId)
	// FinishedAtInSec must be reset to 0 on retry
	assert.Equal(t, int64(0), retriedRun.FinishedAtInSec)
	// State must be updated to Running
	assert.Equal(t, model.RuntimeStateRunning, retriedRun.State)

	// StateHistory must preserve pre-retry entries and append a new RUNNING entry.
	// With the old sparse-struct UpdateRun call, StateHistory would be overwritten
	// to a single entry; passing the full run object preserves history.
	originalHistoryLen := len(originalRun.StateHistory)
	assert.Greater(t, originalHistoryLen, 0)
	require.Greater(t, len(retriedRun.StateHistory), originalHistoryLen)
	lastEntry := retriedRun.StateHistory[len(retriedRun.StateHistory)-1]
	assert.Equal(t, model.RuntimeStateRunning, lastEntry.State)
}

func TestRetryRun_ReopensMLflowParentAndFailedNestedRuns(t *testing.T) {
	type updateCall struct {
		RunID  string
		Status string
	}
	var updateCalls []updateCall
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/experiments/get-by-name":
			// Return experiment for initial run creation
			_, _ = w.Write([]byte(`{"experiment":{"experiment_id":"exp-1","name":"Default"}}`))
		case "/api/2.0/mlflow/runs/create":
			// Return a temporary parent run ID for initial run creation
			_, _ = w.Write([]byte(`{"run":{"info":{"run_id":"temp-parent-run"}}}`))
		case "/api/2.0/mlflow/runs/update":
			defer r.Body.Close()
			var payload struct {
				RunID  string `json:"run_id"`
				Status string `json:"status"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
			updateCalls = append(updateCalls, updateCall{RunID: payload.RunID, Status: payload.Status})
			_, _ = w.Write([]byte(`{}`))
		case "/api/2.0/mlflow/runs/search":
			body, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if strings.Contains(string(body), "parent-run-1") {
				_, _ = w.Write([]byte(`{
				"runs": [
					{"info":{"run_id":"nested-failed","status":"FAILED"}},
					{"info":{"run_id":"nested-killed","status":"KILLED"}},
					{"info":{"run_id":"nested-finished","status":"FINISHED"}}
				]
			}`))
			} else {
				_, _ = w.Write([]byte(`{"runs":[]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setupTestSAToken(t, "retry-token")
	setupMLflowViperConfig(t, server.URL)

	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	runWithPluginOutput, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	mlflowOutput := apiservermlflow.SuccessfulPluginOutput("exp-1", "exp-1", "parent-run-1", server.URL+"/runs/parent-run-1")
	lt, err := apiserverPlugins.SerializePluginsOutput(map[string]*apiv2.PluginOutput{apiservermlflow.PluginName: mlflowOutput})
	require.NoError(t, err)
	runWithPluginOutput.PluginsOutputString = lt
	require.NoError(t, manager.runStore.UpdateRun(runWithPluginOutput))

	err = manager.RetryRun(context.Background(), runDetail.UUID)
	require.NoError(t, err)

	assert.Contains(t, updateCalls, updateCall{RunID: "parent-run-1", Status: "RUNNING"})
	assert.Contains(t, updateCalls, updateCall{RunID: "nested-failed", Status: "RUNNING"})
	assert.Contains(t, updateCalls, updateCall{RunID: "nested-killed", Status: "RUNNING"})
	assert.NotContains(t, updateCalls, updateCall{RunID: "nested-finished", Status: "RUNNING"})

	updatedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	updatedOutputs, err := apiserverPlugins.DeserializePluginsOutput(updatedRun.PluginsOutputString)
	require.NoError(t, err)
	updatedOutput := updatedOutputs["mlflow"]
	require.NotNil(t, updatedOutput)
	assert.Equal(t, apiv2.PluginState_PLUGIN_SUCCEEDED, updatedOutput.State)
	assert.Equal(t, "", updatedOutput.StateMessage)
}

func TestRetryRun_ResetsFailedTaskAttemptStateButPreservesSuccessfulSiblings(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatalV2()
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	experiment, err := manager.CreateExperiment(&model.Experiment{Name: "e1", Namespace: "ns1"})
	require.NoError(t, err)
	runDetail, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)
	updatedWorkflow := util.NewWorkflow(testWorkflow.DeepCopy())
	updatedWorkflow.Spec.ServiceAccountName = common.DefaultPipelineRunnerServiceAccount
	updatedWorkflow.SetLabels(util.LabelKeyWorkflowRunId, runDetail.UUID)
	updatedWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	updatedWorkflow.Status.Nodes = map[string]v1alpha1.NodeStatus{
		"node1": {Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	}
	syncWorkflowReportWithFakeCluster(t, store, updatedWorkflow)
	_, err = manager.ReportWorkflowResource(context.Background(), updatedWorkflow)
	require.NoError(t, err)

	failedPods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "old-pod", Uid: "old-uid", Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)
	failedOutputs, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{{
		ParameterKey: "result",
		Value:        structpb.NewStringValue("stale"),
		Type:         apiv2.IOType_OUTPUT,
	}})
	require.NoError(t, err)
	failedTask, err := store.TaskStore().CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          runDetail.UUID,
		Name:             "failed-task",
		ScopePath:        "root.failed-task",
		Type:             model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:            model.TaskStatus(apiv2.PipelineTask_FAILED),
		Fingerprint:      "fp-failed-task",
		Pods:             failedPods,
		StatusMetadata:   model.JSONData{"message": "old failure"},
		OutputParameters: failedOutputs,
		TypeAttrs:        model.JSONData{},
		FinishedInSec:    10,
	})
	require.NoError(t, err)

	artifact, err := store.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       util.StringPointer("s3://bucket/stale-artifact"),
		Name:      "stale-artifact",
	})
	require.NoError(t, err)
	producer, err := model.ProtoMessageToJSONData(&apiv2.IOProducer{TaskName: failedTask.Name})
	require.NoError(t, err)
	_, err = store.ArtifactTaskStore().CreateArtifactTask(&model.ArtifactTask{
		ArtifactID:  artifact.UUID,
		TaskID:      failedTask.UUID,
		RunUUID:     runDetail.UUID,
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		Producer:    producer,
		ArtifactKey: "result",
	})
	require.NoError(t, err)
	_, err = store.ArtifactTaskStore().CreateArtifactTask(&model.ArtifactTask{
		ArtifactID:  artifact.UUID,
		TaskID:      failedTask.UUID,
		RunUUID:     runDetail.UUID,
		Type:        model.IOType(apiv2.IOType_COMPONENT_INPUT),
		Producer:    producer,
		ArtifactKey: "dataset",
	})
	require.NoError(t, err)

	succeededOutputs, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_InputOutputs_IOParameter{{
		ParameterKey: "result",
		Value:        structpb.NewStringValue("stable"),
		Type:         apiv2.IOType_OUTPUT,
	}})
	require.NoError(t, err)
	succeededTask, err := store.TaskStore().CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          runDetail.UUID,
		Name:             "succeeded-task",
		ScopePath:        "root.succeeded-task",
		Type:             model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:            model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		Fingerprint:      "fp-succeeded-task",
		OutputParameters: succeededOutputs,
		TypeAttrs:        model.JSONData{},
		FinishedInSec:    9,
	})
	require.NoError(t, err)

	err = manager.RetryRun(context.Background(), runDetail.UUID)
	require.NoError(t, err)

	actualRunDetail, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)

	tasksByName := map[string]*model.Task{}
	for _, task := range actualRunDetail.Tasks {
		tasksByName[task.Name] = task
	}

	retriedFailedTask := tasksByName[failedTask.Name]
	require.NotNil(t, retriedFailedTask)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_RUNNING), retriedFailedTask.State)
	assert.Equal(t, int64(0), retriedFailedTask.FinishedInSec)
	assert.Nil(t, retriedFailedTask.StatusMetadata)
	assert.Empty(t, retriedFailedTask.Pods)
	assert.Empty(t, retriedFailedTask.OutputParameters)
	assert.Empty(t, retriedFailedTask.OutputArtifactsHydrated)
	require.NotEmpty(t, retriedFailedTask.StateHistory)

	opts, err := list.NewOptions(&model.ArtifactTask{}, 20, "", nil)
	require.NoError(t, err)
	links, total, _, err := store.ArtifactTaskStore().ListArtifactTasks(
		[]*model.FilterContext{{ReferenceKey: &model.ReferenceKey{Type: model.TaskResourceType, ID: failedTask.UUID}}},
		nil,
		opts,
	)
	require.NoError(t, err)
	assert.Equal(t, 0, total)
	assert.Empty(t, links)

	preservedSucceededTask := tasksByName[succeededTask.Name]
	require.NotNil(t, preservedSucceededTask)
	assert.Equal(t, model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), preservedSucceededTask.State)
	assert.NotEmpty(t, preservedSucceededTask.OutputParameters)
}

func TestRetryRun_ReplayedArtifactWriteAfterCleanupIsStaleAttempt(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatalV2()
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	experiment, err := manager.CreateExperiment(&model.Experiment{Name: "e1", Namespace: "ns1"})
	require.NoError(t, err)
	runDetail, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)
	failedWorkflow := util.NewWorkflow(testWorkflow.DeepCopy())
	failedWorkflow.Spec.ServiceAccountName = common.DefaultPipelineRunnerServiceAccount
	failedWorkflow.SetLabels(util.LabelKeyWorkflowRunId, runDetail.UUID)
	failedWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	failedWorkflow.Status.Nodes = map[string]v1alpha1.NodeStatus{
		"node1": {Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	}
	syncWorkflowReportWithFakeCluster(t, store, failedWorkflow)
	_, err = manager.ReportWorkflowResource(context.Background(), failedWorkflow)
	require.NoError(t, err)

	createTask := func(name string, state apiv2.PipelineTask_TaskState) *model.Task {
		task, err := store.TaskStore().CreateTask(&model.Task{
			Namespace:   "ns1",
			RunUUID:     runDetail.UUID,
			Name:        name,
			ScopePath:   "root." + name,
			Type:        model.TaskType(apiv2.PipelineTask_RUNTIME),
			State:       model.TaskStatus(state),
			Fingerprint: "fp-" + name,
			TypeAttrs:   model.JSONData{},
		})
		require.NoError(t, err)
		return task
	}
	failedTask := createTask("failed-task", apiv2.PipelineTask_FAILED)
	succeededTask := createTask("succeeded-task", apiv2.PipelineTask_SUCCEEDED)

	newArtifact := func(name string) *model.Artifact {
		return &model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Artifact),
			URI:       util.StringPointer("s3://bucket/" + name),
			Name:      name,
		}
	}
	newLink := func(task *model.Task, key string) *model.ArtifactTask {
		producer, err := model.ProtoMessageToJSONData(&apiv2.IOProducer{TaskName: task.Name})
		require.NoError(t, err)
		return &model.ArtifactTask{
			TaskID:      task.UUID,
			RunUUID:     runDetail.UUID,
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			Producer:    producer,
			ArtifactKey: key,
		}
	}
	countRows := func(query string, args ...any) int {
		var count int
		require.NoError(t, store.DB().QueryRow(query, args...).Scan(&count))
		return count
	}
	requireCode := func(err error, code codes.Code) {
		require.Error(t, err)
		var userErr *util.UserError
		require.True(t, errors.As(err, &userErr), "expected *util.UserError, got %T: %v", err, err)
		assert.Equal(t, code, userErr.ExternalStatusCode(), "unexpected status for error: %v", err)
	}

	staleArtifact, _, err := manager.CreateArtifactWithTask(newArtifact("stale-model"), newLink(failedTask, "model"), "operation-failed-attempt")
	require.NoError(t, err)
	siblingArtifact, siblingLink, err := manager.CreateArtifactWithTask(newArtifact("sibling-model"), newLink(succeededTask, "model"), "operation-sibling")
	require.NoError(t, err)

	require.NoError(t, manager.RetryRun(context.Background(), runDetail.UUID))
	require.Equal(t, 0, countRows("SELECT count(*) FROM artifact_tasks WHERE TaskID = ?", failedTask.UUID))

	_, _, err = manager.CreateArtifactWithTask(newArtifact("stale-model"), newLink(failedTask, "model"), "operation-failed-attempt")
	requireCode(err, codes.FailedPrecondition)
	assert.Equal(t, 0, countRows("SELECT count(*) FROM artifact_tasks WHERE TaskID = ?", failedTask.UUID),
		"a stale replay must not restore the old attempt's output link")

	replayedSibling, replayedSiblingLink, err := manager.CreateArtifactWithTask(newArtifact("sibling-model"), newLink(succeededTask, "model"), "operation-sibling")
	require.NoError(t, err)
	assert.Equal(t, siblingArtifact.UUID, replayedSibling.UUID)
	assert.Equal(t, siblingLink.UUID, replayedSiblingLink.UUID)

	newAttemptArtifact, _, err := manager.CreateArtifactWithTask(newArtifact("new-model"), newLink(failedTask, "model"), "operation-new-attempt")
	require.NoError(t, err)
	assert.NotEqual(t, staleArtifact.UUID, newAttemptArtifact.UUID)
	assert.Equal(t, 1, countRows("SELECT count(*) FROM artifact_tasks WHERE TaskID = ?", failedTask.UUID))

	artifactsBeforeBatch := countRows("SELECT count(*) FROM artifacts")
	_, _, err = manager.CreateArtifactsWithTasks(
		[]*model.Artifact{newArtifact("batch-model"), newArtifact("stale-model")},
		[]*model.ArtifactTask{newLink(failedTask, "batch"), newLink(failedTask, "model")},
		[]string{"operation-batch", "operation-failed-attempt"},
	)
	requireCode(err, codes.FailedPrecondition)
	assert.Equal(t, artifactsBeforeBatch, countRows("SELECT count(*) FROM artifacts"), "the batch must roll back as a whole")
	assert.Equal(t, 1, countRows("SELECT count(*) FROM artifact_tasks WHERE TaskID = ?", failedTask.UUID))
}

func TestRetryRun_RunNotExist(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	err := manager.RetryRun(context.Background(), "1")
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "not found")
}

func TestRetryRun_FailedDeletePods(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	manager.k8sCoreClient = client.NewFakeKubernetesCoreClientWithBadPodClient()
	err := manager.RetryRun(context.Background(), runDetail.UUID)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "failed to delete pod")
}

func TestRetryRun_FailedDeletePodsCompressed(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRunCompressed(t)
	defer store.Close()

	manager.k8sCoreClient = client.NewFakeKubernetesCoreClientWithBadPodClient()
	err := manager.RetryRun(context.Background(), runDetail.UUID)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "failed to delete pod")
}

func TestRetryRun_FailedOffloadNodeStatus(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRunOffloaded(t)
	defer store.Close()

	manager.k8sCoreClient = client.NewFakeKubernetesCoreClientWithBadPodClient()
	err := manager.RetryRun(context.Background(), runDetail.UUID)
	assert.NotNil(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Internal))
	assert.Contains(t, err.Error(), "OffloadNodeStatusVersion")
	assert.Contains(t, err.Error(), "hydrating workflow node status")
}

func TestRetryRun_RejectsForeignSameNameWorkflow(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	originalUID := storedWorkflowUID(t, run)
	workflowClient := store.ExecClient().Execution(run.Namespace)

	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	foreignWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	createdForeign, err := workflowClient.Create(ctx, foreignWorkflow, v1.CreateOptions{})
	require.NoError(t, err)
	foreignUID := createdForeign.ExecutionObjectMeta().UID

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong to this run")

	liveForeign, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, foreignUID, liveForeign.ExecutionObjectMeta().UID)
	assert.Equal(t, string(v1alpha1.WorkflowFailed), string(liveForeign.ExecutionStatus().Condition()))

	unchangedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, unchangedRun.State)
	assert.Equal(t, originalUID, storedWorkflowUID(t, unchangedRun))
}

// Foreign same-name rejection must happen before attempt-local task/artifact
// cleanup so a rejected retry cannot strand the failed attempt without links.
func TestRetryRun_RejectsForeignSameNameWorkflow_PreservesTaskArtifactLinks(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	workflowClient := store.ExecClient().Execution(run.Namespace)

	failedTask, err := store.TaskStore().CreateTask(&model.Task{
		Namespace:     "ns1",
		RunUUID:       runDetail.UUID,
		Name:          "failed-task",
		ScopePath:     "root.failed-task",
		Type:          model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:         model.TaskStatus(apiv2.PipelineTask_FAILED),
		Fingerprint:   "fp-failed-foreign",
		TypeAttrs:     model.JSONData{},
		FinishedInSec: 10,
	})
	require.NoError(t, err)
	artifact, err := store.ArtifactStore().CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       util.StringPointer("s3://bucket/foreign-reject-artifact"),
		Name:      "foreign-reject-artifact",
	})
	require.NoError(t, err)
	producer, err := model.ProtoMessageToJSONData(&apiv2.IOProducer{TaskName: failedTask.Name})
	require.NoError(t, err)
	_, err = store.ArtifactTaskStore().CreateArtifactTask(&model.ArtifactTask{
		ArtifactID:  artifact.UUID,
		TaskID:      failedTask.UUID,
		RunUUID:     runDetail.UUID,
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		Producer:    producer,
		ArtifactKey: "result",
	})
	require.NoError(t, err)

	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	foreignWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	_, err = workflowClient.Create(ctx, foreignWorkflow, v1.CreateOptions{})
	require.NoError(t, err)

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong to this run")

	opts, optsErr := list.NewOptions(&model.ArtifactTask{}, 20, "", nil)
	require.NoError(t, optsErr)
	links, total, _, listErr := store.ArtifactTaskStore().ListArtifactTasks(
		[]*model.FilterContext{{ReferenceKey: &model.ReferenceKey{Type: model.TaskResourceType, ID: failedTask.UUID}}},
		nil,
		opts,
	)
	require.NoError(t, listErr)
	assert.Equal(t, 1, total)
	require.Len(t, links, 1)
	assert.Equal(t, artifact.UUID, links[0].ArtifactID)
}

func TestRetryRun_RejectsForeignSuspendedSameNameWorkflowWithoutClaimMarker(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	originalUID := storedWorkflowUID(t, run)
	workflowClient := store.ExecClient().Execution(run.Namespace)

	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	suspend := true
	foreignPlaceholder := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Spec:   v1alpha1.WorkflowSpec{Suspend: &suspend},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowUnknown},
	})
	createdForeign, err := workflowClient.Create(ctx, foreignPlaceholder, v1.CreateOptions{})
	require.NoError(t, err)
	foreignUID := createdForeign.ExecutionObjectMeta().UID
	_, hasClaim := createdForeign.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryPlaceholderClaim]
	require.False(t, hasClaim)

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong to this run")

	liveForeign, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, foreignUID, liveForeign.ExecutionObjectMeta().UID)
	require.NotNil(t, liveForeign.(*util.Workflow).Spec.Suspend)
	assert.True(t, *liveForeign.(*util.Workflow).Spec.Suspend)

	unchangedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, unchangedRun.State)
	assert.Equal(t, originalUID, storedWorkflowUID(t, unchangedRun))
	// RetryGeneration stays monotonic across RollbackRetryClaim.
	assert.Equal(t, int64(1), unchangedRun.RetryGeneration)
}

func TestRetryRun_RejectsSameNameWorkflowWithoutRunLabelBeforeTaskReset(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	originalUID := storedWorkflowUID(t, run)
	workflowClient := store.ExecClient().Execution(run.Namespace)

	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	foreign := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			// Intentionally no run label: previously treated as eligible for create.
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	created, err := workflowClient.Create(ctx, foreign, v1.CreateOptions{})
	require.NoError(t, err)

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong to this run")

	live, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, created.ExecutionObjectMeta().UID, live.ExecutionObjectMeta().UID)

	unchangedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, unchangedRun.State)
	assert.Equal(t, originalUID, storedWorkflowUID(t, unchangedRun))
}

func TestRetryRun_RejectsForeignWorkflowWithForgedRetryGenerationOnly(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	originalUID := storedWorkflowUID(t, run)
	workflowClient := store.ExecClient().Execution(run.Namespace)

	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	forged := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Annotations: map[string]string{
				util.AnnotationKeyRetryGeneration: "1",
			},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	created, err := workflowClient.Create(ctx, forged, v1.CreateOptions{})
	require.NoError(t, err)

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong to this run")

	live, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, created.ExecutionObjectMeta().UID, live.ExecutionObjectMeta().UID)
	unchanged, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, originalUID, storedWorkflowUID(t, unchanged))
}

func TestRetryRun_RejectsForeignPlaceholderWithForgedDeterministicClaim(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	workflowClient := store.ExecClient().Execution(run.Namespace)

	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	suspend := true
	// Legacy forgeable claim shape without nonce, or wrong nonce.
	forged := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Annotations: map[string]string{
				util.AnnotationKeyRetryPlaceholderClaim: fmt.Sprintf("%s/%d", run.UUID, 1),
				util.AnnotationKeyRetryClaimNonce:       "forged-nonce",
			},
		},
		Spec:   v1alpha1.WorkflowSpec{Suspend: &suspend},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowUnknown},
	})
	_, err = workflowClient.Create(ctx, forged, v1.CreateOptions{})
	require.NoError(t, err)

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong to this run")
}

func TestRetryRun_AdoptsTerminalOffloadedWorkflowHydratesBeforePersist(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	repo := util.NewMemoryOffloadNodeStatusRepo()
	util.SetWorkflowHydratorForTest(t, util.NewMemoryWorkflowHydrator(repo))

	_, _, _, claimGeneration, claimNonce, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	_, err := store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, runDetail.UUID)
	require.NoError(t, err)

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	workflowClient := store.ExecClient().Execution(run.Namespace)
	_ = workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{})

	activated := util.NewWorkflow(testWorkflow.DeepCopy())
	activated.SetServiceAccount(run.ServiceAccount)
	activated.SetLabels(util.LabelKeyWorkflowRunId, run.UUID)
	activated.SetAnnotations(util.AnnotationKeyRetryGeneration, strconv.FormatInt(claimGeneration, 10))
	activated.SetAnnotations(util.AnnotationKeyRetryClaimNonce, claimNonce)
	activated.Status.Phase = v1alpha1.WorkflowFailed
	activated.Status.Nodes = nil
	activated.Status.OffloadNodeStatusVersion = "offload-hash"
	activated.Status.FinishedAt = v1.NewTime(time.Unix(500, 0))
	created, err := workflowClient.Create(ctx, activated, v1.CreateOptions{})
	require.NoError(t, err)
	terminalUID := created.ExecutionObjectMeta().UID
	repo.Put(string(terminalUID), "offload-hash", map[string]v1alpha1.NodeStatus{
		"node1": {ID: "node1", Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	})

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))

	adopted, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, adopted.State)
	assert.Contains(t, string(adopted.WorkflowRuntimeManifest), "node1")
	assert.NotContains(t, string(adopted.WorkflowRuntimeManifest), "offload-hash")

	require.NoError(t, repo.Delete(ctx, string(terminalUID), "offload-hash"))
	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID),
		"next retry must use the hydrated adopted snapshot after offload GC")
}

func TestRetryRun_AdoptsOwnedPlaceholderWithClaimMarker(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	originalUID := storedWorkflowUID(t, run)
	require.NotEmpty(t, originalUID)
	priorManifest := string(run.WorkflowRuntimeManifest)
	require.Contains(t, priorManifest, "node1")
	workflowClient := store.ExecClient().Execution(run.Namespace)

	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	// Claim first so the planted placeholder can carry the unpredictable nonce.
	// Expire the claim so RetryRun resumes activation instead of taking over.
	_, _, _, claimGeneration, claimNonce, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	require.Equal(t, int64(1), claimGeneration)
	require.NotEmpty(t, claimNonce)
	_, err = store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, runDetail.UUID)
	require.NoError(t, err)
	// Ownership alone must not report success: RetryRun resumes activation.
	suspend := true
	ownedPlaceholder := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Annotations: map[string]string{
				util.AnnotationKeyRetryPlaceholderClaim: util.RetryPlaceholderClaimValue(run.UUID, 1, claimNonce),
				util.AnnotationKeyRetryClaimNonce:       claimNonce,
			},
		},
		Spec:   v1alpha1.WorkflowSpec{Suspend: &suspend},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowUnknown},
	})
	createdPlaceholder, err := workflowClient.Create(ctx, ownedPlaceholder, v1.CreateOptions{})
	require.NoError(t, err)
	placeholderUID := createdPlaceholder.ExecutionObjectMeta().UID
	require.NotEqual(t, originalUID, placeholderUID)

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))

	retried, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, retried.State)
	assert.Equal(t, placeholderUID, storedWorkflowUID(t, retried))
	saved, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(retried.WorkflowRuntimeManifest))
	require.NoError(t, err)
	if suspend := saved.(*util.Workflow).Spec.Suspend; suspend != nil {
		assert.False(t, *suspend, "success must persist the activated workflow, not the empty suspended placeholder")
	}
	assert.Equal(t, "1", saved.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration])
	live, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, placeholderUID, live.ExecutionObjectMeta().UID)
	assert.Equal(t, "1", live.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration])
	if live.(*util.Workflow).Spec.Suspend != nil {
		assert.False(t, *live.(*util.Workflow).Spec.Suspend, "activation must clear placeholder suspend")
	}
}

func TestRetryRun_FailedActivationDoesNotReportSuccess(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	// Include a succeeded sibling so GenerateRetryExecution retains it; after a
	// failed activation the prior snapshot (including that node) must remain.
	failedWithRetained := util.NewWorkflow(testWorkflow.DeepCopy())
	failedWithRetained.SetServiceAccount(run.ServiceAccount)
	failedWithRetained.SetLabels(util.LabelKeyWorkflowRunId, run.UUID)
	failedWithRetained.Status.Phase = v1alpha1.WorkflowFailed
	failedWithRetained.Status.Nodes = map[string]v1alpha1.NodeStatus{
		"ok":   {ID: "ok", Name: "ok-pod", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded},
		"fail": {ID: "fail", Name: "fail-pod", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	}
	syncWorkflowReportWithFakeCluster(t, store, failedWithRetained)
	_, err = manager.ReportWorkflowResource(ctx, failedWithRetained)
	require.NoError(t, err)
	run, err = manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	priorManifest := string(run.WorkflowRuntimeManifest)
	require.Contains(t, priorManifest, "ok-pod")

	workflowClient := client.NewWorkflowClientFake()
	// Seed a disposable UID so recreate does not reuse testWorkflow.UID.
	_, err = workflowClient.Create(ctx, util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{Name: "seed-uid"},
	}), v1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, workflowClient.Delete(ctx, "seed-uid", v1.DeleteOptions{}))

	rejectingClient := &retryableUpdateFailureWorkflowClient{
		FakeWorkflowClient:      workflowClient,
		updateFailuresRemaining: 32, // exhaust DefaultRetry + error-recovery resume
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: rejectingClient}

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err, "failed activating updates must not report retry success")
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable),
		"expected Unavailable after failed activation, got: %v", err)

	afterFail, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.NotEqual(t, model.RuntimeStateRunning, afterFail.State,
		"run must not be marked Running after failed activation")
	assert.Equal(t, model.RuntimeStatePending, afterFail.State,
		"failed activation must preserve the retry claim, not invent Running")
	assert.Contains(t, string(afterFail.WorkflowRuntimeManifest), "ok-pod",
		"prior successful nodes must survive a failed activation")
	savedAfterFail, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(afterFail.WorkflowRuntimeManifest))
	require.NoError(t, err)
	if suspend := savedAfterFail.(*util.Workflow).Spec.Suspend; suspend != nil {
		assert.False(t, *suspend, "empty suspended placeholder must not replace the saved runtime snapshot")
	}

	live, liveErr := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	if liveErr == nil {
		_, hasGeneration := live.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration]
		assert.False(t, hasGeneration, "placeholder must remain unactivated while updates are rejected")
		require.NotNil(t, live.(*util.Workflow).Spec.Suspend)
		assert.True(t, *live.(*util.Workflow).Spec.Suspend)
	}

	// Age out the claim and restore writes so a later RetryRun can resume activation.
	_, err = store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, runDetail.UUID)
	require.NoError(t, err)
	rejectingClient.updateFailuresRemaining = 0

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))
	recovered, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, recovered.State)
	assert.Contains(t, string(recovered.WorkflowRuntimeManifest), util.AnnotationKeyRetryGeneration)
	live, err = workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "1", live.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration])
	if live.(*util.Workflow).Spec.Suspend != nil {
		assert.False(t, *live.(*util.Workflow).Spec.Suspend)
	}
}

func TestRetryRun_ImmediateRecoveryActivatesAfterTransientUpdateFailures(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	failedWithRetained := util.NewWorkflow(testWorkflow.DeepCopy())
	failedWithRetained.SetServiceAccount(run.ServiceAccount)
	failedWithRetained.SetLabels(util.LabelKeyWorkflowRunId, run.UUID)
	failedWithRetained.Status.Phase = v1alpha1.WorkflowFailed
	failedWithRetained.Status.Nodes = map[string]v1alpha1.NodeStatus{
		"ok":   {ID: "ok", Name: "ok-pod", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded},
		"fail": {ID: "fail", Name: "fail-pod", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	}
	syncWorkflowReportWithFakeCluster(t, store, failedWithRetained)
	_, err = manager.ReportWorkflowResource(ctx, failedWithRetained)
	require.NoError(t, err)

	workflowClient := client.NewWorkflowClientFake()
	_, err = workflowClient.Create(ctx, util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{Name: "seed-uid"},
	}), v1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, workflowClient.Delete(ctx, "seed-uid", v1.DeleteOptions{}))

	// DefaultRetry has Steps=5. Exhaust those activation updates so
	// updateOrCreateRetryWorkflow returns, then the immediate recovery
	// resume must succeed on the sixth update using the prepared spec.
	rejectingClient := &retryableUpdateFailureWorkflowClient{
		FakeWorkflowClient:      workflowClient,
		updateFailuresRemaining: 5,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: rejectingClient}

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))
	assert.Equal(t, 6, rejectingClient.updateCalls,
		"five reconcile failures plus one immediate-recovery activation update")

	recovered, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, recovered.State)
	assert.Contains(t, string(recovered.WorkflowRuntimeManifest), "ok-pod")
	live, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "1", live.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration])
	if live.(*util.Workflow).Spec.Suspend != nil {
		assert.False(t, *live.(*util.Workflow).Spec.Suspend)
	}
}

func TestRetryRun_LegacyMissingStoredUID_PreservesNodesAfterFailedActivation(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	failedWithRetained := util.NewWorkflow(testWorkflow.DeepCopy())
	failedWithRetained.SetServiceAccount(run.ServiceAccount)
	failedWithRetained.SetLabels(util.LabelKeyWorkflowRunId, run.UUID)
	failedWithRetained.Status.Phase = v1alpha1.WorkflowFailed
	failedWithRetained.Status.Nodes = map[string]v1alpha1.NodeStatus{
		"ok":   {ID: "ok", Name: "ok-pod", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded},
		"fail": {ID: "fail", Name: "fail-pod", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	}
	syncWorkflowReportWithFakeCluster(t, store, failedWithRetained)
	_, err = manager.ReportWorkflowResource(ctx, failedWithRetained)
	require.NoError(t, err)
	run, err = manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	require.Contains(t, string(run.WorkflowRuntimeManifest), "ok-pod")
	require.Contains(t, string(run.WorkflowRuntimeManifest), "fail-pod")

	persistLegacyRuntimeManifestWithoutUID(t, store, run, false)

	workflowClient := client.NewWorkflowClientFake()
	_, err = workflowClient.Create(ctx, util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{Name: "seed-uid"},
	}), v1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, workflowClient.Delete(ctx, "seed-uid", v1.DeleteOptions{}))
	rejectingClient := &retryableUpdateFailureWorkflowClient{
		FakeWorkflowClient:      workflowClient,
		updateFailuresRemaining: 32,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: rejectingClient}

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))

	afterFail, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStatePending, afterFail.State)
	assert.Contains(t, string(afterFail.WorkflowRuntimeManifest), "ok-pod",
		"legacy identity repair must not replace retained Failed nodes with an empty placeholder")
	assert.Contains(t, string(afterFail.WorkflowRuntimeManifest), "fail-pod")
	savedAfterFail, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(afterFail.WorkflowRuntimeManifest))
	require.NoError(t, err)
	assert.Equal(t, string(v1alpha1.WorkflowFailed), string(savedAfterFail.ExecutionStatus().Condition()),
		"legacy identity repair must preserve the terminal Failed phase")
	assert.NotEmpty(t, savedAfterFail.ExecutionObjectMeta().UID,
		"legacy identity repair must still record the placeholder UID")

	_, err = store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, runDetail.UUID)
	require.NoError(t, err)

	// Persistence agent can report the unactivated placeholder (Argo may mark
	// a suspended Workflow Running). That report must not erase retained nodes.
	livePlaceholder, liveErr := rejectingClient.Get(ctx, runDetail.K8SName, v1.GetOptions{})
	require.NoError(t, liveErr)
	placeholderReport := util.NewWorkflow(livePlaceholder.(*util.Workflow).DeepCopy())
	placeholderReport.Status.Phase = v1alpha1.WorkflowRunning
	placeholderReport.Status.Nodes = nil
	_, err = manager.ReportWorkflowResource(ctx, placeholderReport)
	require.NoError(t, err)
	afterReport, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStatePending, afterReport.State)
	assert.Contains(t, string(afterReport.WorkflowRuntimeManifest), "ok-pod",
		"unactivated placeholder report must not erase retained nodes")
	assert.Contains(t, string(afterReport.WorkflowRuntimeManifest), "fail-pod")
	savedAfterReport, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(afterReport.WorkflowRuntimeManifest))
	require.NoError(t, err)
	assert.Equal(t, string(v1alpha1.WorkflowFailed), string(savedAfterReport.ExecutionStatus().Condition()),
		"unactivated placeholder report must preserve the terminal Failed phase")

	rejectingClient.updateFailuresRemaining = 0

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))
	recovered, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, recovered.State)
	assert.Contains(t, string(recovered.WorkflowRuntimeManifest), "ok-pod")
}

func TestRetryRun_CancelDuringActivationPersistsReplacementIdentity(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	originalUID := storedWorkflowUID(t, run)

	workflowClient := client.NewWorkflowClientFake()
	_, err = workflowClient.Create(ctx, util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{Name: "seed-uid"},
	}), v1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, workflowClient.Delete(ctx, "seed-uid", v1.DeleteOptions{}))

	termClient := &terminateAfterActivationWorkflowClient{FakeWorkflowClient: workflowClient}
	manager.execClient = &retryWorkflowExecClient{workflowClient: termClient}
	termClient.onActivated = func() {
		require.NoError(t, manager.TerminateRun(ctx, runDetail.UUID))
	}

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))

	afterRetry, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCancelling, afterRetry.State,
		"concurrent cancellation must be preserved across retry persist")
	replacementUID := storedWorkflowUID(t, afterRetry)
	assert.NotEqual(t, originalUID, replacementUID,
		"verified replacement identity must be persisted even when Canceling")

	live, err := workflowClient.Get(ctx, runDetail.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, replacementUID, live.ExecutionObjectMeta().UID)
	require.NotNil(t, live.(*util.Workflow).Spec.ActiveDeadlineSeconds)
	assert.Equal(t, int64(0), *live.(*util.Workflow).Spec.ActiveDeadlineSeconds)

	// Terminal report of the canceled replacement must finalize. Update the
	// same fake client RetryRun used — syncWorkflowReportWithFakeCluster would
	// write the store's default client, which manager.execClient no longer uses.
	terminal := util.NewWorkflow(live.(*util.Workflow).DeepCopy())
	terminal.Status.Phase = v1alpha1.WorkflowFailed
	terminal.Status.FinishedAt = v1.NewTime(time.Unix(999, 0))
	terminal.Status.Nodes = map[string]v1alpha1.NodeStatus{
		"ok": {ID: "ok", Name: "ok-pod", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded},
	}
	_, err = workflowClient.Update(ctx, terminal, v1.UpdateOptions{})
	require.NoError(t, err)
	liveTerminal, err := workflowClient.Get(ctx, runDetail.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	_, err = manager.ReportWorkflowResource(ctx, liveTerminal)
	require.NoError(t, err)

	finalized, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, finalized.State)
	assert.Equal(t, replacementUID, storedWorkflowUID(t, finalized))
	assert.Contains(t, string(finalized.WorkflowRuntimeManifest), "ok-pod")
}

func TestRetryRun_PreNonceExpiredClaimAdoptsMatchingUID(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	originalUID := storedWorkflowUID(t, run)

	_, _, _, claimGeneration, _, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	require.Equal(t, int64(1), claimGeneration)
	// Simulate a pre-upgrade claim row: generation set, nonce empty, claim aged out.
	_, err = store.DB().Exec(
		`UPDATE run_details SET RetryClaimNonce = '', RetryClaimedAtInSec = 0 WHERE UUID = ?`,
		runDetail.UUID)
	require.NoError(t, err)

	// In-place activation keeps the immutable UID while stamping generation.
	workflowClient := store.ExecClient().Execution(run.Namespace)
	live, err := workflowClient.Get(ctx, runDetail.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, originalUID, live.ExecutionObjectMeta().UID)
	live.SetAnnotations(util.AnnotationKeyRetryGeneration, "1")
	live.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	live.(*util.Workflow).Status.Nodes = map[string]v1alpha1.NodeStatus{
		"inflight": {ID: "inflight", Name: "inflight-pod", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeRunning},
	}
	_, err = workflowClient.Update(ctx, live, v1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))

	adopted, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), adopted.RetryGeneration,
		"pre-nonce claim with matching UID+generation must adopt, not take over")
	assert.Equal(t, model.RuntimeStateRunning, adopted.State)
	assert.Contains(t, string(adopted.WorkflowRuntimeManifest), "inflight-pod",
		"in-flight node from the active pre-nonce retry must survive")
	assert.Equal(t, originalUID, storedWorkflowUID(t, adopted))
}

func TestRetryRun_PreNonceExpiredClaimRefusesTakeoverOnUIDMismatch(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	originalUID := storedWorkflowUID(t, run)

	_, _, _, _, _, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	_, err = store.DB().Exec(
		`UPDATE run_details SET RetryClaimNonce = '', RetryClaimedAtInSec = 0 WHERE UUID = ?`,
		runDetail.UUID)
	require.NoError(t, err)

	// Recreate under the same name with a new UID and generation stamp, leaving
	// the stored row on the old UID (pre-nonce crash before persist).
	workflowClient := store.ExecClient().Execution(run.Namespace)
	require.NoError(t, workflowClient.Delete(ctx, runDetail.K8SName, v1.DeleteOptions{}))
	live := util.NewWorkflow(testWorkflow.DeepCopy())
	live.Name = runDetail.K8SName
	live.Namespace = run.Namespace
	live.Labels = map[string]string{util.LabelKeyWorkflowRunId: runDetail.UUID}
	live.Annotations = map[string]string{util.AnnotationKeyRetryGeneration: "1"}
	live.Status.Phase = v1alpha1.WorkflowRunning
	live.Status.Nodes = map[string]v1alpha1.NodeStatus{
		"inflight": {ID: "inflight", Name: "inflight-pod", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeRunning},
	}
	created, err := workflowClient.Create(ctx, live, v1.CreateOptions{})
	require.NoError(t, err)
	require.NotEqual(t, originalUID, created.ExecutionObjectMeta().UID)

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))

	unchanged, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), unchanged.RetryGeneration)
	assert.Equal(t, model.RuntimeStatePending, unchanged.State)
	assert.Equal(t, originalUID, storedWorkflowUID(t, unchanged))
}

func TestRetryRun_ExpiredClaimOwnedPlaceholderResumesActivation(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	_, _, _, claimGeneration, claimNonce, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	require.Equal(t, int64(1), claimGeneration)
	require.NotEmpty(t, claimNonce)
	_, err := store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, runDetail.UUID)
	require.NoError(t, err)

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	require.Contains(t, string(run.WorkflowRuntimeManifest), "node1")

	suspend := true
	workflowClient := client.NewWorkflowClientFake()
	_, err = workflowClient.Create(ctx, util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      runDetail.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: runDetail.UUID},
			Annotations: map[string]string{
				util.AnnotationKeyRetryPlaceholderClaim: util.RetryPlaceholderClaimValue(runDetail.UUID, 1, claimNonce),
				util.AnnotationKeyRetryClaimNonce:       claimNonce,
			},
		},
		Spec:   v1alpha1.WorkflowSpec{Suspend: &suspend},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowUnknown},
	}), v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))

	adopted, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), adopted.RetryGeneration, "expired-claim resume must not take over to a new generation")
	assert.Equal(t, model.RuntimeStateRunning, adopted.State)
	saved, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(adopted.WorkflowRuntimeManifest))
	require.NoError(t, err)
	if suspend := saved.(*util.Workflow).Spec.Suspend; suspend != nil {
		assert.False(t, *suspend)
	}
	assert.Equal(t, "1", saved.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration])
	live, err := workflowClient.Get(ctx, runDetail.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "1", live.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration])
}

func TestRetryRun_ExpiredClaimOwnedPlaceholder_DeniedAccountDoesNotActivate(t *testing.T) {
	viper.Set(common.AllowedServiceAccountsFlag, "nested-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	ctx := context.Background()
	run, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:  "run1",
		PipelineSpec: pipelineSpecWithTemplateServiceAccount(t, "nested-sa"),
		ExperimentId: experiment.UUID,
	})
	require.NoError(t, err)

	failedWorkflow, err := util.NewWorkflowFromBytesJSON([]byte(run.PipelineRuntimeManifest))
	require.NoError(t, err)
	failedWorkflow.SetLabels(util.LabelKeyWorkflowRunId, run.UUID)
	failedWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	failedWorkflow.Status.Nodes = map[string]v1alpha1.NodeStatus{
		"node1": {Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	}
	syncWorkflowReportWithFakeCluster(t, store, failedWorkflow)
	_, err = manager.ReportWorkflowResource(ctx, failedWorkflow)
	require.NoError(t, err)

	_, _, _, claimGeneration, claimNonce, claimErr := store.RunStore().ClaimRunForRetry(run.UUID, false)
	require.NoError(t, claimErr)
	require.Equal(t, int64(1), claimGeneration)
	require.NotEmpty(t, claimNonce)
	_, err = store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, run.UUID)
	require.NoError(t, err)

	run, err = manager.GetRun(run.UUID)
	require.NoError(t, err)
	suspend := true
	workflowClient := client.NewWorkflowClientFake()
	_, err = workflowClient.Create(ctx, util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Annotations: map[string]string{
				util.AnnotationKeyRetryPlaceholderClaim: util.RetryPlaceholderClaimValue(run.UUID, 1, claimNonce),
				util.AnnotationKeyRetryClaimNonce:       claimNonce,
			},
		},
		Spec:   v1alpha1.WorkflowSpec{Suspend: &suspend},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowUnknown},
	}), v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	manager.subjectAccessReviewClient = client.NewFakeSubjectAccessReviewClientUnauthorized()

	err = manager.RetryRun(multiUserContext(), run.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
	assert.Contains(t, err.Error(), "service account authorization")

	live, getErr := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, getErr)
	require.NotNil(t, live.(*util.Workflow).Spec.Suspend)
	assert.True(t, *live.(*util.Workflow).Spec.Suspend, "denied recovery must not activate the placeholder")
	_, hasGeneration := live.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration]
	assert.False(t, hasGeneration, "denied recovery must not stamp retry-generation")

	unchanged, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.NotEqual(t, model.RuntimeStateRunning, unchanged.State)
}

func TestRetryRun_LegacyMissingStoredUIDUpdatesExistingWorkflow(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	workflowClient := store.ExecClient().Execution(run.Namespace)
	live, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	originalUID := live.ExecutionObjectMeta().UID

	persistLegacyRuntimeManifestWithoutUID(t, store, run, false)
	manager.execClient = &retryWorkflowExecClient{
		workflowClient: &createNameCollisionWorkflowClient{ExecutionInterface: workflowClient},
	}

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))

	retried, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, originalUID, retried.ExecutionObjectMeta().UID)

	updatedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, updatedRun.State)
	assert.Equal(t, originalUID, storedWorkflowUID(t, updatedRun))
}

func TestRetryRun_LegacyMissingStoredUIDAndNamespaceUpdatesExistingWorkflow(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	namespace := run.Namespace
	workflowClient := store.ExecClient().Execution(namespace)
	live, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	originalUID := live.ExecutionObjectMeta().UID

	persistLegacyRuntimeManifestWithoutUID(t, store, run, true)
	manager.execClient = &retryWorkflowExecClient{
		workflowClient: &createNameCollisionWorkflowClient{ExecutionInterface: workflowClient},
	}

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))

	retried, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, originalUID, retried.ExecutionObjectMeta().UID)

	updatedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, updatedRun.State)
	assert.Equal(t, originalUID, storedWorkflowUID(t, updatedRun))
}

func TestRetryRun_OffloadedNodeStatus_Hydrated(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRunOffloaded(t)
	defer store.Close()

	repo := util.NewMemoryOffloadNodeStatusRepo()
	repo.Put(string(testWorkflow.UID), "offload-hash", map[string]v1alpha1.NodeStatus{
		"node1": {Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	})
	util.SetWorkflowHydratorForTest(t, util.NewMemoryWorkflowHydrator(repo))

	err := manager.RetryRun(context.Background(), runDetail.UUID)
	require.NoError(t, err)

	actualRunDetail, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Contains(t, string(actualRunDetail.WorkflowRuntimeManifest), "Running")
	assert.Equal(t, model.RuntimeStateRunning, actualRunDetail.State)
}

func TestRetryRun_OffloadedNodeStatus_RecreateUsesNewUID(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRunOffloaded(t)
	defer store.Close()

	workflowClient := client.NewWorkflowClientFake()
	// Consume the first server-assigned UID ("workflow1") so recreation cannot
	// collide with testWorkflow.UID when the fake assigns workflowN.
	_, err := workflowClient.Create(context.Background(), util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{Name: "seed-uid"},
	}), v1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, workflowClient.Delete(context.Background(), "seed-uid", v1.DeleteOptions{}))
	recordingClient := &recordingCreateWorkflowClient{
		FakeWorkflowClient:      workflowClient,
		serverCreationTimestamp: v1.NewTime(time.Unix(1234, 0)),
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: recordingClient}

	nodes := map[string]v1alpha1.NodeStatus{
		"node1": {ID: "node1", Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	}
	for i := 0; i < 32; i++ {
		name := fmt.Sprintf("retained-%d", i)
		nodes[name] = v1alpha1.NodeStatus{ID: name, Name: name, Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded}
	}
	repo := util.NewMemoryOffloadNodeStatusRepo()
	repo.Put(string(testWorkflow.UID), "offload-hash", nodes)
	util.SetWorkflowHydratorForTest(t, util.NewAlwaysOffloadWorkflowHydrator(repo))

	require.NoError(t, manager.RetryRun(context.Background(), runDetail.UUID))
	require.NotNil(t, recordingClient.createdSpec)
	require.NotNil(t, recordingClient.createdSpec.Spec.Suspend)
	assert.True(t, *recordingClient.createdSpec.Spec.Suspend,
		"the status-free create must remain inert until the retry status is installed")
	assert.Empty(t, recordingClient.createdSpec.Status.Nodes)
	assert.Empty(t, recordingClient.createdSpec.Status.OffloadNodeStatusVersion)
	_, hasRetryGeneration := recordingClient.createdSpec.Annotations[util.AnnotationKeyRetryGeneration]
	assert.False(t, hasRetryGeneration,
		"placeholder must omit retry-generation so create-only failures are not treated as applied")
	retried, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	require.NotEmpty(t, retried.RetryClaimNonce)
	assert.Equal(t, util.RetryPlaceholderClaimValue(runDetail.UUID, 1, retried.RetryClaimNonce),
		recordingClient.createdSpec.Annotations[util.AnnotationKeyRetryPlaceholderClaim],
		"placeholder must carry a claim marker authenticating this retry create")
	assert.Equal(t, retried.RetryClaimNonce,
		recordingClient.createdSpec.Annotations[util.AnnotationKeyRetryClaimNonce])
	assert.True(t, recordingClient.updateSawCreationTimestamp,
		"the activating update must carry the server-assigned creation timestamp")
	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(retried.WorkflowRuntimeManifest))
	require.NoError(t, err)
	workflow := execSpec.(*util.Workflow)
	assert.NotEqual(t, string(testWorkflow.UID), string(workflow.UID))
	assert.NotEmpty(t, workflow.Status.OffloadNodeStatusVersion)
	assert.Empty(t, workflow.Status.Nodes)
	offloaded, err := repo.Get(context.Background(), string(workflow.UID), workflow.Status.OffloadNodeStatusVersion)
	require.NoError(t, err)
	assert.Contains(t, offloaded, "retained-0")
	assert.Contains(t, offloaded, "retained-31")
	assert.NotContains(t, offloaded, "node1")
}

func TestRetryRun_OffloadedNodeStatus_RehydratesAfterUpdateNotFound(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRunOffloaded(t)
	defer store.Close()

	nodes := map[string]v1alpha1.NodeStatus{
		"node1":    {ID: "node1", Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
		"retained": {ID: "retained", Name: "retained", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded},
	}
	repo := util.NewMemoryOffloadNodeStatusRepo()
	repo.Put(string(testWorkflow.UID), "offload-hash", nodes)
	util.SetWorkflowHydratorForTest(t, util.NewAlwaysOffloadWorkflowHydrator(repo))

	workflowClient := client.NewWorkflowClientFake()
	seedRetryWorkflow(t, manager, runDetail.UUID, workflowClient)
	recreatingClient := &deleteOnFirstUpdateWorkflowClient{
		FakeWorkflowClient: workflowClient,
		deleteOnNextUpdate: true,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: recreatingClient}

	require.NoError(t, manager.RetryRun(context.Background(), runDetail.UUID))
	assert.False(t, recreatingClient.deleteOnNextUpdate)

	retried, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(retried.WorkflowRuntimeManifest))
	require.NoError(t, err)
	workflow := execSpec.(*util.Workflow)
	assert.NotEqual(t, string(testWorkflow.UID), string(workflow.UID))
	assert.NotEmpty(t, workflow.Status.OffloadNodeStatusVersion)
	offloaded, err := repo.Get(context.Background(), string(workflow.UID), workflow.Status.OffloadNodeStatusVersion)
	require.NoError(t, err)
	assert.Contains(t, offloaded, "retained")
	assert.NotContains(t, offloaded, "node1")
}

func TestRetryRun_OffloadedNodeStatus_RehydratesAfterConflictWithNewUID(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRunOffloaded(t)
	defer store.Close()

	repo := util.NewMemoryOffloadNodeStatusRepo()
	repo.Put(string(testWorkflow.UID), "offload-hash", map[string]v1alpha1.NodeStatus{
		"node1":    {ID: "node1", Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
		"retained": {ID: "retained", Name: "retained", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeSucceeded},
	})
	util.SetWorkflowHydratorForTest(t, util.NewAlwaysOffloadWorkflowHydrator(repo))

	workflowClient := client.NewWorkflowClientFake()
	seedRetryWorkflow(t, manager, runDetail.UUID, workflowClient)
	replacingClient := &replaceOnFirstUpdateWorkflowClient{
		FakeWorkflowClient:  workflowClient,
		replaceOnNextUpdate: true,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: replacingClient}

	require.NoError(t, manager.RetryRun(context.Background(), runDetail.UUID))
	assert.False(t, replacingClient.replaceOnNextUpdate)

	retried, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(retried.WorkflowRuntimeManifest))
	require.NoError(t, err)
	workflow := execSpec.(*util.Workflow)
	assert.NotEmpty(t, workflow.Status.OffloadNodeStatusVersion)
	assert.Empty(t, workflow.Status.Nodes)
	offloaded, err := repo.Get(context.Background(), string(workflow.UID), workflow.Status.OffloadNodeStatusVersion)
	require.NoError(t, err, "retry status must be saved under the replacement Workflow UID")
	assert.Contains(t, offloaded, "retained")
	assert.NotContains(t, offloaded, "node1")
}

func TestRetryRun_OffloadedNodeStatus_SurvivesWorkflowAndOffloadGC(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	repo := util.NewMemoryOffloadNodeStatusRepo()
	util.SetWorkflowHydratorForTest(t, util.NewMemoryWorkflowHydrator(repo))

	terminalWorkflow := util.NewWorkflow(testWorkflow.DeepCopy())
	terminalWorkflow.SetServiceAccount(runDetail.ServiceAccount)
	terminalWorkflow.SetLabels(util.LabelKeyWorkflowRunId, runDetail.UUID)
	terminalWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	terminalWorkflow.Status.Nodes = nil
	terminalWorkflow.Status.OffloadNodeStatusVersion = "offload-hash"
	syncWorkflowReportWithFakeCluster(t, store, terminalWorkflow)
	repo.Put(string(terminalWorkflow.UID), "offload-hash", map[string]v1alpha1.NodeStatus{
		"node1": {ID: "node1", Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	})

	_, err := manager.ReportWorkflowResource(ctx, terminalWorkflow)
	require.NoError(t, err)
	persistedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Contains(t, string(persistedRun.WorkflowRuntimeManifest), "node1")
	assert.NotContains(t, string(persistedRun.WorkflowRuntimeManifest), "offload-hash")

	workflowClient := store.ExecClient().Execution(terminalWorkflow.ExecutionNamespace())
	require.NoError(t, workflowClient.Delete(ctx, terminalWorkflow.ExecutionName(), v1.DeleteOptions{}))
	require.NoError(t, repo.Delete(ctx, string(terminalWorkflow.UID), "offload-hash"))

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID),
		"retry must use the hydrated terminal manifest after the Workflow and its offload row are gone")
}

func TestReportWorkflowResource_TerminalOffloadedHydrateUnavailableFailsClosed(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	manifestBefore := run.WorkflowRuntimeManifest
	stateBefore := run.State

	util.SetWorkflowHydratorForTest(t, nil)

	terminalWorkflow := util.NewWorkflow(testWorkflow.DeepCopy())
	terminalWorkflow.SetServiceAccount(runDetail.ServiceAccount)
	terminalWorkflow.SetLabels(util.LabelKeyWorkflowRunId, runDetail.UUID)
	terminalWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	terminalWorkflow.Status.Nodes = nil
	terminalWorkflow.Status.OffloadNodeStatusVersion = "offload-hash"
	syncWorkflowReportWithFakeCluster(t, store, terminalWorkflow)

	_, err = manager.ReportWorkflowResource(ctx, terminalWorkflow)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "OffloadNodeStatusVersion")

	unchangedRun, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, stateBefore, unchangedRun.State)
	assert.Equal(t, manifestBefore, unchangedRun.WorkflowRuntimeManifest)
	assert.NotContains(t, string(unchangedRun.WorkflowRuntimeManifest), "offload-hash")
}

func TestReportWorkflowResource_RecurringOffloadedTerminalHydratesBeforePersist(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()

	repo := util.NewMemoryOffloadNodeStatusRepo()
	util.SetWorkflowHydratorForTest(t, util.NewMemoryWorkflowHydrator(repo))

	const runID = "recurring-offloaded-run-id"
	recurringWorkflow := testWorkflow.DeepCopy()
	recurringWorkflow.Name = "recurring-offloaded-workflow"
	recurringWorkflow.Namespace = job.Namespace
	recurringWorkflow.UID = "recurring-offloaded-uid"
	recurringWorkflow.Labels = map[string]string{
		util.LabelKeyWorkflowRunId: runID,
	}
	recurringWorkflow.OwnerReferences = []v1.OwnerReference{{
		APIVersion: "kubeflow.org/v1beta1",
		Kind:       "ScheduledWorkflow",
		Name:       job.K8SName,
		UID:        types.UID(job.UUID),
	}}
	recurringWorkflow.Status = v1alpha1.WorkflowStatus{
		Phase:                    v1alpha1.WorkflowFailed,
		OffloadNodeStatusVersion: "offload-hash",
	}
	workflow := util.NewWorkflow(recurringWorkflow)
	workflow.SetServiceAccount(job.ServiceAccount)
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	repo.Put(string(workflow.UID), "offload-hash", map[string]v1alpha1.NodeStatus{
		"node1": {ID: "node1", Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed},
	})

	_, err := manager.ReportWorkflowResource(ctx, workflow)
	require.NoError(t, err)

	createdRun, err := manager.GetRun(runID)
	require.NoError(t, err)
	assert.Equal(t, job.UUID, createdRun.RecurringRunId)
	assert.Contains(t, string(createdRun.WorkflowRuntimeManifest), "node1")
	assert.NotContains(t, string(createdRun.WorkflowRuntimeManifest), "offload-hash")

	require.NoError(t, store.ExecClient().Execution(job.Namespace).Delete(ctx, workflow.ExecutionName(), v1.DeleteOptions{}))
	require.NoError(t, repo.Delete(ctx, string(workflow.UID), "offload-hash"))

	require.NoError(t, manager.RetryRun(ctx, runID),
		"retry must use the hydrated recurring-run manifest after Workflow and offload GC")
}

func TestReportWorkflowResource_RecurringTerminalHydrateFailDoesNotInsert(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()

	util.SetWorkflowHydratorForTest(t, nil)

	const runID = "recurring-hydrate-fail-run-id"
	recurringWorkflow := testWorkflow.DeepCopy()
	recurringWorkflow.Name = "recurring-hydrate-fail-workflow"
	recurringWorkflow.Namespace = job.Namespace
	recurringWorkflow.UID = "recurring-hydrate-fail-uid"
	recurringWorkflow.Labels = map[string]string{util.LabelKeyWorkflowRunId: runID}
	recurringWorkflow.OwnerReferences = []v1.OwnerReference{{
		APIVersion: "kubeflow.org/v1beta1",
		Kind:       "ScheduledWorkflow",
		Name:       job.K8SName,
		UID:        types.UID(job.UUID),
	}}
	recurringWorkflow.Status = v1alpha1.WorkflowStatus{
		Phase:                    v1alpha1.WorkflowFailed,
		OffloadNodeStatusVersion: "offload-hash",
	}
	workflow := util.NewWorkflow(recurringWorkflow)
	workflow.SetServiceAccount(job.ServiceAccount)
	syncWorkflowReportWithFakeCluster(t, store, workflow)

	_, err := manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "OffloadNodeStatusVersion")

	_, getErr := manager.GetRun(runID)
	require.Error(t, getErr, "hydrate failure must not insert a terminal offload-only recurring run")
}

type concurrentHydrateHookHydrator struct {
	inner interface {
		IsHydrated(*v1alpha1.Workflow) bool
		Hydrate(context.Context, *v1alpha1.Workflow) error
		Dehydrate(context.Context, *v1alpha1.Workflow) error
		HydrateWithNodes(*v1alpha1.Workflow, v1alpha1.Nodes)
	}
	hook func()
}

func (h *concurrentHydrateHookHydrator) IsHydrated(wf *v1alpha1.Workflow) bool {
	return h.inner.IsHydrated(wf)
}
func (h *concurrentHydrateHookHydrator) Hydrate(ctx context.Context, wf *v1alpha1.Workflow) error {
	if h.hook != nil && wf.Status.IsOffloadNodeStatus() {
		h.hook()
	}
	return h.inner.Hydrate(ctx, wf)
}
func (h *concurrentHydrateHookHydrator) Dehydrate(ctx context.Context, wf *v1alpha1.Workflow) error {
	return h.inner.Dehydrate(ctx, wf)
}
func (h *concurrentHydrateHookHydrator) HydrateWithNodes(wf *v1alpha1.Workflow, nodes v1alpha1.Nodes) {
	h.inner.HydrateWithNodes(wf, nodes)
}

func TestReportWorkflowResource_RecurringHydrateCASRejectsStaleOverwrite(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()

	repo := util.NewMemoryOffloadNodeStatusRepo()
	inner := util.NewMemoryWorkflowHydrator(repo)
	const runID = "recurring-cas-run-id"
	hook := &concurrentHydrateHookHydrator{inner: inner}
	util.SetWorkflowHydratorForTest(t, hook)

	recurringWorkflow := testWorkflow.DeepCopy()
	recurringWorkflow.Name = "recurring-cas-workflow"
	recurringWorkflow.Namespace = job.Namespace
	recurringWorkflow.UID = "recurring-cas-uid"
	recurringWorkflow.Labels = map[string]string{util.LabelKeyWorkflowRunId: runID}
	recurringWorkflow.OwnerReferences = []v1.OwnerReference{{
		APIVersion: "kubeflow.org/v1beta1",
		Kind:       "ScheduledWorkflow",
		Name:       job.K8SName,
		UID:        types.UID(job.UUID),
	}}
	recurringWorkflow.Status = v1alpha1.WorkflowStatus{
		Phase:                    v1alpha1.WorkflowFailed,
		OffloadNodeStatusVersion: "offload-hash",
	}
	workflow := util.NewWorkflow(recurringWorkflow)
	workflow.SetServiceAccount(job.ServiceAccount)
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	repo.Put(string(workflow.UID), "offload-hash", map[string]v1alpha1.NodeStatus{
		"node1": {
			ID: "node1", Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed,
			Outputs: &v1alpha1.Outputs{Artifacts: []v1alpha1.Artifact{{Name: "a", Deleted: false}}},
		},
	})

	hook.hook = func() {
		// Concurrent report wins the insert with a newer hydrated snapshot
		// (artifact GC) while this report is still hydrating before CreateRun.
		newer := util.NewWorkflow(workflow.DeepCopy())
		newer.Status.OffloadNodeStatusVersion = ""
		newer.Status.Nodes = map[string]v1alpha1.NodeStatus{
			"node1": {
				ID: "node1", Name: "pod1", Type: v1alpha1.NodeTypePod, Phase: v1alpha1.NodeFailed,
				Outputs: &v1alpha1.Outputs{Artifacts: []v1alpha1.Artifact{{Name: "a", Deleted: true}}},
			},
		}
		_, err := store.RunStore().CreateRun(&model.Run{
			UUID:           runID,
			ExperimentId:   job.ExperimentId,
			RecurringRunId: job.UUID,
			DisplayName:    newer.ExecutionName(),
			K8SName:        newer.ExecutionName(),
			StorageState:   model.StorageStateAvailable,
			Namespace:      job.Namespace,
			RunDetails: model.RunDetails{
				CreatedAtInSec:          time.Now().Unix(),
				FinishedAtInSec:         time.Now().Unix(),
				Conditions:              string(model.RuntimeStateFailed.ToExecutionPhase()),
				State:                   model.RuntimeStateFailed,
				WorkflowRuntimeManifest: model.LargeText(newer.ToStringForStore()),
			},
		})
		require.NoError(t, err)
	}

	_, err := manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "got %v", err)

	persisted, err := manager.GetRun(runID)
	require.NoError(t, err)
	assert.Contains(t, string(persisted.WorkflowRuntimeManifest), `"deleted":true`,
		"concurrent insert must keep the newer snapshot that marked the artifact deleted")
	assert.NotContains(t, string(persisted.WorkflowRuntimeManifest), `"deleted":false`)
}

func TestRetryRun_UpdateAndCreateFailed(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	manager.execClient = client.NewFakeExecClientWithBadWorkflow()
	err := manager.RetryRun(context.Background(), runDetail.UUID)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "error getting workflow")
}

func TestRetryRun_Failed_RunArchived(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	err := manager.ArchiveRun(runDetail.UUID)
	assert.Nil(t, err)
	before, err := manager.GetRun(runDetail.UUID)
	assert.Nil(t, err)

	err = manager.RetryRun(context.Background(), runDetail.UUID)
	assert.NotNil(t, err)
	userError := err.(*util.UserError)
	assert.Equal(t, codes.FailedPrecondition, userError.ExternalStatusCode())
	assert.Equal(t,
		fmt.Sprintf("Failed to retry run %s as it is archived. Unarchive the run first to allow it to be retried", runDetail.UUID),
		userError.ExternalMessage())

	after, err := manager.GetRun(runDetail.UUID)
	assert.Nil(t, err)
	assert.Equal(t, model.StorageStateArchived, after.StorageState.ToV2())
	assert.Equal(t, before.State, after.State)
	assert.Equal(t, before.RetryGeneration, after.RetryGeneration)
	assert.Equal(t, before.RetryClaimedAtInSec, after.RetryClaimedAtInSec)
	assert.Equal(t, before.WorkflowRuntimeManifest, after.WorkflowRuntimeManifest)
}

func TestRetryRun_UnarchivedRunStillRetries(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	err := manager.ArchiveRun(runDetail.UUID)
	assert.Nil(t, err)
	err = manager.UnarchiveRun(runDetail.UUID)
	assert.Nil(t, err)

	err = manager.RetryRun(context.Background(), runDetail.UUID)
	assert.Nil(t, err)
}

// archiveOnClaimRunStore archives the run inside the window RetryRun leaves
// between its GetRun pre-check and the claim taking the row lock, which is what
// ArchiveExpiredRuns does when it commits concurrently.
type archiveOnClaimRunStore struct {
	storage.RunStoreInterface
	runID string
}

func (s *archiveOnClaimRunStore) ClaimRunForRetry(runID string, takeoverExpiredClaim bool) (string, string, int64, int64, string, error) {
	if runID == s.runID {
		if err := s.RunStoreInterface.ArchiveRun(runID); err != nil {
			return "", "", 0, 0, "", err
		}
	}
	return s.RunStoreInterface.ClaimRunForRetry(runID, takeoverExpiredClaim)
}

func TestRetryRun_Failed_RunArchivedDuringClaim(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	manager.runStore = &archiveOnClaimRunStore{RunStoreInterface: manager.runStore, runID: runDetail.UUID}

	err := manager.RetryRun(context.Background(), runDetail.UUID)
	assert.NotNil(t, err)
	userError := err.(*util.UserError)
	assert.Equal(t, codes.FailedPrecondition, userError.ExternalStatusCode())
	assert.Equal(t,
		fmt.Sprintf("Failed to retry run %s as it is archived. Unarchive the run first to allow it to be retried", runDetail.UUID),
		userError.ExternalMessage())

	after, err := manager.GetRun(runDetail.UUID)
	assert.Nil(t, err)
	assert.Equal(t, model.StorageStateArchived, after.StorageState.ToV2())
	assert.Equal(t, model.RuntimeStateFailed, after.State)
	assert.Equal(t, int64(0), after.RetryGeneration)
	assert.Equal(t, int64(0), after.RetryClaimedAtInSec)
}

// The node id in a log request is caller controlled, so a run must not act as
// a namespace selector for arbitrary pods: a pod whose run id label does not
// match the requested run is rejected before any logs are streamed.
func TestReadRunLogFromPod_PodNotFromRun(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	foreignPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name:      "victim-pod",
			Namespace: "ns1",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: "some-other-run"},
		},
	}
	manager.k8sCoreClient = client.NewFakeKubernetesCoreClientWithPod(foreignPod)

	var buf bytes.Buffer
	err := manager.readRunLogFromPod(context.Background(), "run-1", "ns1", "victim-pod", false, &buf)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "does not belong to run")
	assert.Empty(t, buf.String())
}

func TestUnarchiveRun_OK(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRun(t)
	defer store.Close()
	err := manager.UnarchiveRun(runDetail.UUID)
	assert.Nil(t, err)
}

func TestUnarchiveRun_Failed_ExperimentArchived(t *testing.T) {
	store, manager, runDetail := initWithOneTimeRun(t)
	defer store.Close()
	err := manager.ArchiveExperiment(context.Background(), runDetail.ExperimentId)
	assert.Nil(t, err)
	err = manager.UnarchiveRun(runDetail.UUID)
	assert.NotNil(t, err)
	assert.Equal(t, codes.FailedPrecondition, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Unarchive the experiment first to allow")
}

func TestUnarchiveRun_Failed_ResourceNotFound(t *testing.T) {
	store, manager, _ := initWithExperiment(t)
	defer store.Close()
	err := manager.UnarchiveRun(FakeUUIDOne)
	assert.NotNil(t, err)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "not found")
}

// TODO Use table driven to write UT to test CreateJob
func TestCreateJob_ThroughWorkflowSpec(t *testing.T) {
	store, _, job := initWithJob(t)
	defer store.Close()
	expectedJob := &model.Job{
		UUID:           "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "j1",
		K8SName:        "job-",
		Namespace:      "ns1",
		ServiceAccount: "pipeline-runner",
		ExperimentId:   DefaultFakeUUID,
		Enabled:        true,
		CreatedAtInSec: 2,
		UpdatedAtInSec: 2,
		Conditions:     "STATUS_UNSPECIFIED",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
	}
	expectedJob.PipelineSpec.PipelineName = job.PipelineSpec.PipelineName
	assert.YAMLEq(t, string(expectedJob.PipelineSpecManifest), string(job.PipelineSpecManifest))
	expectedJob.PipelineSpecManifest = job.PipelineSpecManifest
	assert.Equal(t, expectedJob.ToV2(), job.ToV2())
}

func TestCreateJob_ThroughWorkflowSpecV2(t *testing.T) {
	store, manager, job := initWithJobV2(t)
	defer store.Close()
	expectedJob := &model.Job{
		UUID:           "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "j1",
		K8SName:        "job-",
		Namespace:      "ns1",
		ServiceAccount: "pipeline-runner",
		Enabled:        true,
		ExperimentId:   DefaultFakeUUID,
		CreatedAtInSec: 2,
		UpdatedAtInSec: 2,
		Conditions:     "STATUS_UNSPECIFIED",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   "{\"text\":\"world\"}",
				PipelineRoot: "job-1-root",
			},
		},
	}
	expectedJob.PipelineSpec.PipelineName = job.PipelineSpec.PipelineName
	assert.YAMLEq(t, string(expectedJob.PipelineSpecManifest), string(job.PipelineSpecManifest))
	expectedJob.PipelineSpecManifest = job.PipelineSpecManifest
	assert.Equal(t, expectedJob.ToV2(), job.ToV2())
	fetchedJob, err := manager.GetJob(job.UUID)
	assert.Nil(t, err)
	assert.Equal(t, expectedJob.ToV2(), fetchedJob.ToV2(), "CreateJob stored invalid data in database")
}

func TestCreateJobDifferentDefaultServiceAccountName_ThroughWorkflowSpecV2(t *testing.T) {
	originalDefaultServiceAccount := viper.Get(common.DefaultPipelineRunnerServiceAccountFlag)

	viper.Set(common.DefaultPipelineRunnerServiceAccountFlag, "my-service-account")
	defer viper.Set(common.DefaultPipelineRunnerServiceAccountFlag, originalDefaultServiceAccount)

	store, manager, job := initWithJobV2(t)
	defer store.Close()
	expectedJob := &model.Job{
		UUID:           "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "j1",
		K8SName:        "job-",
		Namespace:      "ns1",
		ServiceAccount: "my-service-account",
		Enabled:        true,
		ExperimentId:   DefaultFakeUUID,
		CreatedAtInSec: 2,
		UpdatedAtInSec: 2,
		Conditions:     "STATUS_UNSPECIFIED",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   "{\"text\":\"world\"}",
				PipelineRoot: "job-1-root",
			},
		},
	}
	expectedJob.PipelineName = job.PipelineName
	require.Equal(t, expectedJob.ToV2(), job.ToV2())
	fetchedJob, err := manager.GetJob(job.UUID)
	require.Nil(t, err)
	require.Equal(t, expectedJob.ToV2(), fetchedJob.ToV2(), "CreateJob stored invalid data in database")
}

func TestCreateJob_ThroughPipelineID(t *testing.T) {
	store, manager, pipeline, _ := initWithPipeline(t)
	defer store.Close()
	apiExperiment := &model.Experiment{Name: "e1"}
	experiment, _ := manager.CreateExperiment(apiExperiment)
	job := &model.Job{
		DisplayName:  "j1",
		Enabled:      true,
		ExperimentId: experiment.UUID,
		PipelineSpec: model.PipelineSpec{
			PipelineId:    pipeline.UUID,
			RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}

	// Create a new pipeline version with UUID being FakeUUID.
	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))

	// The pipeline specified via pipeline id will be converted to this
	// pipeline's default version, which will be used to create run.
	newJob, err := manager.CreateJob(context.Background(), job)
	expectedJob := &model.Job{
		UUID:        "123e4567-e89b-12d3-a456-426655440000",
		DisplayName: "j1",
		K8SName:     "job-",
		Namespace:   "ns1",
		// Persist the effective account authorized when the follow-latest schedule is created.
		ServiceAccount: "pipeline-runner",
		Enabled:        true,
		CreatedAtInSec: 4,
		UpdatedAtInSec: 4,
		Conditions:     "STATUS_UNSPECIFIED",
		PipelineSpec: model.PipelineSpec{
			PipelineId:    pipeline.UUID,
			RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: experiment.UUID,
	}
	assert.Nil(t, err)
	assert.YAMLEq(t, string(expectedJob.PipelineSpecManifest), string(newJob.PipelineSpecManifest))
	expectedJob.PipelineSpecManifest = newJob.PipelineSpecManifest
	assert.Equal(t, expectedJob.ToV2(), newJob.ToV2())
}

func TestCreateJob_ThroughPipelineVersion(t *testing.T) {
	// Create experiment, pipeline and pipeline version.
	store, manager, experiment, pipeline, _ := initWithExperimentAndPipeline(t)
	defer store.Close()
	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	pv := createPipelineVersion(
		pipeline.UUID,
		"version_for_job",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)
	version, err := manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)

	job := &model.Job{
		DisplayName:  "j1",
		Enabled:      true,
		ExperimentId: experiment.UUID,
		PipelineSpec: model.PipelineSpec{
			PipelineVersionId: version.UUID,
			RuntimeConfig:     model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
	newJob, err := manager.CreateJob(context.Background(), job)
	expectedJob := &model.Job{
		UUID:           "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "j1",
		K8SName:        "job-",
		Namespace:      "ns1",
		ServiceAccount: "pipeline-runner",
		Enabled:        true,
		CreatedAtInSec: 5,
		UpdatedAtInSec: 5,
		Conditions:     "STATUS_UNSPECIFIED",
		ExperimentId:   experiment.UUID,
		PipelineSpec: model.PipelineSpec{
			PipelineId:           version.PipelineId,
			PipelineName:         version.Name,
			PipelineVersionId:    version.UUID,
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
	assert.Nil(t, err)
	assert.YAMLEq(t, string(expectedJob.PipelineSpecManifest), string(newJob.PipelineSpecManifest))
	expectedJob.PipelineSpecManifest = newJob.PipelineSpecManifest
	assert.Equal(t, expectedJob.ToV2(), newJob.ToV2())
}

func TestCreateJob_ThroughPipelineIdAndPipelineVersion(t *testing.T) {
	// Create experiment, pipeline and pipeline version.
	store, manager, experiment, pipeline, _ := initWithExperimentAndPipeline(t)
	defer store.Close()
	pipelineStore, ok := store.pipelineStore.(*storage.PipelineStore)
	assert.True(t, ok)
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(FakeUUIDOne, nil))
	pv := createPipelineVersion(
		pipeline.UUID,
		"version_for_job",
		"",
		"",
		v2SpecHelloWorld,
		"",
		"",
	)
	version, err := manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)

	job := &model.Job{
		DisplayName:  "j1",
		Enabled:      true,
		ExperimentId: experiment.UUID,

		PipelineSpec: model.PipelineSpec{
			PipelineId:        pipeline.UUID,
			RuntimeConfig:     model.RuntimeConfig{Parameters: `{"text":"world"}`},
			PipelineVersionId: version.UUID,
		},
	}
	newJob, err := manager.CreateJob(context.Background(), job)
	expectedJob := &model.Job{
		UUID:           "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "j1",
		K8SName:        "job-",
		Namespace:      "ns1",
		ServiceAccount: "pipeline-runner",
		Enabled:        true,
		CreatedAtInSec: 5,
		UpdatedAtInSec: 5,
		Conditions:     "STATUS_UNSPECIFIED",
		ExperimentId:   experiment.UUID,

		PipelineSpec: model.PipelineSpec{
			PipelineName:         version.Name,
			PipelineId:           pipeline.UUID,
			PipelineVersionId:    version.UUID,
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
	assert.Nil(t, err)
	assert.YAMLEq(t, string(expectedJob.PipelineSpecManifest), string(newJob.PipelineSpecManifest))
	expectedJob.PipelineSpecManifest = newJob.PipelineSpecManifest
	assert.Equal(t, expectedJob.ToV2(), newJob.ToV2())
}

func TestCreateJob_EmptyPipelineSpec(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	job := &model.Job{
		DisplayName:  "pp 1",
		Enabled:      true,
		ExperimentId: experimentID,
		PipelineSpec: model.PipelineSpec{
			RuntimeConfig: model.RuntimeConfig{Parameters: `{"param2":"world"}`},
		},
	}
	_, err := manager.CreateJob(context.Background(), job)
	assert.NotNil(t, err)
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	assert.Contains(t, errMsg, "Cannot create a job with an empty pipeline ID")
}

func TestCreateJob_InvalidWorkflowSpec(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	job := &model.Job{
		K8SName:      "pp 1",
		ExperimentId: experimentID,
		Enabled:      true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText("I am invalid"),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"param2":"world"}`},
		},
	}
	_, err := manager.CreateJob(context.Background(), job)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "unknown template format")
}

func TestCreateJob_NullWorkflowSpec(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	job := &model.Job{
		K8SName:      "pp 1",
		ExperimentId: experimentID,
		Enabled:      true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText("null"), // this situation occurs for real when the manifest file disappears from object store in some way due to retention policy or manual deletion.
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"param2":"world"}`},
		},
	}
	_, err := manager.CreateJob(context.Background(), job)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "unknown template format")
}

func TestCreateJob_ExtraInputParameterError(t *testing.T) {
	store, manager, p, _ := initWithPipeline(t)
	defer store.Close()
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	job := &model.Job{
		K8SName:      "pp 1",
		ExperimentId: experimentID,
		Enabled:      true,
		PipelineSpec: model.PipelineSpec{
			PipelineId:    p.UUID,
			RuntimeConfig: model.RuntimeConfig{Parameters: `{"param2":"world"}`},
		},
	}
	_, err := manager.CreateJob(context.Background(), job)
	assert.NotNil(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "parameter(s) provided are not required by pipeline: param2")
}

func TestCreateJob_FailedToCreateScheduleWorkflow(t *testing.T) {
	store, manager, p, _ := initWithPipeline(t)
	defer store.Close()
	manager.swfClient = client.NewFakeSwfClientWithBadWorkflow()
	experimentID, _ := manager.CreateDefaultExperiment(context.Background(), "")
	job := &model.Job{
		K8SName:      "pp1",
		ExperimentId: experimentID,
		Enabled:      true,
		PipelineSpec: model.PipelineSpec{PipelineId: p.UUID},
	}
	_, err := manager.CreateJob(context.Background(), job)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Failed to create a recurring run during scheduling a workflow")
}

func TestEnableJob(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	manager.ChangeJobMode(context.Background(), job.UUID, false)
	job, err := manager.GetJob(job.UUID)
	expectedJob := &model.Job{
		UUID:           "123e4567-e89b-12d3-a456-426655440000",
		DisplayName:    "j1",
		K8SName:        "job-",
		Namespace:      "ns1",
		ServiceAccount: "pipeline-runner",
		Enabled:        false,
		CreatedAtInSec: 2,
		UpdatedAtInSec: 3,
		Conditions:     "STATUS_UNSPECIFIED",
		ExperimentId:   DefaultFakeUUID,
		PipelineSpec: model.PipelineSpec{
			PipelineId:           job.PipelineSpec.PipelineId,
			PipelineName:         job.PipelineSpec.PipelineName,
			PipelineVersionId:    job.PipelineSpec.PipelineVersionId,
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
	}
	assert.Nil(t, err)
	assert.Equal(t, expectedJob.ToV2(), job.ToV2())
}

func TestEnableJob_ReauthorizesEmbeddedWorkflowServiceAccounts(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "nested-sa")
	t.Cleanup(func() {
		viper.Set(common.MultiUserMode, "false")
		viper.Set(common.AllowedServiceAccountsFlag, "")
	})

	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	job, err := manager.CreateJob(context.Background(), &model.Job{
		DisplayName:  "j1",
		Enabled:      false,
		ExperimentId: experiment.UUID,
		PipelineSpec: pipelineSpecWithTemplateServiceAccount(t, "nested-sa"),
	})
	require.NoError(t, err)

	patchCounter := &patchCountingSwfClient{SwfClientInterface: manager.swfClient}
	manager.swfClient = patchCounter
	manager.subjectAccessReviewClient = client.NewFakeSubjectAccessReviewClientUnauthorized()
	viper.Set(common.MultiUserMode, "true")

	err = manager.ChangeJobMode(multiUserContext(), job.UUID, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
	assert.Zero(t, patchCounter.patchCalls, "the ScheduledWorkflow must not be enabled when authorization fails")
	storedJob, getErr := manager.GetJob(job.UUID)
	require.NoError(t, getErr)
	assert.False(t, storedJob.Enabled)
}

func TestEnableJob_JobNotExist(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	err := manager.ChangeJobMode(context.Background(), "1", false)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Job 1 not found")
}

func TestEnableJob_CustomResourceFailure(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	manager.swfClient = client.NewFakeSwfClientWithBadWorkflow()
	err := manager.ChangeJobMode(context.Background(), job.UUID, true)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Check if the scheduled workflow exists")
}

func TestEnableJob_CustomResourceNotFound(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	// The swf CR can be missing when user reinstalled KFP using existing DB data.
	// Explicitly delete it to simulate the situation.
	manager.getScheduledWorkflowClient(job.Namespace).Delete(context.Background(), job.K8SName, &v1.DeleteOptions{})
	// When swf CR is missing, enabling the job needs to fail.
	err := manager.ChangeJobMode(context.Background(), job.UUID, true)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Check if the scheduled workflow exists")
	assert.Contains(t, err.Error(), "not found")
}

func TestDisableJob_CustomResourceNotFound(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	require.Equal(t, job.Enabled, true)

	// The swf CR can be missing when user reinstalled KFP using existing DB data.
	// Explicitly delete it to simulate the situation.
	manager.getScheduledWorkflowClient(job.Namespace).Delete(context.Background(), job.K8SName, &v1.DeleteOptions{})
	err := manager.ChangeJobMode(context.Background(), job.UUID, false)
	require.Nil(t, err, "Disabling the job should succeed even when the custom resource is missing")
	job, err = manager.GetJob(job.UUID)
	require.Nil(t, err)
	require.Equal(t, job.Enabled, false)
}

func TestArchiveExperiment_CustomResourceNotFound(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()

	// The swf CR can be missing when user reinstalled KFP using existing DB data.
	// Explicitly delete it to simulate the situation.
	manager.getScheduledWorkflowClient(job.Namespace).Delete(context.Background(), job.K8SName, &v1.DeleteOptions{})
	err := manager.ArchiveExperiment(context.Background(), job.ExperimentId)
	require.Nil(t, err, "Archiving the experiment should succeed even when a job's custom resource is missing")
	experiment, err := manager.GetExperiment(job.ExperimentId)
	require.Nil(t, err)
	require.Equal(t, model.StorageStateArchived, experiment.StorageState)
	job, err = manager.GetJob(job.UUID)
	require.Nil(t, err)
	require.Equal(t, job.Enabled, false)
}

func TestEnableJob_DbFailure(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	store.DB().Close()
	err := manager.ChangeJobMode(context.Background(), job.UUID, false)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "database is closed")
}

func TestDeleteJob(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	err := manager.DeleteJob(context.Background(), job.UUID, apiv2.DeletePropagationPolicy_DELETE_PROPAGATION_POLICY_UNSPECIFIED)
	assert.Nil(t, err)

	_, err = manager.GetJob(job.UUID)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), fmt.Sprintf("Job %v not found", job.UUID))
}

func TestDeleteJob_WithForegroundPolicy(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	err := manager.DeleteJob(context.Background(), job.UUID, apiv2.DeletePropagationPolicy_FOREGROUND)
	assert.Nil(t, err)

	_, err = manager.GetJob(job.UUID)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), fmt.Sprintf("Job %v not found", job.UUID))
}

func TestDeleteJob_WithBackgroundPolicy(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	err := manager.DeleteJob(context.Background(), job.UUID, apiv2.DeletePropagationPolicy_BACKGROUND)
	assert.Nil(t, err)

	_, err = manager.GetJob(job.UUID)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), fmt.Sprintf("Job %v not found", job.UUID))
}

func TestDeleteJob_WithOrphanPolicy(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	err := manager.DeleteJob(context.Background(), job.UUID, apiv2.DeletePropagationPolicy_ORPHAN)
	assert.Nil(t, err)

	_, err = manager.GetJob(job.UUID)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), fmt.Sprintf("Job %v not found", job.UUID))
}

func TestDeleteJob_JobNotExist(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	err := manager.DeleteJob(context.Background(), "1", apiv2.DeletePropagationPolicy_DELETE_PROPAGATION_POLICY_UNSPECIFIED)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Job 1 not found")
}

func TestDeleteJob_CustomResourceFailure(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()

	manager.swfClient = client.NewFakeSwfClientWithBadWorkflow()
	err := manager.DeleteJob(context.Background(), job.UUID, apiv2.DeletePropagationPolicy_DELETE_PROPAGATION_POLICY_UNSPECIFIED)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Check if the scheduled workflow exists")
}

func TestDeleteJob_CustomResourceNotFound(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	// The swf CR can be missing when user reinstalled KFP using existing DB data.
	// Explicitly delete it to simulate the situation.
	manager.getScheduledWorkflowClient(job.Namespace).Delete(context.Background(), job.K8SName, &v1.DeleteOptions{})

	// Now deleting job should still succeed when the swf CR is already deleted.
	err := manager.DeleteJob(context.Background(), job.UUID, apiv2.DeletePropagationPolicy_DELETE_PROPAGATION_POLICY_UNSPECIFIED)
	assert.Nil(t, err)

	// And verify Job has been deleted from DB too.
	_, err = manager.GetJob(job.UUID)
	require.NotNil(t, err)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), fmt.Sprintf("Job %v not found", job.UUID))
}

func TestDeleteJob_DbFailure(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()

	store.DB().Close()
	err := manager.DeleteJob(context.Background(), job.UUID, apiv2.DeletePropagationPolicy_DELETE_PROPAGATION_POLICY_UNSPECIFIED)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "database is closed")
}

func TestReportWorkflowResource_ScheduledWorkflowIDEmpty_Success(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	expectedExperimentUUID := run.ExperimentId
	defer store.Close()
	// report workflow
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Namespace: "ns1",
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	assert.Nil(t, err)
	run, err = manager.GetRun(run.UUID)
	assert.Nil(t, err)
	expectedRun := &model.Run{
		UUID:           "123e4567-e89b-12d3-a456-426655440000",
		ExperimentId:   expectedExperimentUUID,
		DisplayName:    "run1",
		K8SName:        "hello-world-0",
		Namespace:      "ns1",
		ServiceAccount: "pipeline-runner",
		StorageState:   model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:   2,
			ScheduledAtInSec: 2,
			Conditions:       "Running",
			StateHistory: []*model.RuntimeStatus{
				{
					UpdateTimeInSec: 3,
					State:           model.RuntimeStatePending,
				},
				{
					UpdateTimeInSec: 4,
					State:           model.RuntimeStateRunning,
				},
			},
		},
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	}
	expectedRun.PipelineSpec.PipelineName = run.PipelineSpec.PipelineName
	expectedRun.RunDetails.WorkflowRuntimeManifest = run.RunDetails.WorkflowRuntimeManifest
	expectedRun.PipelineRuntimeManifest = run.PipelineRuntimeManifest
	assert.Equal(t, expectedRun.ToV2(), run.ToV2())
}

func TestReportWorkflowResource_PersistsLifecycleMessage(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "executor-pod",
		Uid:  "uid-1",
		Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)
	task, err := store.TaskStore().CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          run.UUID,
		Name:             "train",
		DisplayName:      "train",
		Type:             model.TaskType(apiv2.PipelineTask_RUNTIME),
		State:            model.TaskStatus(apiv2.PipelineTask_RUNNING),
		Fingerprint:      "fp-train",
		Pods:             pods,
		TypeAttrs:        model.JSONData{},
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
	})
	require.NoError(t, err)

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta: v1.TypeMeta{APIVersion: "argoproj.io/v1alpha1", Kind: "Workflow"},
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			UID:       types.UID(run.UUID),
			Namespace: "ns1",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Annotations: map[string]string{
				"workflows.argoproj.io/pod-name-format": "v1",
			},
		},
		Status: v1alpha1.WorkflowStatus{
			Phase: v1alpha1.WorkflowRunning,
			Nodes: map[string]v1alpha1.NodeStatus{
				"executor-pod": {
					ID:          "executor-pod",
					Name:        "executor-pod",
					DisplayName: "train",
					Phase:       v1alpha1.NodePending,
					Message:     `Back-off pulling image "ghcr.io/example/missing:v1"`,
				},
			},
		},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)

	got, err := manager.GetTask(task.UUID)
	require.NoError(t, err)
	require.NotNil(t, got.LifecycleMessage)
	assert.Equal(t, model.LargeText(`Back-off pulling image "ghcr.io/example/missing:v1"`), *got.LifecycleMessage)
	require.NotNil(t, got.LifecycleCategory)
	assert.Equal(t, string(util.FailureCategoryImagePull), *got.LifecycleCategory)

	workflow.Status.Nodes["executor-pod"] = v1alpha1.NodeStatus{
		ID:          "executor-pod",
		Name:        "executor-pod",
		DisplayName: "train",
		Phase:       v1alpha1.NodeRunning,
		Message:     "ContainerCreating: Container is creating",
	}
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)
	got, err = manager.GetTask(task.UUID)
	require.NoError(t, err)
	assert.Nil(t, got.LifecycleMessage, "lifecycle message should be cleared after transient startup message")
	assert.Nil(t, got.LifecycleCategory, "lifecycle category should be cleared with the message")
}

type runStoreWithBeforeWorkflowUpdateHook struct {
	storage.RunStoreInterface
	beforeUpdate func()
}

func (s *runStoreWithBeforeWorkflowUpdateHook) UpdateRunFromWorkflow(
	run *model.Run,
	expectedState model.RuntimeState,
	expectedWorkflowRuntimeManifest model.LargeText,
	expectedPipelineRuntimeManifest model.LargeText,
) (bool, error) {
	if s.beforeUpdate != nil {
		beforeUpdate := s.beforeUpdate
		s.beforeUpdate = nil
		beforeUpdate()
	}
	return s.RunStoreInterface.UpdateRunFromWorkflow(
		run,
		expectedState,
		expectedWorkflowRuntimeManifest,
		expectedPipelineRuntimeManifest,
	)
}

// assertStateHistoryEndsWithSingleCancel checks that termination appended one
// CANCELING entry and nothing else changed the history.
func assertStateHistoryEndsWithSingleCancel(t *testing.T, before, after []*model.RuntimeStatus) {
	t.Helper()
	require.Len(t, after, len(before)+1)
	assert.Equal(t, before, after[:len(before)])
	assert.Equal(t, model.RuntimeStateCancelling, after[len(before)].State)
}

func TestReportWorkflowResource_DoesNotOverwriteConcurrentTermination(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	liveWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	liveWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	liveWorkflow, err = store.ExecClient().Execution(run.Namespace).Update(
		ctx, liveWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)

	beforeTermination, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	runStore := manager.runStore.(*storage.RunStore)
	manager.runStore = &runStoreWithBeforeWorkflowUpdateHook{
		RunStoreInterface: runStore,
		beforeUpdate: func() {
			require.NoError(t, runStore.TerminateRun(run.UUID))
		},
	}

	_, err = manager.ReportWorkflowResource(ctx, liveWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))
	assert.Contains(t, err.Error(), "stored run changed concurrently")

	persistedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCancelling, persistedRun.State)
	assert.Equal(t, "Terminating", persistedRun.Conditions)
	assert.Equal(t, beforeTermination.WorkflowRuntimeManifest, persistedRun.WorkflowRuntimeManifest)
	assertStateHistoryEndsWithSingleCancel(t, beforeTermination.StateHistory, persistedRun.StateHistory)

	isTerminated, err := store.ExecClientFake.IsTerminatedInNamespace(run.Namespace, run.K8SName)
	require.NoError(t, err)
	assert.True(t, isTerminated, "a rejected report re-terminates the Workflow of a canceling run")
	require.NoError(t, manager.TerminateRun(ctx, run.UUID))
}

func TestTerminateRun_RetryPatchesWorkflowOfUnpatchedCancelingRun(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	require.NoError(t, manager.runStore.TerminateRun(run.UUID))
	live, err := store.ExecClientFake.Execution(run.Namespace).Get(context.Background(), run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.False(t, live.IsTerminating())

	require.NoError(t, manager.TerminateRun(context.Background(), run.UUID))

	isTerminated, err := store.ExecClientFake.IsTerminatedInNamespace(run.Namespace, run.K8SName)
	require.NoError(t, err)
	assert.True(t, isTerminated, "a repeated TerminateRun patches a Workflow the first attempt missed")
}

func TestReportWorkflowResource_DoesNotOverwriteExistingCancellation(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	liveWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	liveWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	liveWorkflow, err = store.ExecClient().Execution(run.Namespace).Update(
		ctx, liveWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)

	beforeTermination, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	require.NoError(t, manager.runStore.TerminateRun(run.UUID))

	_, err = manager.ReportWorkflowResource(ctx, liveWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))
	assert.Contains(t, err.Error(), "stored run changed concurrently")

	persistedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCancelling, persistedRun.State)
	assert.Equal(t, "Terminating", persistedRun.Conditions)
	assert.Equal(t, beforeTermination.WorkflowRuntimeManifest, persistedRun.WorkflowRuntimeManifest)
	assertStateHistoryEndsWithSingleCancel(t, beforeTermination.StateHistory, persistedRun.StateHistory)
	isTerminated, err := store.ExecClientFake.IsTerminatedInNamespace(run.Namespace, run.K8SName)
	require.NoError(t, err)
	assert.True(t, isTerminated, "a stale RUNNING report re-terminates the canceling run's Workflow")
}

func TestReportWorkflowResource_CancelingRunWithUnpatchedWorkflowIsReterminated(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	workflowClient := store.ExecClientFake.Execution("ns1")
	require.NoError(t, manager.runStore.TerminateRun(run.UUID))
	live, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, live.ExecutionObjectMeta().UID)
	assert.Equal(t, storedWorkflowUID(t, run), live.ExecutionObjectMeta().UID)
	require.NotEmpty(t, live.Version())
	require.False(t, live.IsTerminating())
	_, err = manager.ReportWorkflowResource(ctx, util.NewWorkflow(live.(*util.Workflow).DeepCopy()))
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))
	after, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, after.IsTerminating(), "report path should re-issue the termination patch")
}

// setWorkflowPhase stores phase on the run's live Workflow, as Argo does.
func setWorkflowPhase(t *testing.T, store *FakeClientManager, run *model.Run, phase v1alpha1.WorkflowPhase) util.ExecutionSpec {
	t.Helper()
	ctx := context.Background()
	workflowClient := store.ExecClient().Execution(run.Namespace)
	live, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	workflow := live.(*util.Workflow)
	workflow.Status.Phase = phase
	if phase == v1alpha1.WorkflowFailed {
		workflow.Status.FinishedAt = v1.Now()
	}
	updated, err := workflowClient.Update(ctx, workflow, v1.UpdateOptions{})
	require.NoError(t, err)
	return updated
}

func runtimeStates(history []*model.RuntimeStatus) []model.RuntimeState {
	states := make([]model.RuntimeState, 0, len(history))
	for _, status := range history {
		states = append(states, status.State)
	}
	return states
}

func TestReportWorkflowResource_ReterminatedRunEndsLikeANormalCancel(t *testing.T) {
	ctx := context.Background()

	// A normal cancel: TerminateRun commits CANCELING and patches the Workflow.
	normalStore, normalManager, normalRun := initWithOneTimeRun(t)
	defer normalStore.Close()
	setWorkflowPhase(t, normalStore, normalRun, v1alpha1.WorkflowRunning)
	require.NoError(t, normalManager.TerminateRun(ctx, normalRun.UUID))
	_, err := normalManager.ReportWorkflowResource(ctx, setWorkflowPhase(t, normalStore, normalRun, v1alpha1.WorkflowFailed))
	require.NoError(t, err)
	normalFinal, err := normalManager.GetRun(normalRun.UUID)
	require.NoError(t, err)

	// A crash after CANCELING was committed but before the Workflow was patched.
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	running := setWorkflowPhase(t, store, run, v1alpha1.WorkflowRunning)
	require.NoError(t, manager.runStore.TerminateRun(run.UUID))
	_, err = manager.ReportWorkflowResource(ctx, running)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))
	isTerminated, err := store.ExecClientFake.IsTerminatedInNamespace(run.Namespace, run.K8SName)
	require.NoError(t, err)
	require.True(t, isTerminated, "the running report re-terminates the Workflow")
	_, err = manager.ReportWorkflowResource(ctx, setWorkflowPhase(t, store, run, v1alpha1.WorkflowFailed))
	require.NoError(t, err)
	final, err := manager.GetRun(run.UUID)
	require.NoError(t, err)

	assert.Equal(t, normalFinal.State, final.State, "a re-terminated run ends in the same state as a normal cancel")
	assert.Equal(t, runtimeStates(normalFinal.StateHistory), runtimeStates(final.StateHistory))
}

func TestReportWorkflowResource_LostReterminateResponseIsNotRepatched(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()
	setWorkflowPhase(t, store, run, v1alpha1.WorkflowRunning)
	rec := &recordingWorkflowClient{
		ExecutionInterface: store.ExecClientFake.Execution(run.Namespace),
		lostResponse:       fmt.Errorf("connection reset after the patch was applied"),
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: rec}
	require.NoError(t, manager.runStore.TerminateRun(run.UUID))

	live, err := rec.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	_, err = manager.ReportWorkflowResource(ctx, live)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))

	// The patch was applied even though its response was lost, so the next
	// report sees a terminating Workflow, agrees with CANCELING and succeeds.
	live, err = rec.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.True(t, live.IsTerminating())
	_, err = manager.ReportWorkflowResource(ctx, live)
	require.NoError(t, err)

	assert.Equal(t, 1, rec.patchCalls, "an applied patch is not sent again")
	persistedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCancelling, persistedRun.State)
	isTerminated, err := store.ExecClientFake.IsTerminatedInNamespace(run.Namespace, run.K8SName)
	require.NoError(t, err)
	assert.True(t, isTerminated)
}

type recordingWorkflowClient struct {
	util.ExecutionInterface
	patchCalls  int
	lastPatch   []byte
	beforePatch func()
	// beforeEveryPatch runs before every patch, after beforePatch.
	beforeEveryPatch func()
	getError         error
	// lostResponse is returned once after a patch was applied, like a
	// response lost after the API server committed it.
	lostResponse error
}

func (c *recordingWorkflowClient) Get(ctx context.Context, name string, opts v1.GetOptions) (util.ExecutionSpec, error) {
	if c.getError != nil {
		return nil, c.getError
	}
	return c.ExecutionInterface.Get(ctx, name, opts)
}

func (c *recordingWorkflowClient) Patch(ctx context.Context, name string, pt types.PatchType, data []byte, opts v1.PatchOptions, subresources ...string) (util.ExecutionSpec, error) {
	c.patchCalls++
	c.lastPatch = append([]byte(nil), data...)
	if hook := c.beforePatch; hook != nil {
		c.beforePatch = nil
		hook()
	}
	if c.beforeEveryPatch != nil {
		c.beforeEveryPatch()
	}
	patched, err := c.ExecutionInterface.Patch(ctx, name, pt, data, opts, subresources...)
	if err == nil && c.lostResponse != nil {
		err, c.lostResponse = c.lostResponse, nil
		return nil, err
	}
	return patched, err
}

func TestReterminateCancelingWorkflow(t *testing.T) {
	ctx := context.Background()
	zero := int64(0)
	mutateLive := func(t *testing.T, base util.ExecutionInterface, name string, mutate func(*util.Workflow)) {
		t.Helper()
		cur, err := base.Get(ctx, name, v1.GetOptions{})
		require.NoError(t, err)
		wf := util.NewWorkflow(cur.(*util.Workflow).DeepCopy())
		mutate(wf)
		_, err = base.Update(ctx, wf, v1.UpdateOptions{})
		require.NoError(t, err)
	}
	type prepareFn func(t *testing.T, base util.ExecutionInterface, rec *recordingWorkflowClient, run *model.Run, id *storedWorkflowIdentity)
	cases := []struct {
		name          string
		prepare       prepareFn
		wantPatches   int
		wantApplied   bool // workflow is terminating at the end
		wantNotFound  bool
		wantLastPatch bool // the last patch is the merge patch built from the read workflow
	}{
		{name: "patches a canceling run with matching identity", wantPatches: 1, wantApplied: true, wantLastPatch: true},
		{name: "empty stored UID", wantPatches: 0,
			prepare: func(t *testing.T, _ util.ExecutionInterface, _ *recordingWorkflowClient, _ *model.Run, id *storedWorkflowIdentity) {
				id.uid = ""
			}},
		{name: "different stored UID with same name and namespace", wantPatches: 0,
			prepare: func(t *testing.T, _ util.ExecutionInterface, _ *recordingWorkflowClient, _ *model.Run, id *storedWorkflowIdentity) {
				id.uid = "other-uid"
			}},
		{name: "empty stored name and namespace fall back to the report", wantPatches: 1, wantApplied: true,
			prepare: func(t *testing.T, _ util.ExecutionInterface, _ *recordingWorkflowClient, _ *model.Run, id *storedWorkflowIdentity) {
				id.name, id.namespace = "", ""
			}},
		{name: "fallback does not bypass the UID check", wantPatches: 0,
			prepare: func(t *testing.T, _ util.ExecutionInterface, _ *recordingWorkflowClient, _ *model.Run, id *storedWorkflowIdentity) {
				id.name, id.namespace, id.uid = "", "", "other-uid"
			}},
		{name: "run not canceling", wantPatches: 0,
			prepare: func(t *testing.T, _ util.ExecutionInterface, _ *recordingWorkflowClient, run *model.Run, _ *storedWorkflowIdentity) {
				run.State = model.RuntimeStateRunning
			}},
		{
			name:        "missing generation annotation on positive generation",
			wantPatches: 0,
			prepare: func(
				t *testing.T,
				base util.ExecutionInterface,
				_ *recordingWorkflowClient,
				run *model.Run,
				_ *storedWorkflowIdentity,
			) {
				run.RetryGeneration = 1
				mutateLive(t, base, run.K8SName, func(wf *util.Workflow) {
					delete(
						wf.ExecutionObjectMeta().Annotations,
						util.AnnotationKeyRetryGeneration,
					)
				})
			},
		},
		{
			name:        "different retry generation",
			wantPatches: 0,
			prepare: func(
				t *testing.T,
				base util.ExecutionInterface,
				_ *recordingWorkflowClient,
				run *model.Run,
				_ *storedWorkflowIdentity,
			) {
				run.RetryGeneration = 1
				mutateLive(t, base, run.K8SName, func(wf *util.Workflow) {
					if wf.ExecutionObjectMeta().Annotations == nil {
						wf.ExecutionObjectMeta().Annotations = map[string]string{}
					}
					wf.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration] = "2"
				})
			},
		},
		{name: "missing generation annotation at generation 0 keeps legacy termination", wantPatches: 1, wantApplied: true,
			prepare: func(t *testing.T, base util.ExecutionInterface, _ *recordingWorkflowClient, run *model.Run, _ *storedWorkflowIdentity) {
				run.RetryGeneration = 0
				mutateLive(t, base, run.K8SName, func(wf *util.Workflow) {
					delete(wf.ExecutionObjectMeta().Annotations, util.AnnotationKeyRetryGeneration)
				})
			}},
		{name: "malformed generation annotation at generation 0", wantPatches: 0,
			prepare: func(t *testing.T, base util.ExecutionInterface, _ *recordingWorkflowClient, run *model.Run, _ *storedWorkflowIdentity) {
				run.RetryGeneration = 0
				mutateLive(t, base, run.K8SName, func(wf *util.Workflow) { wf.SetAnnotations(util.AnnotationKeyRetryGeneration, "invalid") })
			}},
		{name: "already terminating", wantPatches: 0, wantApplied: true,
			prepare: func(t *testing.T, base util.ExecutionInterface, _ *recordingWorkflowClient, run *model.Run, _ *storedWorkflowIdentity) {
				mutateLive(t, base, run.K8SName, func(wf *util.Workflow) { wf.Spec.ActiveDeadlineSeconds = &zero })
			}},
		{name: "final state", wantPatches: 0,
			prepare: func(t *testing.T, base util.ExecutionInterface, _ *recordingWorkflowClient, run *model.Run, _ *storedWorkflowIdentity) {
				mutateLive(t, base, run.K8SName, func(wf *util.Workflow) { wf.Status.Phase = v1alpha1.WorkflowSucceeded })
			}},
		{name: "workflow not found", wantPatches: 0, wantNotFound: true,
			prepare: func(t *testing.T, base util.ExecutionInterface, _ *recordingWorkflowClient, run *model.Run, _ *storedWorkflowIdentity) {
				require.NoError(t, base.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
			}},
		{name: "transient get error", wantPatches: 0,
			prepare: func(t *testing.T, _ util.ExecutionInterface, rec *recordingWorkflowClient, _ *model.Run, _ *storedWorkflowIdentity) {
				rec.getError = errors.New("boom")
			}},
		{name: "a conflicting status update is retried with the new resourceVersion", wantPatches: 2, wantApplied: true,
			prepare: func(t *testing.T, base util.ExecutionInterface, rec *recordingWorkflowClient, run *model.Run, _ *storedWorkflowIdentity) {
				rec.beforePatch = func() {
					mutateLive(t, base, run.K8SName, func(wf *util.Workflow) { wf.SetAnnotations("test/touched", "1") })
				}
			}},
		{name: "repeated conflicts stop after the attempt limit", wantPatches: reterminateConflictAttempts, wantApplied: false,
			prepare: func(t *testing.T, base util.ExecutionInterface, rec *recordingWorkflowClient, run *model.Run, _ *storedWorkflowIdentity) {
				rec.beforeEveryPatch = func() {
					mutateLive(t, base, run.K8SName, func(wf *util.Workflow) { wf.SetAnnotations("test/touched", wf.Version()) })
				}
			}},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			store, manager, run := initWithOneTimeRun(t)
			defer store.Close()
			base := store.ExecClientFake.Execution("ns1")
			rec := &recordingWorkflowClient{ExecutionInterface: base}
			manager.execClient = &retryWorkflowExecClient{workflowClient: rec}

			live, err := base.Get(ctx, run.K8SName, v1.GetOptions{})
			require.NoError(t, err)
			versionAtRead := live.Version()
			reported := util.NewWorkflow(live.(*util.Workflow).DeepCopy())
			identity, err := manager.storedWorkflowIdentityForRun(run)
			require.NoError(t, err)
			require.NotEmpty(t, identity.uid, "fixture must have a stored UID")
			run.State = model.RuntimeStateCancelling

			if c.prepare != nil {
				c.prepare(t, base, rec, run, &identity)
			}
			manager.reterminateCancelingWorkflow(ctx, run, identity, reported)

			assert.Equal(t, c.wantPatches, rec.patchCalls)

			after, getErr := base.Get(ctx, run.K8SName, v1.GetOptions{})
			if c.wantNotFound {
				require.Error(t, getErr)
				require.True(t, apierrors.IsNotFound(getErr))
			} else {
				require.NoError(t, getErr)
				assert.Equal(t, c.wantApplied, after.IsTerminating())
			}
			if c.wantLastPatch {
				assert.JSONEq(t, fmt.Sprintf(
					`{"metadata":{"uid":%q,"resourceVersion":%q},"spec":{"activeDeadlineSeconds":0}}`,
					identity.uid, versionAtRead), string(rec.lastPatch))
			}
		})
	}
}

func TestReportWorkflowResource_UsesLiveWorkflowState(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	liveWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	liveWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	_, err = store.ExecClient().Execution(run.Namespace).Update(
		ctx, liveWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)

	forgedReport := util.NewWorkflow(liveWorkflow.(*util.Workflow).DeepCopy())
	forgedReport.Status.Phase = v1alpha1.WorkflowFailed
	_, err = manager.ReportWorkflowResource(ctx, forgedReport)
	require.NoError(t, err)

	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, updatedRun.State,
		"request-controlled status must not override the live Workflow")
}

func TestReportWorkflowResource_AdoptsLegacyEmptyWorkflowName(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	_, err := store.DB().Exec(`UPDATE run_details SET Name = '' WHERE UUID = ?`, run.UUID)
	require.NoError(t, err)
	liveWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	liveWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	_, err = store.ExecClient().Execution(run.Namespace).Update(
		ctx, liveWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, liveWorkflow)
	require.NoError(t, err)
	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, run.K8SName, updatedRun.K8SName)
}

func TestReportWorkflowResource_RepairsDivergentWorkflowName(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	_, err := store.DB().Exec(`UPDATE run_details SET Name = ? WHERE UUID = ?`, "stale-workflow-name", run.UUID)
	require.NoError(t, err)
	liveWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	liveWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	liveWorkflow, err = store.ExecClient().Execution(run.Namespace).Update(
		ctx, liveWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, liveWorkflow)
	require.NoError(t, err)
	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, run.K8SName, updatedRun.K8SName)
	assert.Equal(t, model.RuntimeStateRunning, updatedRun.State)
}

func TestReportWorkflowResource_NamespaceMismatch_Rejected(t *testing.T) {
	store, manager, exp := initWithExperiment(t)
	defer store.Close()
	apiRun := &model.Run{
		DisplayName: "run1",
		Namespace:   "ns1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: exp.UUID,
	}
	run, err := manager.CreateRun(context.Background(), apiRun)
	assert.Nil(t, err)
	// The run must have a namespace for the cross-namespace guard to apply.
	run, err = manager.GetRun(run.UUID)
	assert.Nil(t, err)
	assert.NotEmpty(t, run.Namespace)
	runBeforeReport := run.ToV2()

	// A workflow reported from a different namespace must not be allowed to
	// overwrite this run, even though it carries the run's ID label.
	spoofed := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name: run.K8SName,
			UID:  types.UID(run.UUID),
			Labels: map[string]string{
				util.LabelKeyWorkflowRunId:               run.UUID,
				util.LabelKeyWorkflowPersistedFinalState: "true",
			},
			Namespace: "attacker-ns",
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	_, err = manager.ReportWorkflowResource(context.Background(), spoofed)
	assert.NotNil(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Equal(t, "Failed to report workflow: reported namespace does not match owning resource", err.(*util.UserError).ExternalMessage())
	assert.NotContains(t, err.Error(), run.Namespace)
	runAfterReport, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, runBeforeReport, runAfterReport.ToV2())

	// A workflow reported from the run's own namespace still succeeds.
	legit := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Namespace: run.Namespace,
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	syncWorkflowReportWithFakeCluster(t, store, legit)
	_, err = manager.ReportWorkflowResource(context.Background(), legit)
	assert.Nil(t, err)
}

func TestReportWorkflowResource_PersistedRunNamespaceInMultiUserMode(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	experiment, err := manager.GetExperiment(run.ExperimentId)
	require.NoError(t, err)
	assert.Equal(t, experiment.Namespace, run.Namespace)
	persistedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, experiment.Namespace, persistedRun.Namespace)
	require.Equal(t, "ns1", experiment.Namespace)
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	spoofed := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Namespace: "attacker-ns",
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})

	_, err = manager.ReportWorkflowResource(context.Background(), spoofed)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Equal(t, "Failed to report workflow: reported namespace does not match owning resource", err.(*util.UserError).ExternalMessage())
	assert.NotContains(t, err.Error(), "ns1")

	legitimate := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: experiment.Namespace,
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	syncWorkflowReportWithFakeCluster(t, store, legitimate)
	_, err = manager.ReportWorkflowResource(context.Background(), legitimate)
	require.NoError(t, err)
}

func TestReportWorkflowResource_NoNamespaceRunUsesStoredWorkflowNamespaceInSingleUserMode(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	// Simulate a legacy row which used the namespace sentinel before the
	// Kubernetes execution namespace was persisted on runs.
	_, err := store.DB().Exec(`UPDATE run_details SET Namespace = ? WHERE UUID = ?`, model.NoNamespace, run.UUID)
	require.NoError(t, err)
	_, err = store.DB().Exec(
		`DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = ? AND ReferenceType = ?`,
		run.UUID,
		model.RunResourceType,
		model.NamespaceResourceType,
	)
	require.NoError(t, err)
	// The API server may have moved since this legacy workflow was submitted.
	// The created runtime manifest remains the authoritative mapping and avoids
	// both stranding the run and accepting a replacement in another namespace.
	previousPodNamespace := viper.GetString(common.PodNamespace)
	viper.Set(common.PodNamespace, "new-api-server-namespace")
	t.Cleanup(func() { viper.Set(common.PodNamespace, previousPodNamespace) })

	workflow, err := store.ExecClient().Execution(run.Namespace).Get(
		context.Background(), run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	workflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	workflow, err = store.ExecClient().Execution(run.Namespace).Update(
		context.Background(), workflow, v1.UpdateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)
	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, run.Namespace, updatedRun.Namespace)
}

func TestReportWorkflowResource_NoNamespaceRunAdoptsMissingStoredUID(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()
	liveWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)

	legacyManifest := util.NewWorkflow(liveWorkflow.(*util.Workflow).DeepCopy())
	legacyManifest.UID = ""
	legacyManifest.Namespace = ""
	_, err = store.DB().Exec(
		`UPDATE run_details SET Namespace = ?, WorkflowRuntimeManifest = ? WHERE UUID = ?`,
		model.NoNamespace, legacyManifest.ToStringForStore(), run.UUID)
	require.NoError(t, err)
	_, err = store.DB().Exec(
		`DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = ? AND ReferenceType = ?`,
		run.UUID,
		model.RunResourceType,
		model.NamespaceResourceType,
	)
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, liveWorkflow)
	require.NoError(t, err)
	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, run.Namespace, updatedRun.Namespace)
	assert.Equal(t, liveWorkflow.ExecutionObjectMeta().UID, storedWorkflowUID(t, updatedRun))
}

func TestReportWorkflowResource_RefreshesIdentityCacheAfterAnotherReplicaRepairsLegacyRun(t *testing.T) {
	store, firstManager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()
	secondManager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	liveWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)

	legacyManifest := util.NewWorkflow(liveWorkflow.(*util.Workflow).DeepCopy())
	legacyManifest.UID = ""
	legacyManifest.Namespace = ""
	_, err = store.DB().Exec(
		`UPDATE run_details SET Namespace = ?, WorkflowRuntimeManifest = ? WHERE UUID = ?`,
		model.NoNamespace, legacyManifest.ToStringForStore(), run.UUID)
	require.NoError(t, err)
	_, err = store.DB().Exec(
		`DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = ? AND ReferenceType = ?`,
		run.UUID,
		model.RunResourceType,
		model.NamespaceResourceType,
	)
	require.NoError(t, err)

	legacyRun, err := firstManager.GetRun(run.UUID)
	require.NoError(t, err)
	legacyIdentity, err := firstManager.storedWorkflowIdentityForRun(legacyRun)
	require.NoError(t, err)
	require.Empty(t, legacyIdentity.uid)

	_, err = secondManager.ReportWorkflowResource(ctx, liveWorkflow)
	require.NoError(t, err, "a second replica should repair the persisted workflow identity")
	repairedRun, err := firstManager.GetRun(run.UUID)
	require.NoError(t, err)
	require.Equal(t, run.Namespace, repairedRun.Namespace)
	require.Equal(t, liveWorkflow.ExecutionObjectMeta().UID, storedWorkflowUID(t, repairedRun))

	_, err = firstManager.ReportWorkflowResource(ctx, liveWorkflow)
	require.NoError(t, err, "the first replica must refresh its cache from the repaired manifest")
	refreshedIdentity, found := firstManager.storedWorkflowIdentities.load(run.UUID)
	require.True(t, found)
	assert.Equal(t, liveWorkflow.ExecutionObjectMeta().UID, refreshedIdentity.uid)
	assert.NotEqual(t, legacyIdentity.manifestDigest, refreshedIdentity.manifestDigest)
}

func TestReportWorkflowResource_RejectsStaleLegacyIdentityAfterConcurrentRepair(t *testing.T) {
	store, staleManager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()
	repairManager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	workflowClient := store.ExecClient().Execution(run.Namespace)
	original, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)

	legacyManifest := util.NewWorkflow(original.(*util.Workflow).DeepCopy())
	legacyManifest.UID = ""
	legacyManifest.Namespace = ""
	_, err = store.DB().Exec(
		`UPDATE run_details SET Namespace = ?, WorkflowRuntimeManifest = ? WHERE UUID = ?`,
		model.NoNamespace, legacyManifest.ToStringForStore(), run.UUID)
	require.NoError(t, err)
	_, err = store.DB().Exec(
		`DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = ? AND ReferenceType = ?`,
		run.UUID,
		model.RunResourceType,
		model.NamespaceResourceType,
	)
	require.NoError(t, err)

	staleRun, err := staleManager.GetRun(run.UUID)
	require.NoError(t, err)
	require.Empty(t, storedWorkflowUID(t, staleRun))

	_, err = repairManager.ReportWorkflowResource(ctx, original)
	require.NoError(t, err)
	repairedRun, err := staleManager.GetRun(run.UUID)
	require.NoError(t, err)
	originalUID := original.ExecutionObjectMeta().UID
	require.Equal(t, originalUID, storedWorkflowUID(t, repairedRun))
	repairedIdentity, err := staleManager.storedWorkflowIdentityForRun(repairedRun)
	require.NoError(t, err)
	require.Equal(t, originalUID, repairedIdentity.uid)

	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	replacement, err := workflowClient.Create(ctx, util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	}), v1.CreateOptions{})
	require.NoError(t, err)
	require.NotEqual(t, originalUID, replacement.ExecutionObjectMeta().UID)

	_, err = staleManager.ReportWorkflowResourceWithRun(ctx, replacement, staleRun)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "got %v", err)
	afterConflict, err := staleManager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, originalUID, storedWorkflowUID(t, afterConflict))
	refreshedIdentity, found := staleManager.storedWorkflowIdentities.load(run.UUID)
	require.True(t, found)
	assert.Equal(t, originalUID, refreshedIdentity.uid)

	_, err = staleManager.ReportWorkflowResource(ctx, replacement)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), "got %v", err)
	unchangedRun, err := staleManager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, originalUID, storedWorkflowUID(t, unchangedRun))
}

func TestReportWorkflowResource_RefreshesIdentityCacheAfterOrdinaryUpdate(t *testing.T) {
	store, manager, run := initWithOneTimeRunV2(t)
	defer store.Close()
	ctx := context.Background()
	workflowClient := store.ExecClient().Execution(run.Namespace)
	liveWorkflow, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)

	storedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	require.Empty(t, storedRun.WorkflowRuntimeManifest)
	require.NotEmpty(t, storedRun.PipelineRuntimeManifest)
	initialIdentity, err := manager.storedWorkflowIdentityForRun(storedRun)
	require.NoError(t, err)

	if liveWorkflow.ExecutionObjectMeta().Annotations == nil {
		liveWorkflow.ExecutionObjectMeta().Annotations = map[string]string{}
	}
	liveWorkflow.ExecutionObjectMeta().Annotations["cache-refresh"] = "ordinary-report"
	liveWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	updatedWorkflow, err := workflowClient.Update(ctx, liveWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)
	_, err = manager.ReportWorkflowResource(ctx, updatedWorkflow)
	require.NoError(t, err)

	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	require.NotEmpty(t, updatedRun.WorkflowRuntimeManifest)
	updatedIdentity, found := manager.storedWorkflowIdentities.load(run.UUID)
	require.True(t, found)
	assert.Equal(t, sha256.Sum256([]byte(updatedRun.WorkflowRuntimeManifest)), updatedIdentity.manifestDigest)
	assert.NotEqual(t, initialIdentity.manifestDigest, updatedIdentity.manifestDigest)
	assert.Equal(t, updatedWorkflow.ExecutionName(), updatedIdentity.name)
	assert.Equal(t, updatedWorkflow.ExecutionNamespace(), updatedIdentity.namespace)
	assert.Equal(t, updatedWorkflow.ExecutionObjectMeta().UID, updatedIdentity.uid)
	assert.Equal(t, updatedRun.RetryGeneration, updatedIdentity.retryGeneration)
}

func TestReportWorkflowResource_RejectsStaleReportAfterRunIDRecreation(t *testing.T) {
	store, manager, originalRun := initWithOneTimeRunV2(t)
	defer store.Close()
	ctx := context.Background()
	workflowClient := store.ExecClient().Execution(originalRun.Namespace)
	originalLiveWorkflow, err := workflowClient.Get(ctx, originalRun.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	staleReport := util.NewWorkflow(originalLiveWorkflow.(*util.Workflow).DeepCopy())
	if staleReport.Labels == nil {
		staleReport.Labels = map[string]string{}
	}
	staleReport.Labels[util.LabelKeyWorkflowPersistedFinalState] = "true"
	staleReport.Status.Phase = v1alpha1.WorkflowSucceeded
	staleReport.Status.FinishedAt = v1.NewTime(time.Unix(123, 0))

	staleRun, err := manager.GetRun(originalRun.UUID)
	require.NoError(t, err)
	require.Empty(t, staleRun.WorkflowRuntimeManifest)
	require.NotEmpty(t, staleRun.PipelineRuntimeManifest)
	require.NoError(t, manager.DeleteRun(ctx, originalRun.UUID))

	replacementRun, err := manager.CreateRun(ctx, &model.Run{
		UUID:         originalRun.UUID,
		DisplayName:  originalRun.DisplayName,
		ExperimentId: originalRun.ExperimentId,
		Namespace:    originalRun.Namespace,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig: model.RuntimeConfig{
				Parameters: "{\"text\":\"world\"}",
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, replacementRun.WorkflowRuntimeManifest)
	require.NotEmpty(t, replacementRun.PipelineRuntimeManifest)
	require.NotEqual(t, staleRun.PipelineRuntimeManifest, replacementRun.PipelineRuntimeManifest)
	require.NotEqual(t, storedWorkflowUID(t, staleRun), storedWorkflowUID(t, replacementRun))
	replacementBeforeReport, err := manager.GetRun(replacementRun.UUID)
	require.NoError(t, err)
	replacementLiveWorkflow, err := workflowClient.Get(ctx, replacementRun.K8SName, v1.GetOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResourceWithRun(ctx, staleReport, staleRun)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "got %v", err)

	replacementAfterReport, err := manager.GetRun(replacementRun.UUID)
	require.NoError(t, err)
	assert.Equal(t, replacementBeforeReport, replacementAfterReport)
	stillLive, err := workflowClient.Get(ctx, replacementRun.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, replacementLiveWorkflow.ExecutionObjectMeta().UID, stillLive.ExecutionObjectMeta().UID)
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowDeleteCountInNamespace(
		replacementRun.Namespace,
		replacementRun.K8SName,
	))
}

func TestReportWorkflowResource_NoNamespaceRunRejectsSameNameReplacementUID(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()
	_, err := store.DB().Exec(`UPDATE run_details SET Namespace = ? WHERE UUID = ?`, model.NoNamespace, run.UUID)
	require.NoError(t, err)
	_, err = store.DB().Exec(
		`DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = ? AND ReferenceType = ?`,
		run.UUID,
		model.RunResourceType,
		model.NamespaceResourceType,
	)
	require.NoError(t, err)

	workflowClient := store.ExecClient().Execution(run.Namespace)
	original, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	replacement, err := workflowClient.Create(ctx, util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	}), v1.CreateOptions{})
	require.NoError(t, err)
	require.NotEqual(t, original.ExecutionObjectMeta().UID, replacement.ExecutionObjectMeta().UID)

	_, err = manager.ReportWorkflowResource(ctx, replacement)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Equal(t, "Failed to report workflow: reported identity does not match the stored workflow", err.(*util.UserError).ExternalMessage())
}

func TestReportWorkflowResource_NoNamespaceRunRejectsDifferentWorkflowNamespace(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	_, err := store.DB().Exec(`UPDATE run_details SET Namespace = ? WHERE UUID = ?`, model.NoNamespace, run.UUID)
	require.NoError(t, err)
	_, err = store.DB().Exec(
		`DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = ? AND ReferenceType = ?`,
		run.UUID,
		model.RunResourceType,
		model.NamespaceResourceType,
	)
	require.NoError(t, err)

	replacement := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "replacement-namespace",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	syncWorkflowReportWithFakeCluster(t, store, replacement)

	_, err = manager.ReportWorkflowResource(context.Background(), replacement)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Equal(t, "Failed to report workflow: reported namespace does not match owning resource", err.(*util.UserError).ExternalMessage())
}

func TestGetNamespaceFromRunID_PrefersPersistedRunNamespace(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	_, err := store.DB().Exec(`UPDATE run_details SET Namespace = ? WHERE UUID = ?`, "run-namespace", run.UUID)
	require.NoError(t, err)
	_, err = store.DB().Exec(
		`DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = ? AND ReferenceType = ?`,
		run.UUID,
		model.RunResourceType,
		model.NamespaceResourceType,
	)
	require.NoError(t, err)

	namespace, err := manager.getNamespaceFromRunId(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, "run-namespace", namespace)
}

func TestValidateWorkflowReportNamespace_EmptyNamespaceFailsPermanently(t *testing.T) {
	manager := &ResourceManager{}
	err := manager.validateWorkflowReportNamespace("recurring run", "job-id", "", "attacker-ns", "workflow")
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Equal(t, "Failed to report workflow: owning namespace cannot be determined", err.(*util.UserError).ExternalMessage())
}

func TestResolveWorkflowReportNamespace_MultiUserEmptyExperimentIsRetryable(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })
	store, manager, _ := initWithExperiment(t)
	defer store.Close()

	_, err := manager.resolveWorkflowReportNamespace("run", "run-id", "", "", "attacker-ns")
	require.Error(t, err)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.Error(), "Failed to determine namespace")

	_, err = manager.resolveWorkflowReportNamespace("run", "run-id", "", "missing-experiment", "attacker-ns")
	require.Error(t, err)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
}

func TestReportWorkflowResource_LegacyVersionOnlyJob_ResolvesParentPipeline(t *testing.T) {
	store, manager, exp, pipeline, version := initWithExperimentAndPipeline(t)
	defer store.Close()

	job, err := manager.CreateJob(context.Background(), &model.Job{
		DisplayName:  "legacy-job",
		Enabled:      true,
		ExperimentId: exp.UUID,
		PipelineSpec: model.PipelineSpec{PipelineVersionId: version.UUID},
	})
	require.NoError(t, err)

	// Legacy shape: no PipelineId column, and no reference for scanRows to use.
	_, err = store.DB().Exec(`UPDATE jobs SET PipelineId = '' WHERE UUID = ?`, job.UUID)
	require.NoError(t, err)
	_, err = store.DB().Exec(
		`DELETE FROM resource_references WHERE ResourceUUID = ? AND ReferenceType = ?`,
		job.UUID, model.PipelineResourceType)
	require.NoError(t, err)
	stored, err := manager.GetJob(job.UUID)
	require.NoError(t, err)
	require.Empty(t, stored.PipelineId, "the job must start in the legacy shape")

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "LEGACY_JOB_RUN",
			Namespace: job.Namespace,
			UID:       "LEGACY_JOB_RUN",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: "LEGACY_JOB_RUN"},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       job.K8SName,
				UID:        types.UID(job.UUID),
			}},
			CreationTimestamp: v1.NewTime(time.Unix(11, 0).UTC()),
		},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)

	run, err := manager.GetRun("LEGACY_JOB_RUN")
	require.NoError(t, err)
	assert.Equal(t, pipeline.UUID, run.PipelineId,
		"a run created from a version-only legacy job must carry the parent pipeline, "+
			"otherwise pipeline_id EQUALS parent omits it")
}

func TestReportWorkflowResource_ScheduledWorkflowIDNotEmpty_Success(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()

	// report workflow
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: job.Namespace,
			UID:       "WORKFLOW_1",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: "WORKFLOW_1"},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       job.K8SName,
				UID:        types.UID(job.UUID),
			}},
			CreationTimestamp: v1.NewTime(time.Unix(11, 0).UTC()),
		},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	assert.Nil(t, err)

	runDetail, err := manager.GetRun("WORKFLOW_1")
	assert.Nil(t, err)

	expectedRunDetail := &model.Run{
		UUID:           "WORKFLOW_1",
		ExperimentId:   job.ExperimentId,
		DisplayName:    "MY_NAME",
		StorageState:   model.StorageStateAvailable,
		K8SName:        "MY_NAME",
		Namespace:      job.Namespace,
		RecurringRunId: job.UUID,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: job.PipelineSpecManifest,
			PipelineId:           job.PipelineId,
			PipelineName:         job.PipelineName,
			PipelineVersionId:    job.PipelineVersionId,
		},
		RunDetails: model.RunDetails{
			WorkflowRuntimeManifest: model.LargeText(workflow.ToStringForStore()),
			CreatedAtInSec:          11,
			ScheduledAtInSec:        11,
			FinishedAtInSec:         0,
			Conditions:              "Unknown",
			State:                   model.RuntimeStateUnspecified,
			StateHistory: []*model.RuntimeStatus{
				{
					UpdateTimeInSec: 3,
					State:           model.RuntimeStateUnspecified,
				},
			},
		},
	}
	assert.Equal(t, expectedRunDetail.ToV2(), runDetail.ToV2())
}

func TestReportWorkflowResource_RecurringRunObservesReportGap(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	manager.options.CollectMetrics = true
	sampleCount := func() uint64 {
		metric := &dto.Metric{}
		require.NoError(t, recurringPipelineRunReportGap.Write(metric))
		return metric.GetHistogram().GetSampleCount()
	}
	newRecurringWorkflow := func(id string, startedAt v1.Time) *util.Workflow {
		return util.NewWorkflow(&v1alpha1.Workflow{
			ObjectMeta: v1.ObjectMeta{
				Name:      id,
				Namespace: job.Namespace,
				UID:       types.UID(id),
				Labels:    map[string]string{util.LabelKeyWorkflowRunId: id},
				OwnerReferences: []v1.OwnerReference{{
					APIVersion: "kubeflow.org/v1beta1",
					Kind:       "ScheduledWorkflow",
					Name:       job.K8SName,
					UID:        types.UID(job.UUID),
				}},
			},
			Status: v1alpha1.WorkflowStatus{StartedAt: startedAt},
		})
	}
	before := sampleCount()

	started := newRecurringWorkflow("started-workflow", v1.NewTime(time.Now().Add(-time.Minute)))
	syncWorkflowReportWithFakeCluster(t, store, started)
	_, err := manager.ReportWorkflowResource(context.Background(), started)
	require.NoError(t, err)
	assert.Equal(t, before+1, sampleCount())

	notStarted := newRecurringWorkflow("not-started-workflow", v1.Time{})
	syncWorkflowReportWithFakeCluster(t, store, notStarted)
	_, err = manager.ReportWorkflowResource(context.Background(), notStarted)
	require.NoError(t, err)
	assert.Equal(t, before+1, sampleCount(), "a workflow without a start time must not be observed")
}

func TestReportWorkflowResource_ScheduledWorkflowNamespaceMismatch_Rejected(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "spoofed-run",
			Namespace: "attacker-ns",
			UID:       "spoofed-run-id",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: "spoofed-run-id"},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       "spoofed-schedule",
				UID:        types.UID(job.UUID),
			}},
		},
	})

	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Equal(t, "Failed to report workflow: reported namespace does not match owning resource", err.(*util.UserError).ExternalMessage())
	assert.NotContains(t, err.Error(), job.Namespace)
	_, err = manager.GetRun("spoofed-run-id")
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
}

func TestReportWorkflowResource_ExistingRunNameMismatchDoesNotDeleteWorkflow(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()
	workflowNamespace := run.Namespace
	if manager.IsEmptyNamespace(workflowNamespace) {
		workflowNamespace = common.GetPodNamespace()
	}

	decoy := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "same-namespace-decoy",
			Namespace: workflowNamespace,
			UID:       "same-namespace-decoy-id",
			Labels: map[string]string{
				util.LabelKeyWorkflowRunId:               run.UUID,
				util.LabelKeyWorkflowPersistedFinalState: "true",
			},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	_, err := store.ExecClient().Execution(workflowNamespace).Create(ctx, decoy, v1.CreateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, decoy)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Equal(t, "Failed to report workflow: reported name does not match owning run", err.(*util.UserError).ExternalMessage())
	_, err = store.ExecClient().Execution(workflowNamespace).Get(ctx, decoy.ExecutionName(), v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowDeleteCountInNamespace(workflowNamespace, decoy.ExecutionName()))
}

func TestReportWorkflowResource_DuplicateRecurringRunOwnershipMismatchRejected(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	store.runStore = &duplicateRecurringRunStore{
		RunStoreInterface: store.runStore,
		firstGet:          true,
		existingRun: &model.Run{
			UUID:           "shared-run-id",
			ExperimentId:   "other-experiment",
			RecurringRunId: "other-recurring-run",
			K8SName:        "other-workflow",
			Namespace:      "other-namespace",
		},
	}
	manager.runStore = store.runStore

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "legitimate-workflow",
			Namespace: job.Namespace,
			UID:       "shared-run-id",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: "shared-run-id"},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       job.K8SName,
				UID:        types.UID(job.UUID),
			}},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)

	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.Error(t, err)
	// Concurrent CreateRun returns the existing row; retry rather than validating
	// ownership against the winner from this older report.
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable),
		"expected Unavailable, got: %v", err)
}

func TestReportWorkflowResource_DuplicateRecurringRunIdentityMismatchRejected(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()

	storedWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "legitimate-workflow",
			Namespace: job.Namespace,
			UID:       "persisted-workflow-uid",
		},
	})
	store.runStore = &duplicateRecurringRunStore{
		RunStoreInterface: store.runStore,
		firstGet:          true,
		existingRun: &model.Run{
			UUID:           "shared-run-id",
			ExperimentId:   job.ExperimentId,
			RecurringRunId: job.UUID,
			K8SName:        storedWorkflow.ExecutionName(),
			Namespace:      job.Namespace,
			RunDetails: model.RunDetails{
				WorkflowRuntimeManifest: model.LargeText(storedWorkflow.ToStringForStore()),
			},
		},
	}
	manager.runStore = store.runStore

	replacement := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      storedWorkflow.ExecutionName(),
			Namespace: job.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: "shared-run-id"},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       job.K8SName,
				UID:        types.UID(job.UUID),
			}},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	syncWorkflowReportWithFakeCluster(t, store, replacement)
	require.NotEqual(t, storedWorkflow.ExecutionObjectMeta().UID, replacement.ExecutionObjectMeta().UID)

	_, err := manager.ReportWorkflowResource(ctx, replacement)
	require.Error(t, err)
	// Concurrent CreateRun returns the existing row; the reporter must not
	// authorize this older snapshot against that winner (Unavailable retry).
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable),
		"expected Unavailable, got: %v", err)
	_, getErr := store.ExecClient().Execution(job.Namespace).Get(ctx, replacement.ExecutionName(), v1.GetOptions{})
	require.NoError(t, getErr, "identity rejection must not delete the replacement workflow")
}

func TestReportWorkflowResource_ExistingRecurringRunOwnershipMismatchRejected(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	store.runStore = &duplicateRecurringRunStore{
		RunStoreInterface: store.runStore,
		existingRun: &model.Run{
			UUID:           "shared-run-id",
			ExperimentId:   job.ExperimentId,
			RecurringRunId: "other-recurring-run",
			K8SName:        "legitimate-workflow",
			Namespace:      job.Namespace,
		},
	}
	manager.runStore = store.runStore

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "legitimate-workflow",
			Namespace: job.Namespace,
			UID:       "shared-run-id",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: "shared-run-id"},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       job.K8SName,
				UID:        types.UID(job.UUID),
			}},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})

	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Equal(t, "Failed to report workflow: reported owner does not match owning run", err.(*util.UserError).ExternalMessage())
}

func TestReportWorkflowResource_OrphanedRecurringWorkflowSucceeds(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:    "orphaned-recurring-workflow",
		ExperimentId:   job.ExperimentId,
		RecurringRunId: job.UUID,
		Namespace:      job.Namespace,
		PipelineSpec:   job.PipelineSpec,
	})
	require.NoError(t, err)
	require.NoError(t, manager.DeleteJob(ctx, job.UUID, apiv2.DeletePropagationPolicy_ORPHAN))

	orphanedWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	orphanedWorkflow.ExecutionObjectMeta().OwnerReferences = nil
	orphanedWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowSucceeded
	_, err = store.ExecClient().Execution(run.Namespace).Update(
		ctx, orphanedWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, orphanedWorkflow)
	require.NoError(t, err)
	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateSucceeded, updatedRun.State)
}

func TestReportWorkflowResource_MissingRecurringOwnerWithExistingJobIsPermanent(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()
	manager.options.CollectMetrics = true

	run, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:    "owner-stripped-recurring-workflow",
		ExperimentId:   job.ExperimentId,
		RecurringRunId: job.UUID,
		Namespace:      job.Namespace,
		PipelineSpec:   job.PipelineSpec,
	})
	require.NoError(t, err)

	workflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	workflow.ExecutionObjectMeta().OwnerReferences = nil
	workflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowSucceeded
	workflow, err = store.ExecClient().Execution(run.Namespace).Update(
		ctx, workflow, v1.UpdateOptions{})
	require.NoError(t, err)

	rejectionCounter := workflowReportRejectedCounter.WithLabelValues(workflowReportRejectionIdentityMismatch)
	metric := &dto.Metric{}
	require.NoError(t, rejectionCounter.Write(metric))
	rejectionsBefore := metric.GetCounter().GetValue()

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), "got %v", err)
	assert.Contains(t, err.Error(), "recurring-run owner is missing")

	metric.Reset()
	require.NoError(t, rejectionCounter.Write(metric))
	assert.Equal(t, rejectionsBefore+1, metric.GetCounter().GetValue())
}

func TestReportWorkflowResource_ExistingRunRejectsSameNameReplacementUID(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()
	originalManifest := run.WorkflowRuntimeManifest
	originalUID := storedWorkflowUID(t, run)

	require.NoError(t, store.ExecClient().Execution(run.Namespace).Delete(
		ctx, run.K8SName, v1.DeleteOptions{}))
	replacement := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			UID:       "same-name-replacement-uid",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	_, err := store.ExecClient().Execution(run.Namespace).Create(
		ctx, replacement, v1.CreateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, replacement)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument))
	assert.Contains(t, err.Error(), "reported identity does not match the stored workflow")

	unchangedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, originalManifest, unchangedRun.WorkflowRuntimeManifest)
	assert.Equal(t, originalUID, storedWorkflowUID(t, unchangedRun))
	assert.NotEqual(t, replacement.ExecutionObjectMeta().UID, storedWorkflowUID(t, unchangedRun))
}

func TestReportWorkflowResource_AdoptsRecreatedWorkflowForActiveRetryClaim(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	originalUID := storedWorkflowUID(t, run)
	_, _, _, claimGeneration, claimNonce, err := store.RunStore().ClaimRunForRetry(run.UUID, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), claimGeneration)
	require.NotEmpty(t, claimNonce)

	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.WorkflowRuntimeManifest))
	require.NoError(t, err)
	require.NoError(t, execSpec.Decompress())
	retryExecSpec, _, err := execSpec.GenerateRetryExecution()
	require.NoError(t, err)
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryGeneration, strconv.FormatInt(claimGeneration, 10))
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryClaimNonce, claimNonce)
	retryExecSpec.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning

	workflowClient := store.ExecClient().Execution(run.Namespace)
	require.NoError(t, workflowClient.Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	recreatedWorkflow, err := workflowClient.Create(ctx, retryExecSpec, v1.CreateOptions{})
	require.NoError(t, err)
	require.NotEqual(t, originalUID, recreatedWorkflow.ExecutionObjectMeta().UID)

	_, err = manager.ReportWorkflowResource(ctx, recreatedWorkflow)
	require.NoError(t, err)
	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, updatedRun.State)
	assert.Equal(t, recreatedWorkflow.ExecutionObjectMeta().UID, storedWorkflowUID(t, updatedRun))

	_, err = manager.ReportWorkflowResource(ctx, recreatedWorkflow)
	require.NoError(t, err, "the adopted identity must remain valid for later workflow reports")
}

func TestReportWorkflowResource_FinalizesDeletedOrphanedRecurringWorkflow(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.CreateRun(ctx, &model.Run{
		DisplayName:    "deleted-orphaned-recurring-workflow",
		ExperimentId:   job.ExperimentId,
		RecurringRunId: job.UUID,
		Namespace:      job.Namespace,
		PipelineSpec:   job.PipelineSpec,
	})
	require.NoError(t, err)
	require.NoError(t, manager.DeleteJob(ctx, job.UUID, apiv2.DeletePropagationPolicy_ORPHAN))

	orphanedWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	orphanedWorkflow.ExecutionObjectMeta().OwnerReferences = nil
	orphanedWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowSucceeded
	orphanedWorkflow.(*util.Workflow).Status.FinishedAt = v1.NewTime(time.Unix(456, 0))
	_, err = store.ExecClient().Execution(run.Namespace).Update(
		ctx, orphanedWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, store.ExecClient().Execution(run.Namespace).Delete(
		ctx, run.K8SName, v1.DeleteOptions{}))

	_, err = manager.ReportWorkflowResource(ctx, orphanedWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "got %v", err)

	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateSucceeded, updatedRun.State)
	assert.Equal(t, int64(456), updatedRun.FinishedAtInSec)
}

func TestReportWorkflowResource_PersistedRecurringWorkflowCreatesMissingRunBeforeDelete(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "persisted-recurring-workflow",
			Namespace: job.Namespace,
			UID:       "persisted-recurring-run-id",
			Labels: map[string]string{
				util.LabelKeyWorkflowRunId:               "persisted-recurring-run-id",
				util.LabelKeyWorkflowPersistedFinalState: "true",
			},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       job.K8SName,
				UID:        types.UID(job.UUID),
			}},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowSucceeded},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)

	reportedWorkflow, err := manager.ReportWorkflowResource(ctx, workflow)
	require.NoError(t, err)
	assert.Equal(
		t,
		"persisted-recurring-run-id",
		reportedWorkflow.ExecutionObjectMeta().Labels[util.LabelKeyWorkflowRunId],
	)
	createdRun, err := manager.GetRun("persisted-recurring-run-id")
	require.NoError(t, err)
	assert.Equal(t, job.UUID, createdRun.RecurringRunId)
	assert.Equal(t, job.Namespace, createdRun.Namespace)
	_, err = store.ExecClient().Execution(job.Namespace).Get(ctx, workflow.ExecutionName(), v1.GetOptions{})
	assert.True(t, util.IsNotFound(err))
}

func TestReportWorkflowResource_RecurringRunRejectsStaleWorkflowUID(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()
	const runID = "replacement-recurring-run-id"

	liveWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "replacement-recurring-workflow",
			Namespace: job.Namespace,
			UID:       "replacement-workflow-uid",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: runID},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       job.K8SName,
				UID:        types.UID(job.UUID),
			}},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	_, err := store.ExecClient().Execution(job.Namespace).Create(
		ctx, liveWorkflow, v1.CreateOptions{})
	require.NoError(t, err)
	staleReport := util.NewWorkflow(liveWorkflow.DeepCopy())
	staleReport.UID = "stale-workflow-uid"

	_, err = manager.ReportWorkflowResource(ctx, staleReport)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument))
	_, err = manager.GetRun(runID)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	_, err = store.ExecClient().Execution(job.Namespace).Get(
		ctx, liveWorkflow.ExecutionName(), v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowDeleteCountInNamespace(
		job.Namespace, liveWorkflow.ExecutionName()))
}

func TestReportWorkflowResource_ScheduledWorkflowNamespaceMismatchDoesNotDeletePersistedWorkflow(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "spoofed-persisted-run",
			Namespace: "attacker-ns",
			UID:       "spoofed-persisted-run-id",
			Labels: map[string]string{
				util.LabelKeyWorkflowRunId:               "spoofed-persisted-run-id",
				util.LabelKeyWorkflowPersistedFinalState: "true",
			},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       "spoofed-schedule",
				UID:        types.UID(job.UUID),
			}},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	_, err := store.ExecClient().Execution("attacker-ns").Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
	assert.Equal(t, "Failed to report workflow: reported namespace does not match owning resource", err.(*util.UserError).ExternalMessage())
	assert.NotContains(t, err.Error(), job.Namespace)

	storedWorkflow, err := store.ExecClient().Execution("attacker-ns").Get(ctx, workflow.ExecutionName(), v1.GetOptions{})
	require.NoError(t, err)
	assert.NotNil(t, storedWorkflow)
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowDeleteCountInNamespace(workflow.ExecutionNamespace(), workflow.ExecutionName()))
	_, err = manager.GetRun("spoofed-persisted-run-id")
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
}

func TestReportWorkflowResource_MissingRecurringExperimentReferenceDoesNotDeleteWorkflow(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	ctx := context.Background()

	// Simulate an inconsistent legacy row: the recurring run still exists, but
	// neither its denormalized experiment column nor its experiment ownership
	// reference can identify the tenant. This is not proof that the workflow is
	// orphaned and therefore must never enter the orphan-GC path.
	_, err := store.DB().Exec(`UPDATE jobs SET ExperimentUUID = ? WHERE UUID = ?`, "", job.UUID)
	require.NoError(t, err)
	_, err = store.DB().Exec(
		`DELETE FROM resource_references WHERE ResourceUUID = ? AND ResourceType = ? AND ReferenceType = ?`,
		job.UUID,
		model.JobResourceType,
		model.ExperimentResourceType,
	)
	require.NoError(t, err)

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "inconsistent-owner-run",
			Namespace: "ns1",
			UID:       "inconsistent-owner-run-id",
			Labels: map[string]string{
				util.LabelKeyWorkflowRunId:               "inconsistent-owner-run-id",
				util.LabelKeyWorkflowPersistedFinalState: "true",
			},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       "inconsistent-schedule",
				UID:        types.UID(job.UUID),
			}},
		},
	})
	_, err = store.ExecClient().Execution("ns1").Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Internal))
	assert.Contains(t, err.Error(), "Failed to retrieve the experiment ID")
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowDeleteCountInNamespace(workflow.ExecutionNamespace(), workflow.ExecutionName()))
	_, err = store.ExecClient().Execution("ns1").Get(ctx, workflow.ExecutionName(), v1.GetOptions{})
	require.NoError(t, err)
}

func TestReportWorkflowResource_MissingRecurringOwnerDoesNotDeletePersistedWorkflow(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	defer store.Close()
	ctx := context.Background()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "orphaned-persisted-run",
			Namespace: "ns1",
			UID:       "orphaned-persisted-run-id",
			Labels: map[string]string{
				util.LabelKeyWorkflowRunId:               "orphaned-persisted-run-id",
				util.LabelKeyWorkflowPersistedFinalState: "true",
			},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       "missing-schedule",
				UID:        "missing-job-id",
			}},
		},
	})
	_, err := store.ExecClient().Execution("ns1").Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowDeleteCountInNamespace(workflow.ExecutionNamespace(), workflow.ExecutionName()))
}

func TestReportWorkflowResource_MissingRecurringOwnerDoesNotDeleteYoungWorkflow(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	defer store.Close()
	ctx := context.Background()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              "young-orphaned-run",
			Namespace:         "ns1",
			UID:               "young-orphaned-run-id",
			CreationTimestamp: v1.NewTime(store.Time().Now()),
			Labels:            map[string]string{util.LabelKeyWorkflowRunId: "young-orphaned-run-id"},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       "missing-schedule",
				UID:        "missing-job-id",
			}},
		},
	})
	_, err := store.ExecClient().Execution("ns1").Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowDeleteCountInNamespace(workflow.ExecutionNamespace(), workflow.ExecutionName()))
}

func TestReportWorkflowResource_ScheduledWorkflowNoNamespaceResolvedFromExperiment(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	// Simulate a legacy job row which stored the namespace sentinel and must
	// recover its Kubernetes namespace from the owning experiment.
	_, err := store.DB().Exec(`UPDATE jobs SET Namespace = ? WHERE UUID = ?`, model.NoNamespace, job.UUID)
	require.NoError(t, err)
	experiment, err := manager.GetExperiment(job.ExperimentId)
	require.NoError(t, err)
	require.Equal(t, "ns1", experiment.Namespace)
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "legacy-run",
			Namespace: "ns1",
			UID:       "legacy-run-id",
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: "legacy-run-id"},
			OwnerReferences: []v1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1",
				Kind:       "ScheduledWorkflow",
				Name:       job.K8SName,
				UID:        types.UID(job.UUID),
			}},
		},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)

	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)
	run, err := manager.GetRun("legacy-run-id")
	require.NoError(t, err)
	assert.Equal(t, "ns1", run.Namespace)
}

func TestReportWorkflowResource_WorkflowMissingRunID(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name: run.K8SName,
		},
	})
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Workflow[hello-world-0] missing the Run ID label")
}

func TestReportWorkflowResource_RunNotFound(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	ctx := context.Background()
	defer store.Close()
	// Set CreationTimestamp far in the past so the workflow is beyond the GC grace period.
	// Use the injected fake time to ensure consistency with manager's time.
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              "obsolete",
			Namespace:         "kubeflow",
			UID:               "obsolete-workflow-uid",
			Labels:            map[string]string{util.LabelKeyWorkflowRunId: "run-id-not-exist"},
			CreationTimestamp: v1.NewTime(store.Time().Now().Add(-10 * time.Minute)),
		},
	})
	_, err := store.ExecClient().Execution("kubeflow").Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)
	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.NotNil(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	assert.Contains(t, err.Error(), "Deleted orphaned workflow")
	assert.Equal(t, 1, store.ExecClientFake.GetWorkflowDeleteCountInNamespace(workflow.ExecutionNamespace(), workflow.ExecutionName()))
	_, getErr := store.ExecClient().Execution("kubeflow").Get(ctx, workflow.ExecutionName(), v1.GetOptions{})
	assert.True(t, util.IsNotFound(getErr))
}

func TestReportWorkflowResource_RunNotFoundRetriesTransientDeleteFailure(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	ctx := context.Background()
	defer store.Close()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              "obsolete-after-transient-delete-failure",
			Namespace:         "kubeflow",
			UID:               "obsolete-after-transient-delete-failure-uid",
			Labels:            map[string]string{util.LabelKeyWorkflowRunId: "missing-run-id"},
			CreationTimestamp: v1.NewTime(store.Time().Now().Add(-10 * time.Minute)),
		},
	})
	workflowClient := &transientDeleteFailureWorkflowClient{
		FakeWorkflowClient:      client.NewWorkflowClientFake(),
		deleteFailuresRemaining: 1,
	}
	_, err := workflowClient.Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	assert.Contains(t, err.Error(), "Deleted orphaned workflow")
	assert.Equal(t, 2, workflowClient.deleteCalls)
	_, getErr := workflowClient.Get(ctx, workflow.ExecutionName(), v1.GetOptions{})
	assert.True(t, util.IsNotFound(getErr))
}

func TestReportWorkflowResource_RunNotFoundTreatsMissingDeleteLookupAsSuccess(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	ctx := context.Background()
	defer store.Close()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              "obsolete-before-delete-lookup",
			Namespace:         "kubeflow",
			UID:               "obsolete-before-delete-lookup-uid",
			Labels:            map[string]string{util.LabelKeyWorkflowRunId: "missing-run-id"},
			CreationTimestamp: v1.NewTime(store.Time().Now().Add(-10 * time.Minute)),
		},
	})
	workflowClient := &disappearBeforeDeleteLookupWorkflowClient{
		FakeWorkflowClient: client.NewWorkflowClientFake(),
	}
	_, err := workflowClient.Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	assert.Contains(t, err.Error(), "Deleted orphaned workflow")
	assert.Equal(t, 2, workflowClient.getCalls, "a missing workflow must not consume the delete backoff budget")
}

func TestReportWorkflowResource_RunNotFoundTreatsDeleteNotFoundAsSuccess(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	ctx := context.Background()
	defer store.Close()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              "obsolete-during-delete",
			Namespace:         "kubeflow",
			UID:               "obsolete-during-delete-uid",
			Labels:            map[string]string{util.LabelKeyWorkflowRunId: "missing-run-id"},
			CreationTimestamp: v1.NewTime(store.Time().Now().Add(-10 * time.Minute)),
		},
	})
	workflowClient := &notFoundOnOrphanDeleteWorkflowClient{
		FakeWorkflowClient: client.NewWorkflowClientFake(),
	}
	_, err := workflowClient.Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	assert.Contains(t, err.Error(), "Deleted orphaned workflow")
	assert.Equal(t, 2, workflowClient.getCalls, "a NotFound delete response must not be retried")
	assert.Equal(t, 1, workflowClient.deleteCalls)
}

func TestReportWorkflowResource_RunNotFoundRefreshesWorkflowBeforeDeleteRetry(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	ctx := context.Background()
	defer store.Close()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              "obsolete-after-concurrent-update",
			Namespace:         "kubeflow",
			UID:               "obsolete-after-concurrent-update-uid",
			ResourceVersion:   "initial",
			Labels:            map[string]string{util.LabelKeyWorkflowRunId: "missing-run-id"},
			CreationTimestamp: v1.NewTime(store.Time().Now().Add(-10 * time.Minute)),
		},
	})
	workflowClient := &updateBeforeFirstDeleteWorkflowClient{
		FakeWorkflowClient: client.NewWorkflowClientFake(),
	}
	_, err := workflowClient.Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	assert.Contains(t, err.Error(), "Deleted orphaned workflow")
	assert.Equal(t, 2, workflowClient.deleteCalls)
	_, getErr := workflowClient.Get(ctx, workflow.ExecutionName(), v1.GetOptions{})
	assert.True(t, util.IsNotFound(getErr))
}

func TestReportWorkflowResource_RunNotFoundStopsRetryingReplacementIdentityMismatch(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	ctx := context.Background()
	defer store.Close()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              "obsolete-before-replacement",
			Namespace:         "kubeflow",
			Labels:            map[string]string{util.LabelKeyWorkflowRunId: "missing-run-id"},
			CreationTimestamp: v1.NewTime(store.Time().Now().Add(-10 * time.Minute)),
		},
	})
	workflowClient := &replaceBeforeOrphanDeleteLookupWorkflowClient{
		FakeWorkflowClient: client.NewWorkflowClientFake(),
	}
	reportedWorkflow, err := workflowClient.Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)
	reportedUID := reportedWorkflow.ExecutionObjectMeta().UID
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

	_, err = manager.ReportWorkflowResource(ctx, reportedWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument), "got %v", err)
	assert.Equal(t, 2, workflowClient.getCalls,
		"a permanent replacement-identity mismatch must not consume the delete backoff budget")

	replacement, getErr := workflowClient.Get(ctx, workflow.ExecutionName(), v1.GetOptions{})
	require.NoError(t, getErr)
	assert.NotEqual(t, reportedUID, replacement.ExecutionObjectMeta().UID)
}

func TestReportWorkflowResource_MissingOneTimeRunRejectsStaleWorkflowUID(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	ctx := context.Background()
	defer store.Close()

	liveWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              "unowned-persisted-workflow",
			Namespace:         "attacker-ns",
			UID:               "replacement-workflow-uid",
			CreationTimestamp: v1.NewTime(store.Time().Now().Add(-10 * time.Minute)),
			Labels: map[string]string{
				util.LabelKeyWorkflowRunId:               "missing-run-id",
				util.LabelKeyWorkflowPersistedFinalState: "true",
			},
		},
	})
	_, err := store.ExecClient().Execution("attacker-ns").Create(ctx, liveWorkflow, v1.CreateOptions{})
	require.NoError(t, err)
	staleWorkflow := util.NewWorkflow(liveWorkflow.DeepCopy())
	staleWorkflow.ExecutionObjectMeta().UID = "stale-workflow-uid"

	_, err = manager.ReportWorkflowResource(ctx, staleWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.InvalidArgument))
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowDeleteCountInNamespace(liveWorkflow.ExecutionNamespace(), liveWorkflow.ExecutionName()))
	storedWorkflow, getErr := store.ExecClient().Execution("attacker-ns").Get(ctx, liveWorkflow.ExecutionName(), v1.GetOptions{})
	require.NoError(t, getErr)
	assert.NotNil(t, storedWorkflow)
}

func TestReportWorkflowResource_RunNotFound_WithinGracePeriod(t *testing.T) {
	// When a workflow is young (within the GC grace period) and its run is not
	// found in the DB, it should NOT be deleted. Instead, a retryable
	// UNAVAILABLE error should be returned so the persistence agent retries.
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	ctx := context.Background()
	defer store.Close()

	// Set CreationTimestamp to a recent time so the workflow is within the grace period.
	// Use the injected fake time to ensure consistency with manager's time.
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:              "young-workflow",
			Namespace:         "kubeflow",
			UID:               "young-workflow-uid",
			Labels:            map[string]string{util.LabelKeyWorkflowRunId: "run-id-not-exist"},
			CreationTimestamp: v1.NewTime(store.Time().Now().Add(-10 * time.Second)),
		},
	})
	store.ExecClient().Execution("kubeflow").Create(ctx, workflow, v1.CreateOptions{})
	_, err := manager.ReportWorkflowResource(ctx, workflow)
	require.NotNil(t, err)
	// Should be UNAVAILABLE (retryable), not NOT_FOUND (permanent).
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable),
		"Expected Unavailable error for young workflow within grace period, got: %v", err)
	assert.Contains(t, err.Error(), "run-creation grace period")

	// Verify the workflow was NOT deleted by checking it's still accessible.
	wf, getErr := store.ExecClient().Execution("kubeflow").Get(ctx, "young-workflow", v1.GetOptions{})
	assert.Nil(t, getErr, "Workflow should still exist after grace period skip")
	assert.NotNil(t, wf)
}

func TestReportWorkflowResource_WorkflowCompleted(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	namespace := common.GetPodNamespace()
	defer store.Close()
	// report workflow
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: namespace,
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	assert.Nil(t, err)

	wf, err := store.ExecClientFake.Execution(namespace).Get(context.Background(), run.K8SName, v1.GetOptions{})
	assert.Nil(t, err)
	assert.Equal(t, wf.ExecutionObjectMeta().Labels[util.LabelKeyWorkflowPersistedFinalState], "true")
}

func TestAddWorkflowLabelIfWorkflowUnchanged_SkipsWhenWorkflowWasRetried(t *testing.T) {
	wfClient := client.NewWorkflowClientFake()
	ctx := context.Background()

	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:            "hello-world-0",
			Namespace:       "ns1",
			ResourceVersion: "retry-version",
			Labels:          map[string]string{util.LabelKeyWorkflowRunId: "run-id"},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})
	_, err := wfClient.Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)

	labelAdded, err := addWorkflowLabelIfWorkflowUnchanged(
		ctx,
		wfClient,
		"hello-world-0",
		"terminal-version",
		util.LabelKeyWorkflowPersistedFinalState,
		"true",
	)
	require.NoError(t, err)
	assert.False(t, labelAdded)

	updatedWorkflow, err := wfClient.Get(ctx, "hello-world-0", v1.GetOptions{})
	require.NoError(t, err)
	_, hasFinalStateLabel := updatedWorkflow.ExecutionObjectMeta().Labels[util.LabelKeyWorkflowPersistedFinalState]
	assert.False(t, hasFinalStateLabel)
}

func TestReportWorkflowResource_SkipsTerminalPluginSyncWhenReportedWorkflowIsStale(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	namespace := "ns1"
	ctx := context.Background()
	defer store.Close()

	runWithPluginOutput, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	mlflowOutput := apiservermlflow.SuccessfulPluginOutput("exp-1", "exp-1", "parent-run-1", "https://mlflow.example/runs/parent-run-1")
	pluginsOutput, err := apiserverPlugins.SerializePluginsOutput(map[string]*apiv2.PluginOutput{apiservermlflow.PluginName: mlflowOutput})
	require.NoError(t, err)
	runWithPluginOutput.State = model.RuntimeStateRunning
	runWithPluginOutput.Conditions = string(model.RuntimeStateRunning.ToV2())
	runWithPluginOutput.FinishedAtInSec = 0
	runWithPluginOutput.PluginsOutputString = pluginsOutput
	require.NoError(t, manager.runStore.UpdateRun(runWithPluginOutput))

	dispatcher := &countingTerminalReportDispatcher{}
	manager.pluginDispatcher = dispatcher

	currentWorkflow, err := store.ExecClientFake.Execution(namespace).Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	currentWorkflow.SetVersion("retry-version")
	_, err = store.ExecClientFake.Execution(namespace).Update(ctx, currentWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)

	staleTerminalWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:            run.K8SName,
			Namespace:       namespace,
			UID:             types.UID(run.UUID),
			ResourceVersion: "terminal-version",
			Labels:          map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{
			Phase:      v1alpha1.WorkflowFailed,
			FinishedAt: v1.NewTime(time.Unix(123, 0)),
		},
	})

	reportedWorkflow, err := manager.ReportWorkflowResource(ctx, staleTerminalWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))
	assert.Nil(t, reportedWorkflow)
	assert.Equal(t, 0, dispatcher.onRunEndCalls)

	currentRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, currentRun.State)
	assert.Equal(t, int64(0), currentRun.FinishedAtInSec)
}

func TestReportWorkflowResource_FinalizesRunWhenWorkflowDeletedBeforeTerminalReport(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	namespace := "ns1"
	ctx := context.Background()
	defer store.Close()
	require.NoError(t, store.ExecClient().Execution(namespace).Delete(ctx, run.K8SName, v1.DeleteOptions{}))

	// Report a terminal workflow whose CR no longer exists, simulating a
	// deletion between the persistence agent's read and this report. The run
	// row must still be finalized before the caller receives the NotFound
	// signal that stops further retries.
	deletedWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:            run.K8SName,
			Namespace:       namespace,
			UID:             storedWorkflowUID(t, run),
			ResourceVersion: "terminal-version",
			Labels:          map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{
			Phase:      v1alpha1.WorkflowFailed,
			FinishedAt: v1.NewTime(time.Unix(123, 0)),
		},
	})

	reportedWorkflow, err := manager.ReportWorkflowResource(ctx, deletedWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound),
		"caller should receive the NotFound signal so the persistence agent stops retrying, got %v", err)
	assert.Nil(t, reportedWorkflow)

	currentRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, currentRun.State)
	assert.Equal(t, int64(123), currentRun.FinishedAtInSec)
}

func TestReportWorkflowResource_FinalizesLegacyEmptyNameRunWhenWorkflowDeletedBeforeTerminalReport(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	namespace := "ns1"
	ctx := context.Background()
	defer store.Close()
	reportedName := run.K8SName
	reportedUID := storedWorkflowUID(t, run)
	require.NoError(t, store.ExecClient().Execution(namespace).Delete(ctx, reportedName, v1.DeleteOptions{}))
	_, err := store.DB().Exec(
		`UPDATE run_details SET Name = '', Namespace = '' WHERE UUID = ?`, run.UUID)
	require.NoError(t, err)

	deletedWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:            reportedName,
			Namespace:       namespace,
			UID:             reportedUID,
			ResourceVersion: "terminal-version",
			Labels:          map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{
			Phase:      v1alpha1.WorkflowFailed,
			FinishedAt: v1.NewTime(time.Unix(123, 0)),
		},
	})

	reportedWorkflow, err := manager.ReportWorkflowResource(ctx, deletedWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound),
		"caller should receive the NotFound signal after the legacy run is finalized, got %v", err)
	assert.Nil(t, reportedWorkflow)

	currentRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, currentRun.State)
	assert.Equal(t, int64(123), currentRun.FinishedAtInSec)
	assert.Equal(t, reportedName, currentRun.K8SName)
	assert.Equal(t, namespace, currentRun.Namespace)
}

func TestReportWorkflowResource_FinalizesV2RunWhenWorkflowDeletedBeforeFirstReport(t *testing.T) {
	store, manager, run := initWithOneTimeRunV2(t)
	namespace := "ns1"
	ctx := context.Background()
	defer store.Close()
	require.Empty(t, run.WorkflowRuntimeManifest)
	require.NotEmpty(t, run.PipelineRuntimeManifest)
	require.NoError(t, store.ExecClient().Execution(namespace).Delete(ctx, run.K8SName, v1.DeleteOptions{}))
	manager.options.CollectMetrics = true
	rejectionCounter := workflowReportRejectedCounter.WithLabelValues(workflowReportRejectionOwnershipUnresolved)
	counterValue := func() float64 {
		metric := &dto.Metric{}
		require.NoError(t, rejectionCounter.Write(metric))
		return metric.GetCounter().GetValue()
	}
	rejectionsBefore := counterValue()

	deletedWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:            run.K8SName,
			Namespace:       namespace,
			UID:             storedWorkflowUID(t, run),
			ResourceVersion: "terminal-version",
			Labels:          map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{
			Phase:      v1alpha1.WorkflowFailed,
			FinishedAt: v1.NewTime(time.Unix(123, 0)),
		},
	})

	reportedWorkflow, err := manager.ReportWorkflowResource(ctx, deletedWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound),
		"caller should receive the NotFound signal so the persistence agent stops retrying, got %v", err)
	assert.Nil(t, reportedWorkflow)

	currentRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, currentRun.State)
	assert.Equal(t, int64(123), currentRun.FinishedAtInSec)
	assert.NotEmpty(t, currentRun.WorkflowRuntimeManifest)
	assert.Equal(t, rejectionsBefore, counterValue(),
		"an accepted stored-identity fallback must not be counted as a rejected report")
}

func TestRecordWorkflowReportLiveLookupRejectionIgnoresRetryableErrors(t *testing.T) {
	manager := &ResourceManager{options: &ResourceManagerOptions{CollectMetrics: true}}
	counter := workflowReportRejectedCounter.WithLabelValues(workflowReportRejectionOwnershipUnresolved)
	counterValue := func() float64 {
		metric := &dto.Metric{}
		require.NoError(t, counter.Write(metric))
		return metric.GetCounter().GetValue()
	}
	before := counterValue()

	manager.recordWorkflowReportLiveLookupRejection(util.NewUnavailableServerError(
		errors.New("temporary Kubernetes outage"), "will retry"))
	assert.Equal(t, before, counterValue())

	manager.recordWorkflowReportLiveLookupRejection(util.NewNotFoundError(
		errors.New("workflow missing"), "cannot apply report"))
	assert.Equal(t, before+1, counterValue())
}

func TestReportWorkflowResource_SkipsPersistedFinalStateLabelWhenRunRetriedDuringPluginSync(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	namespace := "ns1"
	defer store.Close()

	runWithPluginOutput, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	mlflowOutput := apiservermlflow.SuccessfulPluginOutput("exp-1", "exp-1", "parent-run-1", "https://mlflow.example/runs/parent-run-1")
	pluginsOutput, err := apiserverPlugins.SerializePluginsOutput(map[string]*apiv2.PluginOutput{apiservermlflow.PluginName: mlflowOutput})
	require.NoError(t, err)
	runWithPluginOutput.PluginsOutputString = pluginsOutput
	require.NoError(t, manager.runStore.UpdateRun(runWithPluginOutput))

	dispatcher := &retryDuringTerminalReportDispatcher{
		manager: manager,
		runID:   run.UUID,
	}
	manager.pluginDispatcher = dispatcher

	execution, err := store.ExecClient().Execution(namespace).Get(context.Background(), run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	workflow := execution.(*util.Workflow)
	workflow.Status.Phase = v1alpha1.WorkflowFailed
	workflow.Status.FinishedAt = v1.NewTime(time.Unix(123, 0))

	syncWorkflowReportWithFakeCluster(t, store, workflow)

	reportedWorkflow, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable))
	assert.Nil(t, reportedWorkflow)
	require.NoError(t, dispatcher.retryErr)

	retriedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, retriedRun.State)
	assert.Equal(t, int64(0), retriedRun.FinishedAtInSec)

	retriedWorkflow, err := store.ExecClientFake.Execution(namespace).Get(context.Background(), run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, string(v1alpha1.WorkflowRunning), string(retriedWorkflow.ExecutionStatus().Condition()))
	_, hasFinalStateLabel := retriedWorkflow.ExecutionObjectMeta().Labels[util.LabelKeyWorkflowPersistedFinalState]
	assert.False(t, hasFinalStateLabel)
}

// TestReportWorkflow_WithMLflowOnRunEnd verifies that when a run has PluginsOutputString
// set, reporting a terminal workflow triggers the plugin dispatcher's
// OnRunEnd, which updates the plugin output state.
func TestReportWorkflow_WithMLflowOnRunEnd(t *testing.T) {
	// Set a dummy MLflow config so the manager creates a real MLflow dispatcher,
	// then clear it before the run lifecycle to simulate config being unavailable
	// at OnRunEnd time. This verifies that OnRunEnd still fires and sets
	// PLUGIN_FAILED because config is unavailable.
	setupMLflowViperConfig(t, "http://dummy-mlflow:5000")

	store, manager, exp := initWithExperiment(t)

	// Now clear MLflow config to simulate it being unavailable at runtime.
	viper.Set("plugins", nil)
	t.Cleanup(func() {
		viper.Set("plugins", nil)
	})
	defer store.Close()

	// Pre-populate PluginsOutputString to simulate a prior OnBeforeRunCreation success.
	pluginsOutputJSON := `{"mlflow":{"entries":{"experiment_id":{"value":"exp-1"},"root_run_id":{"value":"parent-run-1"}},"state":"PLUGIN_SUCCEEDED"}}`
	pluginsOutput := model.LargeText(pluginsOutputJSON)
	apiRun := &model.Run{
		DisplayName: "mlflow-run",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: exp.UUID,
		RunDetails: model.RunDetails{
			PluginsOutputString: &pluginsOutput,
		},
	}
	run, err := manager.CreateRun(context.Background(), apiRun)
	require.NoError(t, err)

	// Verify PluginsOutputString was persisted at creation time.
	createdRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	require.NotNil(t, createdRun.PluginsOutputString)
	assert.Contains(t, string(*createdRun.PluginsOutputString), "parent-run-1")

	// Report a terminal (failed) workflow.
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err,
		"an unavailable MLflow config is a permanent plugin failure and must not block run finalization")

	// After terminal report, the plugin dispatcher's OnRunEnd should have fired.
	// Without MLflow config in Viper, the handler sets PLUGIN_FAILED, and the
	// run still reaches its terminal state.
	updatedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	require.NotNil(t, updatedRun.PluginsOutputString, "PluginsOutputString should be updated after terminal report")
	assert.Contains(t, string(*updatedRun.PluginsOutputString), "PLUGIN_FAILED")
	assert.Contains(t, string(*updatedRun.PluginsOutputString), "config unavailable")
	assert.Equal(t, model.RuntimeStateFailed, updatedRun.State)
}

func TestReportWorkflowResource_WorkflowCompleted_WorkflowNotFound(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	require.NoError(t, store.ExecClient().Execution(common.GetPodNamespace()).Delete(
		context.Background(), run.K8SName, v1.DeleteOptions{}))
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: common.GetPodNamespace(),
			UID:       storedWorkflowUID(t, run),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.NotNil(t, err)
	assert.Equalf(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(), "Expected not found error, but got %s", err.Error())
	assert.Contains(t, err.Error(), "Failed to add PersistedFinalState label")
}

func TestReportWorkflowResource_WorkflowCompleted_FinalStatePersisted(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	// report workflow
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID, util.LabelKeyWorkflowPersistedFinalState: "true"},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.NoError(t, err)
	_, err = store.ExecClient().Execution("ns1").Get(context.Background(), workflow.ExecutionName(), v1.GetOptions{})
	assert.True(t, util.IsNotFound(err))
}

func TestReportWorkflowResource_StaleNonterminalReportDoesNotPoisonRetriedWorkflowIdentity(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()
	workflowClient := store.ExecClient().Execution(run.Namespace)

	liveWorkflow, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	staleNonterminal := util.NewWorkflow(liveWorkflow.(*util.Workflow).DeepCopy())
	require.False(t, staleNonterminal.ExecutionStatus().IsInFinalState())

	terminalWorkflow := util.NewWorkflow(liveWorkflow.(*util.Workflow).DeepCopy())
	terminalWorkflow.Status.Phase = v1alpha1.WorkflowFailed
	terminalWorkflow.Status.FinishedAt = v1.NewTime(time.Unix(123, 0))
	terminalWorkflow.SetLabels(util.LabelKeyWorkflowPersistedFinalState, "true")
	updatedTerminal, err := workflowClient.Update(ctx, terminalWorkflow, v1.UpdateOptions{})
	require.NoError(t, err)
	oldUID := updatedTerminal.ExecutionObjectMeta().UID

	// The submitted snapshot is stale and non-terminal, but identity resolution
	// replaces it with the live terminal workflow and deletes that workflow.
	_, err = manager.ReportWorkflowResource(ctx, staleNonterminal)
	require.NoError(t, err)
	_, err = workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.True(t, util.IsNotFound(err))
	_, found := manager.storedWorkflowIdentities.load(run.UUID)
	assert.False(t, found, "effective terminal cleanup must invalidate the stored identity cache")

	// RetryRun must also invalidate any entry that predates the recreated
	// workflow identity, including one left by an overlapping report.
	manager.storedWorkflowIdentities.loadOrStore(run.UUID, storedWorkflowIdentity{
		name: run.K8SName,
		uid:  oldUID,
	})
	require.NoError(t, manager.RetryRun(ctx, run.UUID))
	_, found = manager.storedWorkflowIdentities.load(run.UUID)
	assert.False(t, found, "retry persistence must invalidate the previous workflow identity")
	// Model an overlapping report that loaded the pre-retry row and reaches the
	// cache after RetryRun invalidated it. Its generation-zero identity must not
	// poison reports for the generation-one workflow.
	manager.storedWorkflowIdentities.loadOrStore(run.UUID, storedWorkflowIdentity{
		name:            run.K8SName,
		uid:             oldUID,
		retryGeneration: 0,
	})

	retriedWorkflow, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.NotEqual(t, oldUID, retriedWorkflow.ExecutionObjectMeta().UID)
	_, err = manager.ReportWorkflowResource(ctx, retriedWorkflow)
	require.NoError(t, err, "reports from the recreated retry must validate against its new UID")
	cachedIdentity, found := manager.storedWorkflowIdentities.load(run.UUID)
	require.True(t, found)
	assert.Equal(t, retriedWorkflow.ExecutionObjectMeta().UID, cachedIdentity.uid)
	assert.Equal(t, int64(1), cachedIdentity.retryGeneration)
}

func TestReportWorkflowResource_PersistedFinalStateDoesNotDeleteConcurrentRetry(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	workflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	workflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowFailed
	workflow.(*util.Workflow).Status.FinishedAt = v1.NewTime(time.Unix(123, 0))
	workflow, err = store.ExecClient().Execution(run.Namespace).Update(
		ctx, workflow, v1.UpdateOptions{})
	require.NoError(t, err)
	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.NoError(t, err)

	persistedWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.True(t, persistedWorkflow.PersistedFinalState())
	workflowClient, ok := store.ExecClientFake.Execution(run.Namespace).(*client.FakeWorkflowClient)
	require.True(t, ok)
	interleavingClient := &retryBeforeDeleteWorkflowClient{
		FakeWorkflowClient: workflowClient,
		manager:            manager,
		runID:              run.UUID,
	}
	manager.execClient = &retryWorkflowExecClient{workflowClient: interleavingClient}

	_, err = manager.ReportWorkflowResource(ctx, persistedWorkflow)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable), "got %v", err)
	assert.Contains(t, err.Error(), "workflow changed before persisted-final-state cleanup")
	require.NoError(t, interleavingClient.retryErr)

	retriedWorkflow, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, string(v1alpha1.WorkflowRunning), string(retriedWorkflow.ExecutionStatus().Condition()))
	assert.False(t, retriedWorkflow.PersistedFinalState())
	retriedRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateRunning, retriedRun.State)
}

func TestReportWorkflowResource_WorkflowCompleted_FinalStatePersistedReusesLiveLookup(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	createdWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	workflow := util.NewWorkflow(createdWorkflow.(*util.Workflow).DeepCopy())
	workflow.Status.Phase = v1alpha1.WorkflowFailed
	workflow.SetLabels(util.LabelKeyWorkflowPersistedFinalState, "true")
	workflow.SetVersion("current-version")

	workflowClient := &countingWorkflowClient{FakeWorkflowClient: client.NewWorkflowClientFake()}
	_, err = workflowClient.Create(ctx, workflow, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

	_, err = manager.ReportWorkflowResource(ctx, workflow)
	require.NoError(t, err)
	assert.Equal(t, 1, workflowClient.getCalls,
		"version, identity, and persisted-final-state checks should share one live lookup")
}

func TestReportWorkflowResource_PersistedFinalStateRestoresAbandonedRetryBeforeDelete(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	ctx := context.Background()

	terminal := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: run.Namespace,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{
			Phase:      v1alpha1.WorkflowFailed,
			FinishedAt: v1.Time{Time: time.Unix(500, 0)},
		},
	})
	syncWorkflowReportWithFakeCluster(t, store, terminal)
	_, err := manager.ReportWorkflowResource(ctx, terminal)
	require.NoError(t, err)
	_, _, _, generation, _, err := store.RunStore().ClaimRunForRetry(run.UUID, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), generation)
	_, err = store.DB().Exec(
		`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, run.UUID)
	require.NoError(t, err)

	persistedWorkflow, err := store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.True(t, persistedWorkflow.PersistedFinalState())
	_, err = manager.ReportWorkflowResource(ctx, persistedWorkflow)
	require.NoError(t, err)

	recoveredRun, err := manager.GetRun(run.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateFailed, recoveredRun.State,
		"persisted final state must repair an abandoned retry claim before cleanup")
	assert.NotZero(t, recoveredRun.FinishedAtInSec)
	_, err = store.ExecClient().Execution(run.Namespace).Get(
		ctx, run.K8SName, v1.GetOptions{})
	assert.True(t, util.IsNotFound(err))
}

func TestReportWorkflowResource_WorkflowCompleted_FinalStatePersisted_WorkflowNotFound(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	require.NoError(t, store.ExecClient().Execution(common.GetPodNamespace()).Delete(
		context.Background(), run.K8SName, v1.DeleteOptions{}))
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: common.GetPodNamespace(),
			UID:       storedWorkflowUID(t, run),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID, util.LabelKeyWorkflowPersistedFinalState: "true"},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	_, err := manager.ReportWorkflowResource(context.Background(), workflow)
	require.NotNil(t, err)
	assert.Equalf(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(), "Expected not found error, but got %s", err.Error())
	assert.Contains(t, err.Error(), "Failed to delete the completed workflow")
}

func TestReportWorkflowResource_WorkflowCompleted_FinalStatePersisted_DeleteFailed(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()
	// report workflow
	workflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID, util.LabelKeyWorkflowPersistedFinalState: "true"},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	syncWorkflowReportWithFakeCluster(t, store, workflow)
	workflowClient := &deleteFailureWorkflowClient{FakeWorkflowClient: client.NewWorkflowClientFake()}
	_, err := workflowClient.Create(context.Background(), workflow, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}
	_, err = manager.ReportWorkflowResource(context.Background(), workflow)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "failed to delete workflow")
}

func TestReportScheduledWorkflowResource_Success(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	// report scheduled workflow
	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "MY_NAMESPACE",
			UID:       types.UID(job.UUID),
		},
	})
	// Reports represent an existing live CR, including direct spec edits.
	_, updateErr := manager.getScheduledWorkflowClient(swf.Namespace).Update(context.Background(), swf.ScheduledWorkflow)
	require.NoError(t, updateErr)
	err := manager.ReportScheduledWorkflowResource(swf)
	assert.Nil(t, err)

	actualJob, err := manager.GetJob(job.UUID)
	assert.Nil(t, err)

	expectedJob := &model.Job{
		K8SName:        "MY_NAME",
		DisplayName:    "j1",
		Namespace:      actualJob.Namespace,
		ExperimentId:   actualJob.ExperimentId,
		ServiceAccount: "pipeline-runner",
		Enabled:        false,
		UUID:           actualJob.UUID,
		Conditions:     "STATUS_UNSPECIFIED",
		Trigger: model.Trigger{
			CronSchedule: model.CronSchedule{
				Cron: util.StringPointer(""),
			},
			PeriodicSchedule: model.PeriodicSchedule{
				IntervalSecond: util.Int64Pointer(0),
			},
		},
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: actualJob.PipelineSpec.PipelineSpecManifest,
			PipelineName:         actualJob.PipelineSpec.PipelineName,
		},
		CreatedAtInSec: 2,
		UpdatedAtInSec: 3,
	}
	expectedJob.Conditions = "STATUS_UNSPECIFIED"
	assert.Equal(t, expectedJob.ToV2(), actualJob.ToV2())
}

func TestReportScheduledWorkflowResource_Success_withParamsV1(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()
	// report scheduled workflow
	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		TypeMeta: v1.TypeMeta{
			APIVersion: "kubeflow.org/v1beta1",
			Kind:       "ScheduledWorkflow",
		},
		ObjectMeta: v1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "MY_NAMESPACE",
			UID:       types.UID(job.UUID),
		},
		Spec: swfapi.ScheduledWorkflowSpec{
			Workflow: &swfapi.WorkflowResource{
				Parameters: []swfapi.Parameter{
					{
						Name:  "param_v1",
						Value: "value_v1",
					},
				},
			},
		},
	})
	// Reports represent an existing live CR, including direct spec edits.
	_, updateErr := manager.getScheduledWorkflowClient(swf.Namespace).Update(context.Background(), swf.ScheduledWorkflow)
	require.NoError(t, updateErr)
	err := manager.ReportScheduledWorkflowResource(swf)
	assert.Nil(t, err)

	actualJob, err := manager.GetJob(job.UUID)
	assert.Nil(t, err)

	expectedJob := &model.Job{
		K8SName:        "MY_NAME",
		DisplayName:    "j1",
		Namespace:      actualJob.Namespace,
		ExperimentId:   actualJob.ExperimentId,
		ServiceAccount: "pipeline-runner",
		Enabled:        false,
		UUID:           actualJob.UUID,
		Conditions:     "STATUS_UNSPECIFIED",
		Trigger: model.Trigger{
			CronSchedule: model.CronSchedule{
				Cron: util.StringPointer(""),
			},
			PeriodicSchedule: model.PeriodicSchedule{
				IntervalSecond: util.Int64Pointer(0),
			},
		},
		PipelineSpec: model.PipelineSpec{
			Parameters:           `[{"name":"param_v1","value":"value_v1"}]`,
			PipelineSpecManifest: actualJob.PipelineSpec.PipelineSpecManifest,
			PipelineName:         actualJob.PipelineSpec.PipelineName,
		},
		CreatedAtInSec: 2,
		UpdatedAtInSec: 3,
	}
	expectedJob.Conditions = "STATUS_UNSPECIFIED"
	assert.Equal(t, expectedJob.ToV2(), actualJob.ToV2())
}

func TestReportScheduledWorkflowResource_Success_withRuntimeParamsV2(t *testing.T) {
	store, manager, job := initWithJobV2(t)
	defer store.Close()
	// report scheduled workflow
	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		TypeMeta: v1.TypeMeta{
			APIVersion: "kubeflow.org/v2beta1",
			Kind:       "ScheduledWorkflow",
		},
		ObjectMeta: v1.ObjectMeta{
			Name:      "updated_name",
			Namespace: "ns1",
			UID:       types.UID(job.UUID),
		},
		Spec: swfapi.ScheduledWorkflowSpec{
			Workflow: &swfapi.WorkflowResource{
				Parameters: []swfapi.Parameter{
					{
						Name:  "param1",
						Value: "\"world-updated\"",
					},
				},
			},
		},
	})
	// Reports represent an existing live CR, including direct spec edits.
	_, updateErr := manager.getScheduledWorkflowClient(swf.Namespace).Update(context.Background(), swf.ScheduledWorkflow)
	require.NoError(t, updateErr)
	err := manager.ReportScheduledWorkflowResource(swf)
	assert.Nil(t, err)

	actualJob, err := manager.GetJob(job.UUID)
	assert.Nil(t, err)

	expectedJob := &model.Job{
		K8SName:        "updated_name",
		DisplayName:    "j1",
		Namespace:      "ns1",
		ExperimentId:   job.ExperimentId,
		ServiceAccount: "pipeline-runner",
		Enabled:        false,
		UUID:           actualJob.UUID,
		Conditions:     "STATUS_UNSPECIFIED",
		Trigger: model.Trigger{
			CronSchedule: model.CronSchedule{
				Cron: util.StringPointer(""),
			},
			PeriodicSchedule: model.PeriodicSchedule{
				IntervalSecond: util.Int64Pointer(0),
			},
		},
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			PipelineName:         actualJob.PipelineSpec.PipelineName,
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   `{"param1":"world-updated"}`,
				PipelineRoot: "job-1-root",
			},
		},
		CreatedAtInSec: 2,
		UpdatedAtInSec: 3,
	}
	expectedJob.Conditions = "STATUS_UNSPECIFIED"
	assert.Equal(t, expectedJob.ToV2(), actualJob.ToV2())
}

func TestReconcileSwfCrs(t *testing.T) {
	store, manager, job := initWithJobV2(t)
	defer store.Close()

	fetchedJob, err := manager.GetJob(job.UUID)
	require.Nil(t, err)
	require.NotNil(t, fetchedJob)

	swfClient := store.SwfClient().ScheduledWorkflow("ns1")

	options := v1.GetOptions{}
	ctx := context.Background()

	swf, err := swfClient.Get(ctx, "job-", options)
	require.Nil(t, err)

	// emulates an invalid/outdated spec
	swf.Spec.Workflow.Spec = nil
	swf, err = swfClient.Update(ctx, swf)
	require.Nil(t, swf.Spec.Workflow.Spec)
	require.NoError(t, err)

	err = manager.ReconcileSwfCrs(ctx)
	require.Nil(t, err)

	swf, err = swfClient.Get(ctx, "job-", options)
	require.Nil(t, err)
	require.NotNil(t, swf.Spec.Workflow.Spec)
}

func TestScheduledWorkflowPipelineNames(t *testing.T) {
	for _, tc := range []struct {
		name      string
		multiUser bool
		pinned    bool
	}{
		{name: "single-user latest version"},
		{name: "single-user pinned version", pinned: true},
		{name: "multi-user latest version", multiUser: true},
		{name: "multi-user pinned version", multiUser: true, pinned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureRecurringRunAccountTest(t)
			viper.Set(common.MultiUserMode, tc.multiUser)
			store, _, pipeline, version := initWithPipeline(t)
			defer store.Close()
			store.SubjectAccessReviewClientFake = &recurringRunAccountReview{allowedAccount: "override-runner"}
			manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
			experiment, err := manager.CreateExperiment(&model.Experiment{Name: "e1", Namespace: "ns1"})
			require.NoError(t, err)
			pipelineSpec := model.PipelineSpec{
				PipelineId:    pipeline.UUID,
				RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`},
			}
			expectedVersionName := ""
			if tc.pinned {
				pipelineSpec.PipelineVersionId = version.UUID
				expectedVersionName = version.Name
			}
			job, err := manager.CreateJob(multiUserContext(), &model.Job{
				DisplayName: "j1", Namespace: "ns1", ExperimentId: experiment.UUID, Enabled: true,
				ServiceAccount: "override-runner", PipelineSpec: pipelineSpec,
			})
			require.NoError(t, err)

			ctx := context.Background()
			swfClient := store.SwfClient().ScheduledWorkflow(job.Namespace)
			swf, err := swfClient.Get(ctx, job.K8SName, v1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, pipeline.UUID, swf.Spec.PipelineId)
			require.Equal(t, pipeline.Name, swf.Spec.PipelineName)
			require.Equal(t, pipelineSpec.PipelineVersionId, swf.Spec.PipelineVersionId)
			require.Equal(t, expectedVersionName, swf.Spec.PipelineVersionName)

			// Emulate a ScheduledWorkflow created before the names were recorded.
			swf.Spec.PipelineName = version.Name
			swf.Spec.PipelineVersionName = ""
			_, err = swfClient.Update(ctx, swf)
			require.NoError(t, err)
			require.NoError(t, manager.ReconcileSwfCrs(ctx))
			swf, err = swfClient.Get(ctx, job.K8SName, v1.GetOptions{})
			require.NoError(t, err)
			if tc.pinned {
				require.Equal(t, pipeline.Name, swf.Spec.PipelineName)
				require.Equal(t, version.Name, swf.Spec.PipelineVersionName)
			} else {
				// Startup reconciliation only rebuilds pinned schedules.
				require.Equal(t, version.Name, swf.Spec.PipelineName)
			}
		})
	}
}

func TestSetScheduledWorkflowPipelineNamesMissingReferences(t *testing.T) {
	store, manager, _, _ := initWithPipeline(t)
	swf := &swfapi.ScheduledWorkflow{Spec: swfapi.ScheduledWorkflowSpec{
		PipelineId: "deleted-pipeline", PipelineVersionId: "deleted-version",
	}}
	require.NoError(t, manager.setScheduledWorkflowPipelineNames(swf))
	require.Empty(t, swf.Spec.PipelineName)
	require.Empty(t, swf.Spec.PipelineVersionName)

	require.NoError(t, store.Close())
	for _, spec := range []swfapi.ScheduledWorkflowSpec{{PipelineId: "p1"}, {PipelineVersionId: "v1"}} {
		require.Error(t, manager.setScheduledWorkflowPipelineNames(&swfapi.ScheduledWorkflow{Spec: spec}),
			"lookup failures other than NotFound must not be ignored")
	}
}

type unavailablePipelineStore struct{ storage.PipelineStoreInterface }

func (unavailablePipelineStore) GetPipeline(string) (*model.Pipeline, error) {
	return nil, util.NewInternalServerError(fmt.Errorf("store unavailable"), "Failed to get a pipeline")
}

func TestCreateJobSucceedsWhenPipelineNameLookupFails(t *testing.T) {
	store, manager, _, version := initWithPipeline(t)
	defer store.Close()
	manager.pipelineStore = unavailablePipelineStore{manager.pipelineStore}
	job, err := manager.CreateJob(context.Background(), &model.Job{
		DisplayName: "j1", Enabled: true,
		PipelineSpec: model.PipelineSpec{
			PipelineVersionId: version.UUID,
			RuntimeConfig:     model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	})
	require.NoError(t, err)
	swf, err := store.SwfClient().ScheduledWorkflow(job.Namespace).Get(context.Background(), job.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, version.UUID, swf.Spec.PipelineVersionId)
	require.Empty(t, swf.Spec.PipelineName)
}

func TestReconcileSwfCrsKeepsPipelineNamesWhenLookupFails(t *testing.T) {
	store, manager, pipeline, version := initWithPipeline(t)
	defer store.Close()
	job, err := manager.CreateJob(context.Background(), &model.Job{
		DisplayName: "j1", Enabled: true,
		PipelineSpec: model.PipelineSpec{
			PipelineVersionId: version.UUID,
			RuntimeConfig:     model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
	})
	require.NoError(t, err)
	ctx := context.Background()
	swfClient := store.SwfClient().ScheduledWorkflow(job.Namespace)
	swf, err := swfClient.Get(ctx, job.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	swf.Spec.Workflow.Spec = nil
	_, err = swfClient.Update(ctx, swf)
	require.NoError(t, err)

	manager.pipelineStore = unavailablePipelineStore{manager.pipelineStore}
	require.NoError(t, manager.ReconcileSwfCrs(ctx))
	swf, err = swfClient.Get(ctx, job.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, swf.Spec.Workflow.Spec, "the rest of the spec must still be reconciled")
	require.Equal(t, pipeline.Name, swf.Spec.PipelineName)
	require.Equal(t, version.Name, swf.Spec.PipelineVersionName)
}

func TestReportScheduledWorkflowResource_Error(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	manager.CreateDefaultExperiment(context.Background(), "")
	// Create pipeline

	p := createPipelineV1("1")
	pipeline, err := manager.CreatePipeline(p)
	assert.Nil(t, err)

	pv := createPipelineVersion(
		pipeline.UUID,
		"1",
		"",
		"",
		v2SpecHelloWorld,
		"",
		pipeline.Namespace,
	)
	_, err = manager.CreatePipelineVersion(pv)
	assert.Nil(t, err)

	// Create job
	job := &model.Job{
		K8SName:      "pp1",
		Enabled:      true,
		PipelineSpec: model.PipelineSpec{PipelineId: pipeline.UUID},
	}
	newJob, err := manager.CreateJob(context.Background(), job)
	assert.Nil(t, err)

	store.Close()

	// report scheduled workflow
	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "MY_NAMESPACE",
			UID:       types.UID(newJob.UUID),
		},
	})
	err = manager.ReportScheduledWorkflowResource(swf)
	assert.NotNil(t, err)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	assert.Contains(t, err.(*util.UserError).String(), "database is closed")
}

const (
	complexPipeline = `
# Copyright 2018 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: tfmataxicabclassificationpipelineexample-
spec:
  arguments:
    parameters:
    - name: output
    - name: project
    - name: schema
      value: gs://ml-pipeline-playground/tfma/taxi-cab-classification/schema.json
    - name: train
      value: gs://ml-pipeline-playground/tfma/taxi-cab-classification/train.csv
    - name: evaluation
      value: gs://ml-pipeline-playground/tfma/taxi-cab-classification/eval.csv
    - name: preprocess-mode
      value: local
    - name: preprocess-module
      value: gs://ml-pipeline-playground/tfma/taxi-cab-classification/preprocessing.py
    - name: target
      value: tips
    - name: learning-rate
      value: '0.1'
    - name: hidden-layer-size
      value: '1500'
    - name: steps
      value: '3000'
    - name: workers
      value: '0'
    - name: pss
      value: '0'
    - name: predict-mode
      value: local
    - name: analyze-mode
      value: local
    - name: analyze-slice-column
      value: trip_start_hour
  entrypoint: tfmataxicabclassificationpipelineexample
  templates:
  - container:
      args:
      - --output
      - '{{inputs.parameters.output}}/{{workflow.name}}/analysis'
      - --model
      - '{{inputs.parameters.training-train}}'
      - --eval
      - '{{inputs.parameters.evaluation}}'
      - --schema
      - '{{inputs.parameters.schema}}'
      - --project
      - '{{inputs.parameters.project}}'
      - --mode
      - '{{inputs.parameters.analyze-mode}}'
      - --slice-columns
      - '{{inputs.parameters.analyze-slice-column}}'
      image: gcr.io/ml-pipeline/ml-pipeline-dataflow-tfma
    inputs:
      parameters:
      - name: analyze-mode
      - name: analyze-slice-column
      - name: evaluation
      - name: output
      - name: project
      - name: schema
      - name: training-train
    name: analysis
    outputs:
      artifacts:
      - name: mlpipeline-ui-metadata
        path: /mlpipeline-ui-metadata.json
        s3:
          accessKeySecret:
            key: accesskey
            name: mlpipeline-minio-artifact
          bucket: mlpipeline
          endpoint: seaweedfs.kubeflow:9000
          insecure: true
          key: runs/{{workflow.uid}}/{{pod.name}}/mlpipeline-ui-metadata.tgz
          secretKeySecret:
            key: secretkey
            name: mlpipeline-minio-artifact
      parameters:
      - name: analysis-analysis
        valueFrom:
          path: /output.txt
  - container:
      args:
      - --output
      - '{{inputs.parameters.output}}/{{workflow.name}}/predict'
      - --data
      - '{{inputs.parameters.evaluation}}'
      - --schema
      - '{{inputs.parameters.schema}}'
      - --target
      - '{{inputs.parameters.target}}'
      - --model
      - '{{inputs.parameters.training-train}}'
      - --mode
      - '{{inputs.parameters.predict-mode}}'
      - --project
      - '{{inputs.parameters.project}}'
      image: gcr.io/ml-pipeline/ml-pipeline-dataflow-tf-predict
    inputs:
      parameters:
      - name: evaluation
      - name: output
      - name: predict-mode
      - name: project
      - name: schema
      - name: target
      - name: training-train
    name: prediction
    outputs:
      artifacts:
      - name: mlpipeline-ui-metadata
        path: /mlpipeline-ui-metadata.json
        s3:
          accessKeySecret:
            key: accesskey
            name: mlpipeline-minio-artifact
          bucket: mlpipeline
          endpoint: seaweedfs.kubeflow:9000
          insecure: true
          key: runs/{{workflow.uid}}/{{pod.name}}/mlpipeline-ui-metadata.tgz
          secretKeySecret:
            key: secretkey
            name: mlpipeline-minio-artifact
      parameters:
      - name: prediction-predict
        valueFrom:
          path: /output.txt
  - container:
      args:
      - --train
      - '{{inputs.parameters.train}}'
      - --eval
      - '{{inputs.parameters.evaluation}}'
      - --schema
      - '{{inputs.parameters.schema}}'
      - --output
      - '{{inputs.parameters.output}}/{{workflow.name}}/transformed'
      - --project
      - '{{inputs.parameters.project}}'
      - --mode
      - '{{inputs.parameters.preprocess-mode}}'
      - --preprocessing-module
      - '{{inputs.parameters.preprocess-module}}'
      image: gcr.io/ml-pipeline/ml-pipeline-dataflow-tft
    inputs:
      parameters:
      - name: evaluation
      - name: output
      - name: preprocess-mode
      - name: preprocess-module
      - name: project
      - name: schema
      - name: train
    name: preprocess
    outputs:
      artifacts:
      - name: mlpipeline-ui-metadata
        path: /mlpipeline-ui-metadata.json
        s3:
          accessKeySecret:
            key: accesskey
            name: mlpipeline-minio-artifact
          bucket: mlpipeline
          endpoint: seaweedfs.kubeflow:9000
          insecure: true
          key: runs/{{workflow.uid}}/{{pod.name}}/mlpipeline-ui-metadata.tgz
          secretKeySecret:
            key: secretkey
            name: mlpipeline-minio-artifact
      parameters:
      - name: preprocess-transformed
        valueFrom:
          path: /output.txt
  - dag:
      tasks:
      - arguments:
          parameters:
          - name: analyze-mode
            value: '{{inputs.parameters.analyze-mode}}'
          - name: analyze-slice-column
            value: '{{inputs.parameters.analyze-slice-column}}'
          - name: evaluation
            value: '{{inputs.parameters.evaluation}}'
          - name: output
            value: '{{inputs.parameters.output}}'
          - name: project
            value: '{{inputs.parameters.project}}'
          - name: schema
            value: '{{inputs.parameters.schema}}'
          - name: training-train
            value: '{{tasks.training.outputs.parameters.training-train}}'
        dependencies:
        - training
        name: analysis
        template: analysis
      - arguments:
          parameters:
          - name: evaluation
            value: '{{inputs.parameters.evaluation}}'
          - name: output
            value: '{{inputs.parameters.output}}'
          - name: predict-mode
            value: '{{inputs.parameters.predict-mode}}'
          - name: project
            value: '{{inputs.parameters.project}}'
          - name: schema
            value: '{{inputs.parameters.schema}}'
          - name: target
            value: '{{inputs.parameters.target}}'
          - name: training-train
            value: '{{tasks.training.outputs.parameters.training-train}}'
        dependencies:
        - training
        name: prediction
        template: prediction
      - arguments:
          parameters:
          - name: evaluation
            value: '{{inputs.parameters.evaluation}}'
          - name: output
            value: '{{inputs.parameters.output}}'
          - name: preprocess-mode
            value: '{{inputs.parameters.preprocess-mode}}'
          - name: preprocess-module
            value: '{{inputs.parameters.preprocess-module}}'
          - name: project
            value: '{{inputs.parameters.project}}'
          - name: schema
            value: '{{inputs.parameters.schema}}'
          - name: train
            value: '{{inputs.parameters.train}}'
        name: preprocess
        template: preprocess
      - arguments:
          parameters:
          - name: hidden-layer-size
            value: '{{inputs.parameters.hidden-layer-size}}'
          - name: learning-rate
            value: '{{inputs.parameters.learning-rate}}'
          - name: output
            value: '{{inputs.parameters.output}}'
          - name: preprocess-module
            value: '{{inputs.parameters.preprocess-module}}'
          - name: preprocess-transformed
            value: '{{tasks.preprocess.outputs.parameters.preprocess-transformed}}'
          - name: pss
            value: '{{inputs.parameters.pss}}'
          - name: schema
            value: '{{inputs.parameters.schema}}'
          - name: steps
            value: '{{inputs.parameters.steps}}'
          - name: target
            value: '{{inputs.parameters.target}}'
          - name: workers
            value: '{{inputs.parameters.workers}}'
        dependencies:
        - preprocess
        name: training
        template: training
    inputs:
      parameters:
      - name: analyze-mode
      - name: analyze-slice-column
      - name: evaluation
      - name: hidden-layer-size
      - name: learning-rate
      - name: output
      - name: predict-mode
      - name: preprocess-mode
      - name: preprocess-module
      - name: project
      - name: pss
      - name: schema
      - name: steps
      - name: target
      - name: train
      - name: workers
    name: tfmataxicabclassificationpipelineexample
  - container:
      args:
      - --job-dir
      - '{{inputs.parameters.output}}/{{workflow.name}}/train'
      - --transformed-data-dir
      - '{{inputs.parameters.preprocess-transformed}}'
      - --schema
      - '{{inputs.parameters.schema}}'
      - --learning-rate
      - '{{inputs.parameters.learning-rate}}'
      - --hidden-layer-size
      - '{{inputs.parameters.hidden-layer-size}}'
      - --steps
      - '{{inputs.parameters.steps}}'
      - --target
      - '{{inputs.parameters.target}}'
      - --workers
      - '{{inputs.parameters.workers}}'
      - --pss
      - '{{inputs.parameters.pss}}'
      - --preprocessing-module
      - '{{inputs.parameters.preprocess-module}}'
      - --tfjob-timeout-minutes
      - '60'
      image: gcr.io/ml-pipeline/ml-pipeline-kubeflow-tf
    inputs:
      parameters:
      - name: hidden-layer-size
      - name: learning-rate
      - name: output
      - name: preprocess-module
      - name: preprocess-transformed
      - name: pss
      - name: schema
      - name: steps
      - name: target
      - name: workers
    name: training
    outputs:
      artifacts:
      - name: mlpipeline-ui-metadata
        path: /mlpipeline-ui-metadata.json
        s3:
          accessKeySecret:
            key: accesskey
            name: mlpipeline-minio-artifact
          bucket: mlpipeline
          endpoint: seaweedfs.kubeflow:9000
          insecure: true
          key: runs/{{workflow.uid}}/{{pod.name}}/mlpipeline-ui-metadata.tgz
          secretKeySecret:
            key: secretkey
            name: mlpipeline-minio-artifact
      parameters:
      - name: training-train
        valueFrom:
          path: /output.txt`
)

func TestCreateDefaultExperiment(t *testing.T) {
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	experimentID, err := manager.CreateDefaultExperiment(context.Background(), "")
	assert.Nil(t, err)
	experiment, err := manager.GetExperiment(experimentID)
	assert.Nil(t, err)

	expectedExperiment := &model.Experiment{
		UUID:           DefaultFakeUUID,
		CreatedAtInSec: 1,
		Name:           "Default",
		Description:    "All runs created without specifying an experiment will be grouped here.",
		Namespace:      "",
		StorageState:   "AVAILABLE",
	}
	assert.Equal(t, expectedExperiment, experiment)
}

func TestCreateDefaultExperiment_MultiUser(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	experimentID, err := manager.CreateDefaultExperiment(multiUserContext(), "multi-user")
	assert.Nil(t, err)
	experiment, err := manager.GetExperiment(experimentID)
	assert.Nil(t, err)

	expectedExperiment := &model.Experiment{
		UUID:           DefaultFakeUUID,
		CreatedAtInSec: 1,
		Name:           "Default",
		Description:    "All runs created without specifying an experiment will be grouped here.",
		Namespace:      "multi-user",
		StorageState:   "AVAILABLE",
	}
	assert.Equal(t, expectedExperiment, experiment)
}

var v2SpecHelloWorld = `
components:
  comp-hello-world:
    executorLabel: exec-hello-world
    inputDefinitions:
      parameters:
        text:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-hello-world:
      container:
        args:
        - "--text"
        - "{{$.inputs.parameters['text']}}"
        command:
        - sh
        - "-ec"
        - |
          program_path=$(mktemp)
          printf "%s" "$0" > "$program_path"
          python3 -u "$program_path" "$@"
        - |
          def hello_world(text):
              print(text)
              return text

          import argparse
          _parser = argparse.ArgumentParser(prog='Hello world', description='')
          _parser.add_argument("--text", dest="text", type=str, required=True, default=argparse.SUPPRESS)
          _parsed_args = vars(_parser.parse_args())

          _outputs = hello_world(**_parsed_args)
        image: python:3.11
pipelineInfo:
  name: hello-world
root:
  dag:
    tasks:
      hello-world:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-hello-world
        inputs:
          parameters:
            text:
              componentInputParameter: text
        taskInfo:
          name: hello-world
  inputDefinitions:
    parameters:
      text:
        parameterType: STRING
        defaultValue: world
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

// v2SpecWithLiterals is a v2 pipeline spec with literal parameter constraints for testing.
var v2SpecWithLiterals = `
components:
  comp-hello-world:
    executorLabel: exec-hello-world
    inputDefinitions:
      parameters:
        environment:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-hello-world:
      container:
        args:
        - "--env"
        - "{{$.inputs.parameters['environment']}}"
        command:
        - echo
        image: python:3.11
pipelineInfo:
  name: hello-world-with-literals
root:
  dag:
    tasks:
      hello-world:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-hello-world
        inputs:
          parameters:
            environment:
              componentInputParameter: environment
        taskInfo:
          name: hello-world
  inputDefinitions:
    parameters:
      environment:
        parameterType: STRING
        literals:
        - "dev"
        - "staging"
        - "prod"
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

// v2SpecWithIntLiterals is a v2 pipeline spec with integer literal parameter constraints for testing.
var v2SpecWithIntLiterals = `
components:
  comp-test:
    executorLabel: exec-test
    inputDefinitions:
      parameters:
        replicas:
          parameterType: NUMBER_INTEGER
deploymentSpec:
  executors:
    exec-test:
      container:
        image: python:3.11
pipelineInfo:
  name: test-int-literals
root:
  dag:
    tasks:
      test-task:
        componentRef:
          name: comp-test
        inputs:
          parameters:
            replicas:
              componentInputParameter: replicas
        taskInfo:
          name: test-task
  inputDefinitions:
    parameters:
      replicas:
        parameterType: NUMBER_INTEGER
        literals:
        - 1
        - 3
        - 5
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

// v2SpecWithFloatLiterals is a v2 pipeline spec with float literal parameter constraints for testing.
var v2SpecWithFloatLiterals = `
components:
  comp-test:
    executorLabel: exec-test
    inputDefinitions:
      parameters:
        threshold:
          parameterType: NUMBER_DOUBLE
deploymentSpec:
  executors:
    exec-test:
      container:
        image: python:3.11
pipelineInfo:
  name: test-float-literals
root:
  dag:
    tasks:
      test-task:
        componentRef:
          name: comp-test
        inputs:
          parameters:
            threshold:
              componentInputParameter: threshold
        taskInfo:
          name: test-task
  inputDefinitions:
    parameters:
      threshold:
        parameterType: NUMBER_DOUBLE
        literals:
        - 0.1
        - 0.5
        - 0.9
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

// v2SpecWithBoolLiterals is a v2 pipeline spec with boolean literal parameter constraints for testing.
var v2SpecWithBoolLiterals = `
components:
  comp-test:
    executorLabel: exec-test
    inputDefinitions:
      parameters:
        enable_feature:
          parameterType: BOOLEAN
deploymentSpec:
  executors:
    exec-test:
      container:
        image: python:3.11
pipelineInfo:
  name: test-bool-literals
root:
  dag:
    tasks:
      test-task:
        componentRef:
          name: comp-test
        inputs:
          parameters:
            enable_feature:
              componentInputParameter: enable_feature
        taskInfo:
          name: test-task
  inputDefinitions:
    parameters:
      enable_feature:
        parameterType: BOOLEAN
        literals:
        - true
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`

func TestCreateRun_LiteralParameterValidation(t *testing.T) {
	tests := []struct {
		name          string
		pipelineSpec  string
		runtimeParams string
		expectError   bool
		errorContains string
	}{
		{
			name:          "valid input - string literal",
			pipelineSpec:  v2SpecWithLiterals,
			runtimeParams: `{"environment":"dev"}`,
			expectError:   false,
		},
		{
			name:          "invalid input - string literal",
			pipelineSpec:  v2SpecWithLiterals,
			runtimeParams: `{"environment":"test"}`,
			expectError:   true,
			errorContains: "does not match any of the allowed literal values",
		},
		{
			name:          "valid input - int literal",
			pipelineSpec:  v2SpecWithIntLiterals,
			runtimeParams: `{"replicas":3}`,
			expectError:   false,
		},
		{
			name:          "invalid input - int literal",
			pipelineSpec:  v2SpecWithIntLiterals,
			runtimeParams: `{"replicas":2}`,
			expectError:   true,
			errorContains: "does not match any of the allowed literal values",
		},
		{
			name:          "valid input - float literal",
			pipelineSpec:  v2SpecWithFloatLiterals,
			runtimeParams: `{"threshold":0.5}`,
			expectError:   false,
		},
		{
			name:          "invalid input - float literal",
			pipelineSpec:  v2SpecWithFloatLiterals,
			runtimeParams: `{"threshold":0.3}`,
			expectError:   true,
			errorContains: "does not match any of the allowed literal values",
		},
		{
			name:          "valid input - boolean literal",
			pipelineSpec:  v2SpecWithBoolLiterals,
			runtimeParams: `{"enable_feature":true}`,
			expectError:   false,
		},
		{
			name:          "invalid input - boolean literal",
			pipelineSpec:  v2SpecWithBoolLiterals,
			runtimeParams: `{"enable_feature":false}`,
			expectError:   true,
			errorContains: "does not match any of the allowed literal values",
		},
		{
			name:          "valid input - nil literals field",
			pipelineSpec:  v2SpecHelloWorld, // No literals field
			runtimeParams: `{"text":"any-value-is-fine"}`,
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, manager, exp := initWithExperiment(t)
			defer store.Close()
			apiRun := &model.Run{
				DisplayName:  "run1",
				ExperimentId: exp.UUID,
				PipelineSpec: model.PipelineSpec{
					PipelineSpecManifest: model.LargeText(tt.pipelineSpec),
					RuntimeConfig: model.RuntimeConfig{
						Parameters: model.LargeText(tt.runtimeParams),
					},
				},
			}
			_, err := manager.CreateRun(context.Background(), apiRun)

			if tt.expectError {
				require.Error(t, err)
				if tt.errorContains != "" {
					assert.ErrorContains(t, err, tt.errorContains)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateTags(t *testing.T) {
	tests := []struct {
		name    string
		tags    map[string]string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "nil tags",
			tags:    nil,
			wantErr: false,
		},
		{
			name:    "empty tags",
			tags:    map[string]string{},
			wantErr: false,
		},
		{
			name:    "valid single tag",
			tags:    map[string]string{"env": "prod"},
			wantErr: false,
		},
		{
			name: "valid max tags",
			tags: func() map[string]string {
				m := make(map[string]string)
				for i := 0; i < MaxTagsPerEntity; i++ {
					m[fmt.Sprintf("key%d", i)] = fmt.Sprintf("val%d", i)
				}
				return m
			}(),
			wantErr: false,
		},
		{
			name: "exceeds max tags",
			tags: func() map[string]string {
				m := make(map[string]string)
				for i := 0; i <= MaxTagsPerEntity; i++ {
					m[fmt.Sprintf("key%d", i)] = fmt.Sprintf("val%d", i)
				}
				return m
			}(),
			wantErr: true,
			errMsg:  "exceeds maximum",
		},
		{
			name:    "empty key",
			tags:    map[string]string{"": "value"},
			wantErr: true,
			errMsg:  "tag key cannot be empty",
		},
		{
			name:    "key with dot",
			tags:    map[string]string{"team.name": "ml"},
			wantErr: true,
			errMsg:  "must not contain '.'",
		},
		{
			name:    "key too long",
			tags:    map[string]string{strings.Repeat("k", MaxTagKeyLength+1): "v"},
			wantErr: true,
			errMsg:  "exceeds maximum length",
		},
		{
			name:    "key at max length",
			tags:    map[string]string{strings.Repeat("k", MaxTagKeyLength): "v"},
			wantErr: false,
		},
		{
			name:    "value too long",
			tags:    map[string]string{"key": strings.Repeat("v", MaxTagValueLength+1)},
			wantErr: true,
			errMsg:  "exceeds maximum length",
		},
		{
			name:    "value at max length",
			tags:    map[string]string{"key": strings.Repeat("v", MaxTagValueLength)},
			wantErr: false,
		},
		{
			name:    "unicode key at max rune length",
			tags:    map[string]string{strings.Repeat("日", MaxTagKeyLength): "v"},
			wantErr: false,
		},
		{
			name: "unicode key exceeds max rune length",
			tags: func() map[string]string {
				k := strings.Repeat("日", MaxTagKeyLength+1)
				assert.Greater(t, utf8.RuneCountInString(k), MaxTagKeyLength)
				return map[string]string{k: "v"}
			}(),
			wantErr: true,
			errMsg:  "exceeds maximum length",
		},
		{
			name:    "empty value is valid",
			tags:    map[string]string{"key": ""},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := model.ValidateTags(tt.tags)
			if tt.wantErr {
				assert.NotNil(t, err)
				assert.Contains(t, err.Error(), tt.errMsg)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func TestCreateRun_IdempotentFromRecurringRun(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()

	retainedWorkflow := util.NewWorkflow(testWorkflow.DeepCopy())
	retainedWorkflow.Spec.ServiceAccountName = common.DefaultPipelineRunnerServiceAccount

	// Pre-create a run as if it was already submitted for this recurring run trigger.
	// This simulates a race where one replica already persisted the run.
	preExistingRun := &model.Run{
		UUID:           "pre-existing-run-uuid",
		DisplayName:    "scheduled-run-trigger-1",
		RecurringRunId: job.UUID,
		ExperimentId:   job.ExperimentId,
		K8SName:        "pre-existing-k8s-name",
		StorageState:   model.StorageStateAvailable,
		PipelineSpec:   job.PipelineSpec,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			State:                   model.RuntimeStatePending,
			WorkflowRuntimeManifest: model.LargeText(retainedWorkflow.ToStringForStore()),
		},
	}
	_, err := manager.runStore.CreateRun(preExistingRun)
	require.Nil(t, err)

	// A second CreateRun with the same RecurringRunId + DisplayName should return
	// the existing run without submitting any new Argo Workflow.
	duplicateRun := &model.Run{
		DisplayName:    "scheduled-run-trigger-1",
		RecurringRunId: job.UUID,
		ExperimentId:   job.ExperimentId,
		PipelineSpec:   job.PipelineSpec,
	}
	returned, err := manager.CreateRun(context.Background(), duplicateRun)
	require.NoError(t, err)
	assert.Equal(t, "pre-existing-run-uuid", returned.UUID, "should return existing run, not create a new one")
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowCount(), "no new Argo Workflow should be submitted")
}

func TestCreateRun_DeterministicUUIDFromRecurringRun(t *testing.T) {
	store, manager, job := initWithJob(t)
	defer store.Close()

	run := &model.Run{
		DisplayName:    "scheduled-run-trigger-1",
		RecurringRunId: job.UUID,
		ExperimentId:   job.ExperimentId,
		PipelineSpec:   job.PipelineSpec,
	}
	created, err := manager.CreateRun(context.Background(), run)
	require.Nil(t, err)

	// The run ID is derived deterministically from the recurring run ID and display
	// name, so concurrent triggers converge on the same primary key.
	wantUUID := util.NewDeterministicUUID(job.UUID + "/scheduled-run-trigger-1")
	assert.Equal(t, wantUUID, created.UUID)
}

// A terminal report carrying no (or an older) retry-generation annotation is a
// snapshot of the pre-retry workflow. While the claim is fresh it must be
// skipped as a successful no-op: not an error (the persistence agent would
// requeue forever) and not a write (it would restore a GC-eligible
// FinishedAtInSec while the retry is running).
func TestReportWorkflowResource_SkipsStaleTerminalReportDuringRetryClaim(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	staleWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	syncWorkflowReportWithFakeCluster(t, store, staleWorkflow)

	// Drive the run terminal, then claim it for retry.
	_, err := manager.ReportWorkflowResource(context.Background(), staleWorkflow)
	require.Nil(t, err)
	_, _, _, claimGeneration, _, claimErr := store.RunStore().ClaimRunForRetry(run.UUID, false)
	require.Nil(t, claimErr)
	require.Equal(t, int64(1), claimGeneration)

	// The same terminal snapshot arrives again (requeued by the persistence
	// agent). It carries no retry-generation annotation.
	_, err = manager.ReportWorkflowResource(context.Background(), staleWorkflow)
	assert.Nil(t, err, "stale terminal report during a fresh claim must be a successful no-op")

	claimed, err := manager.GetRun(run.UUID)
	require.Nil(t, err)
	assert.Equal(t, model.RuntimeStatePending, claimed.State, "stale report must not overwrite the claimed row")
	assert.Equal(t, int64(0), claimed.FinishedAtInSec)
}

// A report from the retried workflow itself carries the claim's generation in
// its annotation and must pass the fence.
func TestReportWorkflowResource_AcceptsRetriedWorkflowReport(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	terminal := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	syncWorkflowReportWithFakeCluster(t, store, terminal)
	_, err := manager.ReportWorkflowResource(context.Background(), terminal)
	require.Nil(t, err)
	_, _, _, claimGeneration, _, claimErr := store.RunStore().ClaimRunForRetry(run.UUID, false)
	require.Nil(t, claimErr)

	retried := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
			Annotations: map[string]string{
				util.AnnotationKeyRetryGeneration: strconv.FormatInt(claimGeneration, 10),
			},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowSucceeded},
	})
	syncWorkflowReportWithFakeCluster(t, store, retried)
	_, err = manager.ReportWorkflowResource(context.Background(), retried)
	assert.Nil(t, err)

	updated, err := manager.GetRun(run.UUID)
	require.Nil(t, err)
	assert.Equal(t, model.RuntimeStateSucceeded, updated.State, "post-retry completion must pass the generation fence")
}

// A claim with no claim timestamp (cleared by rollback, or orphaned by a crash
// past the grace period) must not fence terminal reports forever: the reporter
// accepts the terminal state so the run self-heals instead of staying PENDING.
func TestReportWorkflowResource_RecoversOrphanedRetryClaim(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	staleWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	syncWorkflowReportWithFakeCluster(t, store, staleWorkflow)
	_, err := manager.ReportWorkflowResource(context.Background(), staleWorkflow)
	require.Nil(t, err)
	_, _, _, _, _, claimErr := store.RunStore().ClaimRunForRetry(run.UUID, false)
	require.Nil(t, claimErr)

	// Simulate an orphaned claim: the claim timestamp is gone (rollback) or
	// far in the past (crash between claim and workflow update).
	_, err = store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, run.UUID)
	require.Nil(t, err)

	_, err = manager.ReportWorkflowResource(context.Background(), staleWorkflow)
	assert.Nil(t, err)

	recovered, err := manager.GetRun(run.UUID)
	require.Nil(t, err)
	assert.Equal(t, model.RuntimeStateFailed, recovered.State, "orphaned claim must self-heal to the last real terminal state")
}

// RetryRun must stamp the claim's RetryGeneration on the retried workflow so
// ReportWorkflowResource can tell its reports apart from stale snapshots of
// the pre-retry workflow.
func TestRetryRun_StampsRetryGenerationAnnotation(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	err := manager.RetryRun(context.Background(), runDetail.UUID)
	require.Nil(t, err)

	retried, err := manager.GetRun(runDetail.UUID)
	require.Nil(t, err)
	assert.Equal(t, int64(1), retried.RetryGeneration)
	assert.Contains(t, string(retried.WorkflowRuntimeManifest), util.AnnotationKeyRetryGeneration,
		"retried workflow manifest must carry the retry-generation annotation")
}

// Regression: when the workflow mutation errors but was actually applied (the
// live workflow carries this claim's retry-generation annotation and nonce),
// RetryRun must adopt the live workflow instead of rolling back the claim.
// Expired-claim adoption is covered separately; this test keeps the claim live
// and forces the write-applies-then-errors recovery branch.
func TestRetryRun_AdoptsAppliedWorkflowInsteadOfRollingBack(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	baseClient, ok := store.ExecClientFake.Execution("ns1").(*client.FakeWorkflowClient)
	require.True(t, ok)
	applyClient := &applyThenErrorOnUpdateWorkflowClient{
		FakeWorkflowClient: baseClient,
		updateErr:          apierrors.NewTimeoutError("etcdserver: request timed out", 1),
	}
	manager.execClient = &retryWorkflowExecClient{
		workflowClient: applyClient,
	}

	err := manager.RetryRun(context.Background(), runDetail.UUID)
	require.NoError(t, err, "an applied retry must be adopted, not treated as failed")
	assert.Equal(t, 1, applyClient.updateCalls,
		"adoption must not send a second activation Update after the applied write")

	adopted, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), adopted.RetryGeneration, "claim must not be rolled back")
	assert.NotEqual(t, model.RuntimeStatePending, adopted.State, "adopted applied workflow must leave PENDING")
	assert.Contains(t, string(adopted.WorkflowRuntimeManifest), util.AnnotationKeyRetryGeneration)
	assert.Contains(t, string(adopted.WorkflowRuntimeManifest), util.AnnotationKeyRetryClaimNonce)
}

func TestRetryRun_CASMissWithoutReplacementTrackingReturnsError(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	before, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	oldUID := storedWorkflowUID(t, before)
	// Force a replacement Workflow UID so a same-gen terminal report for the
	// pre-retry object is distinguishable from the applied retry.
	require.NoError(t, store.ExecClient().Execution(before.Namespace).Delete(ctx, before.K8SName, v1.DeleteOptions{}))
	manager.runStore = &terminalReportBeforeRetryPersistStore{
		RunStoreInterface: manager.runStore,
		oldManifest:       before.WorkflowRuntimeManifest,
	}

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.Unavailable),
		"successful retry must not look like success when the row still tracks the old Workflow: %v", err)

	after, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, oldUID, storedWorkflowUID(t, after),
		"stale same-gen terminal report must keep the old Workflow UID")
	assert.Equal(t, model.RuntimeStateSucceeded, after.State)
	assert.Equal(t, int64(777), after.FinishedAtInSec)
}

func TestRetryWorkflowMatchesActiveClaim_RequiresNonceWhenPresent(t *testing.T) {
	run := &model.Run{
		UUID:    "run-1",
		K8SName: "wf-1",
		RunDetails: model.RunDetails{
			State:           model.RuntimeStatePending,
			RetryGeneration: 2,
			RetryClaimNonce: "secret-nonce",
		},
	}
	stored := storedWorkflowIdentity{name: "wf-1", uid: "old-uid"}
	sameGenDifferentUID := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name: "wf-1",
			UID:  "other-uid",
			Annotations: map[string]string{
				util.AnnotationKeyRetryGeneration: "2",
			},
		},
	})
	assert.False(t, retryWorkflowMatchesActiveClaim(run, stored, sameGenDifferentUID),
		"generation-only match must not adopt a different UID when claim nonce is set")

	withNonce := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name: "wf-1",
			UID:  "other-uid",
			Annotations: map[string]string{
				util.AnnotationKeyRetryGeneration: "2",
				util.AnnotationKeyRetryClaimNonce: "secret-nonce",
			},
		},
	})
	assert.True(t, retryWorkflowMatchesActiveClaim(run, stored, withNonce))

	run.RetryClaimNonce = ""
	assert.True(t, retryWorkflowMatchesActiveClaim(run, stored, sameGenDifferentUID),
		"pre-nonce claims keep generation-only matching")
}

func TestPreserveLiveTerminationPatch_CopiesZeroDeadlineOnlyForCurrentClaim(t *testing.T) {
	zero := int64(0)
	priorAttempt := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Labels: map[string]string{util.LabelKeyWorkflowRunId: "run-1"},
		},
		Spec: v1alpha1.WorkflowSpec{ActiveDeadlineSeconds: &zero},
	})
	dst := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Labels: map[string]string{util.LabelKeyWorkflowRunId: "run-1"},
			Annotations: map[string]string{
				util.AnnotationKeyRetryGeneration: "1",
				util.AnnotationKeyRetryClaimNonce: "nonce-1",
			},
		},
		Spec: v1alpha1.WorkflowSpec{},
	})
	preserveLiveTerminationPatch(dst, priorAttempt, false)
	assert.Nil(t, dst.Spec.ActiveDeadlineSeconds,
		"prior terminated attempt ADS=0 must not be copied onto a new retry")

	claimCanceledDst := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Labels: map[string]string{util.LabelKeyWorkflowRunId: "run-1"},
			Annotations: map[string]string{
				util.AnnotationKeyRetryGeneration: "1",
				util.AnnotationKeyRetryClaimNonce: "nonce-1",
			},
		},
		Spec: v1alpha1.WorkflowSpec{},
	})
	preserveLiveTerminationPatch(claimCanceledDst, priorAttempt, true)
	require.NotNil(t, claimCanceledDst.Spec.ActiveDeadlineSeconds)
	assert.Equal(t, int64(0), *claimCanceledDst.Spec.ActiveDeadlineSeconds,
		"cancel accepted during the current claim must force ADS=0 on activation")

	suspend := true
	placeholder := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Labels: map[string]string{util.LabelKeyWorkflowRunId: "run-1"},
			Annotations: map[string]string{
				util.AnnotationKeyRetryClaimNonce:       "nonce-1",
				util.AnnotationKeyRetryPlaceholderClaim: util.RetryPlaceholderClaimValue("run-1", 1, "nonce-1"),
			},
		},
		Spec: v1alpha1.WorkflowSpec{
			Suspend:               &suspend,
			ActiveDeadlineSeconds: &zero,
		},
	})
	dstPlaceholder := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Labels: map[string]string{util.LabelKeyWorkflowRunId: "run-1"},
			Annotations: map[string]string{
				util.AnnotationKeyRetryGeneration: "1",
				util.AnnotationKeyRetryClaimNonce: "nonce-1",
			},
		},
		Spec: v1alpha1.WorkflowSpec{},
	})
	preserveLiveTerminationPatch(dstPlaceholder, placeholder, false)
	require.NotNil(t, dstPlaceholder.Spec.ActiveDeadlineSeconds)
	assert.Equal(t, int64(0), *dstPlaceholder.Spec.ActiveDeadlineSeconds)

	nonZero := int64(30)
	liveNonZero := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Labels: map[string]string{util.LabelKeyWorkflowRunId: "run-1"},
			Annotations: map[string]string{
				util.AnnotationKeyRetryGeneration: "1",
				util.AnnotationKeyRetryClaimNonce: "nonce-1",
			},
		},
		Spec: v1alpha1.WorkflowSpec{ActiveDeadlineSeconds: &nonZero},
	})
	dst2 := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Labels: map[string]string{util.LabelKeyWorkflowRunId: "run-1"},
			Annotations: map[string]string{
				util.AnnotationKeyRetryGeneration: "1",
				util.AnnotationKeyRetryClaimNonce: "nonce-1",
			},
		},
		Spec: v1alpha1.WorkflowSpec{},
	})
	preserveLiveTerminationPatch(dst2, liveNonZero, false)
	assert.Nil(t, dst2.Spec.ActiveDeadlineSeconds)
}

// getRunErrorStore fails lightweight GetRun(hydrateTasks=false) lookups used by
// cancel-during-activation checks, while still serving hydrated reads for RetryRun.
type getRunErrorStore struct {
	storage.RunStoreInterface
	err error
}

func (s *getRunErrorStore) GetRun(runID string, hydrateTasks bool) (*model.Run, error) {
	if !hydrateTasks {
		return nil, s.err
	}
	return s.RunStoreInterface.GetRun(runID, hydrateTasks)
}

func TestRetryClaimWasCanceled_GetRunErrorFailsClosed(t *testing.T) {
	store, manager, run := initWithOneTimeFailedRun(t)
	defer store.Close()

	manager.runStore = &getRunErrorStore{
		RunStoreInterface: manager.runStore,
		err:               errors.New("db temporarily unavailable"),
	}
	canceled, err := retryClaimWasCanceled(manager, run.UUID, &model.Run{
		UUID:  run.UUID,
		State: model.RuntimeStatePending,
	})
	require.Error(t, err)
	assert.False(t, canceled)
	assert.Contains(t, err.Error(), "canceled during retry activation")

	canceled, err = retryClaimWasCanceled(manager, run.UUID, &model.Run{
		UUID:  run.UUID,
		State: model.RuntimeStateCancelling,
	})
	require.NoError(t, err)
	assert.True(t, canceled, "in-memory CANCELING must short-circuit without a store read")
}

// Activation must stop when cancel lookup fails — treating the error as
// "uncanceled" would let a committed CANCELING lose its ADS=0 patch.
func TestRetryRun_CancelLookupErrorStopsPlaceholderActivation(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	require.NoError(t, store.ExecClient().Execution(run.Namespace).Delete(ctx, run.K8SName, v1.DeleteOptions{}))

	_, _, _, claimGeneration, claimNonce, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	_, err = store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, runDetail.UUID)
	require.NoError(t, err)

	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.WorkflowRuntimeManifest))
	require.NoError(t, err)
	require.NoError(t, execSpec.Decompress())
	retryExecSpec, _, err := execSpec.GenerateRetryExecution()
	require.NoError(t, err)
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryGeneration, strconv.FormatInt(claimGeneration, 10))
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryClaimNonce, claimNonce)
	placeholder := retryExecSpec.NewRetryPlaceholder()

	workflowClient := client.NewWorkflowClientFake()
	_, err = workflowClient.Create(ctx, placeholder, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}
	manager.storedWorkflowIdentities.loadOrStore(runDetail.UUID, storedWorkflowIdentity{
		name: run.K8SName,
		uid:  storedWorkflowUID(t, run),
	})
	manager.runStore = &getRunErrorStore{
		RunStoreInterface: manager.runStore,
		err:               errors.New("db temporarily unavailable"),
	}

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "canceled during retry activation")

	live, getErr := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, getErr)
	assert.True(t, util.RetryPlaceholderClaimMatches(live.ExecutionObjectMeta(), runDetail.UUID, claimGeneration, claimNonce),
		"activation must not replace the placeholder when cancel lookup fails")
	_, hasGeneration := live.ExecutionObjectMeta().Annotations[util.AnnotationKeyRetryGeneration]
	assert.False(t, hasGeneration, "placeholder must remain unactivated when cancel lookup fails")
}

func TestRetryRun_PreservesTerminatePatchOnPlaceholderActivation(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	require.NoError(t, store.ExecClient().Execution(run.Namespace).Delete(ctx, run.K8SName, v1.DeleteOptions{}))

	_, _, _, claimGeneration, claimNonce, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	_, err = store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, runDetail.UUID)
	require.NoError(t, err)

	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.WorkflowRuntimeManifest))
	require.NoError(t, err)
	require.NoError(t, execSpec.Decompress())
	retryExecSpec, _, err := execSpec.GenerateRetryExecution()
	require.NoError(t, err)
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryGeneration, strconv.FormatInt(claimGeneration, 10))
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryClaimNonce, claimNonce)
	placeholder := retryExecSpec.NewRetryPlaceholder()
	zero := int64(0)
	placeholder.(*util.Workflow).Spec.ActiveDeadlineSeconds = &zero

	workflowClient := client.NewWorkflowClientFake()
	_, err = workflowClient.Create(ctx, placeholder, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}
	manager.storedWorkflowIdentities.loadOrStore(runDetail.UUID, storedWorkflowIdentity{
		name: run.K8SName,
		uid:  storedWorkflowUID(t, run),
	})

	require.NoError(t, manager.RetryRun(ctx, runDetail.UUID))
	live, err := workflowClient.Get(ctx, run.K8SName, v1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, live.(*util.Workflow).Spec.ActiveDeadlineSeconds)
	assert.Equal(t, int64(0), *live.(*util.Workflow).Spec.ActiveDeadlineSeconds,
		"TerminateRun's activeDeadlineSeconds=0 on the current claim placeholder must survive activation")
}

func TestReportWorkflowResource_CanceledUnappliedRetryRejectsStaleTerminalReport(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	before, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	oldUID := storedWorkflowUID(t, before)

	_, _, _, claimGeneration, _, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	require.NoError(t, store.RunStore().TerminateRun(runDetail.UUID))
	completed, err := store.RunStore().CompleteCancelingUnappliedRetry(runDetail.UUID, claimGeneration)
	require.NoError(t, err)
	require.True(t, completed)

	stale := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      before.K8SName,
			Namespace: before.Namespace,
			UID:       oldUID,
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: runDetail.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	_, err = manager.ReportWorkflowResource(ctx, stale)
	require.NoError(t, err)

	after, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCanceled, after.State,
		"delayed terminal report for the prior attempt must not undo completed cancellation")
	assert.Greater(t, after.FinishedAtInSec, int64(0))
}

func TestRetryRun_CompletesCancelingWhenCreateForbidden(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	ctx := context.Background()

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	require.NoError(t, store.ExecClient().Execution(run.Namespace).Delete(ctx, run.K8SName, v1.DeleteOptions{}))

	manager.execClient = &retryWorkflowExecClient{
		workflowClient: &forbiddenCreateWorkflowClient{
			FakeWorkflowClient: client.NewWorkflowClientFake(),
			onCreate: func() {
				// DB-only termination: the Workflow is absent, so manager.TerminateRun
				// would fail patching Kubernetes before flipping the claim to CANCELING.
				require.NoError(t, store.RunStore().TerminateRun(runDetail.UUID))
			},
		},
	}

	err = manager.RetryRun(ctx, runDetail.UUID)
	require.Error(t, err)

	finalized, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateCanceled, finalized.State,
		"CANCELING after a definitively unapplied retry must complete so later retries are not blocked")
	assert.Greater(t, finalized.FinishedAtInSec, int64(0))
	assert.Equal(t, "", finalized.RetryClaimNonce)
}

// Regression: an expired retry claim is not necessarily abandoned. When the
// previous claim's workflow is live (the earlier API server crashed after
// applying the mutation but before persisting), a new RetryRun must adopt it
// rather than take over the claim and restart in-flight work.
func TestRetryRun_ExpiredClaimWithLiveWorkflowIsAdoptedNotTakenOver(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()
	expectedWorkflowName := runDetail.K8SName

	// Simulate a retry that crashed after claiming generation 1 and creating
	// the workflow, but before persisting the run row: claim via the store
	// (leaves the terminal manifest untouched), seed the live generation-1
	// workflow, and age out the claim timestamp.
	_, _, _, claimGeneration, claimNonce, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	require.Equal(t, int64(1), claimGeneration)
	require.NotEmpty(t, claimNonce)
	_, err := store.DB().Exec(
		`UPDATE run_details SET RetryClaimedAtInSec = 0, Name = ? WHERE UUID = ?`,
		"stale-workflow-name", runDetail.UUID)
	require.NoError(t, err)

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.WorkflowRuntimeManifest))
	require.NoError(t, err)
	require.NoError(t, execSpec.Decompress())
	retryExecSpec, _, err := execSpec.GenerateRetryExecution()
	require.NoError(t, err)
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryGeneration, "1")
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryClaimNonce, claimNonce)
	workflowClient := client.NewWorkflowClientFake()
	_, err = workflowClient.Create(context.Background(), retryExecSpec, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}
	manager.storedWorkflowIdentities.loadOrStore(runDetail.UUID, storedWorkflowIdentity{
		name: runDetail.K8SName,
		uid:  storedWorkflowUID(t, run),
	})

	require.NoError(t, manager.RetryRun(context.Background(), runDetail.UUID))
	_, found := manager.storedWorkflowIdentities.load(runDetail.UUID)
	assert.False(t, found, "adopting a live retry must invalidate the previous workflow identity")

	adopted, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), adopted.RetryGeneration,
		"live generation-1 workflow must be adopted; a takeover to generation 2 would restart in-flight work")
	assert.NotEqual(t, model.RuntimeStatePending, adopted.State, "adoption must persist the live workflow's state")
	assert.Equal(t, expectedWorkflowName, adopted.K8SName)

	liveWorkflow, err := workflowClient.Get(context.Background(), expectedWorkflowName, v1.GetOptions{})
	require.NoError(t, err)
	_, err = manager.ReportWorkflowResource(context.Background(), liveWorkflow)
	require.NoError(t, err, "reports for the adopted workflow must use the repaired run name")
}

// Regression: takeover happens only when the previous claim's workflow is
// definitively absent.
func TestRetryRun_ExpiredClaimWithoutWorkflowIsTakenOver(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	// Claim generation 1 but never create the workflow (crash before create).
	_, _, _, claimGeneration, _, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	require.Equal(t, int64(1), claimGeneration)
	_, err := store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, runDetail.UUID)
	require.NoError(t, err)

	// No workflow exists in the fake client: absence is definitive.
	manager.execClient = &retryWorkflowExecClient{workflowClient: client.NewWorkflowClientFake()}
	require.NoError(t, manager.RetryRun(context.Background(), runDetail.UUID))

	recovered, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), recovered.RetryGeneration, "definitive absence must allow the takeover claim")
}

type retryHookCountingDispatcher struct {
	apiserverPlugins.NoOpDispatcher
	onRunRetryCalls int
}

func (d *retryHookCountingDispatcher) OnBeforeRunCreation(context.Context, *apiserverPlugins.PendingRun, util.ExecutionSpec) error {
	return nil
}

func (d *retryHookCountingDispatcher) OnRunEnd(context.Context, *apiserverPlugins.PersistedRun) bool {
	return true
}

func (d *retryHookCountingDispatcher) OnRunRetry(context.Context, *apiserverPlugins.PersistedRun) error {
	d.onRunRetryCalls++
	return nil
}

func (d *retryHookCountingDispatcher) PluginsRegistered() bool {
	return true
}

// Regression: the resource-version check passes vacuously for reports without
// a resourceVersion, so the age-based accept path must never accept a
// lower-generation terminal report — or delete the workflow via the
// persisted-final-state path — while the claimed generation is live.
func TestReportWorkflowResource_NeverAgeAcceptsWhileClaimedGenerationLive(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	staleWorkflow := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       types.UID(run.UUID),
			Labels:    map[string]string{util.LabelKeyWorkflowRunId: run.UUID},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	syncWorkflowReportWithFakeCluster(t, store, staleWorkflow)
	_, err := manager.ReportWorkflowResource(context.Background(), staleWorkflow)
	require.Nil(t, err)
	_, _, _, claimGeneration, _, claimErr := store.RunStore().ClaimRunForRetry(run.UUID, false)
	require.Nil(t, claimErr)
	require.Equal(t, int64(1), claimGeneration)

	// Age out the claim, and make the live workflow carry the claimed
	// generation (the retried workflow was applied by a crashed retry).
	_, err = store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, run.UUID)
	require.Nil(t, err)
	wfClient := store.ExecClientFake.Execution("ns1")
	liveWorkflow, err := wfClient.Get(context.Background(), run.K8SName, v1.GetOptions{})
	require.Nil(t, err)
	liveWorkflow.SetAnnotations(util.AnnotationKeyRetryGeneration, "1")
	delete(liveWorkflow.ExecutionObjectMeta().Labels, util.LabelKeyWorkflowPersistedFinalState)
	liveWorkflow.(*util.Workflow).Status.Phase = v1alpha1.WorkflowRunning
	_, err = wfClient.Update(context.Background(), liveWorkflow, v1.UpdateOptions{})
	require.Nil(t, err)

	// The stale snapshot (no annotation, empty resourceVersion) arrives with
	// an aged-out claim: it must be skipped, not age-accepted.
	_, err = manager.ReportWorkflowResource(context.Background(), staleWorkflow)
	assert.Nil(t, err)
	claimed, err := manager.GetRun(run.UUID)
	require.Nil(t, err)
	assert.Equal(t, model.RuntimeStateRunning, claimed.State,
		"the live claimed generation must win over the stale terminal report")

	// A stale snapshot carrying persistedFinalState must not delete the
	// live retried workflow either: the fence runs before the deletion.
	staleFinal := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       liveWorkflow.ExecutionObjectMeta().UID,
			Labels: map[string]string{
				util.LabelKeyWorkflowRunId:               run.UUID,
				util.LabelKeyWorkflowPersistedFinalState: "true",
			},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})
	_, err = manager.ReportWorkflowResource(context.Background(), staleFinal)
	assert.Nil(t, err)
	_, err = wfClient.Get(context.Background(), run.K8SName, v1.GetOptions{})
	assert.Nil(t, err, "the live retried workflow must not be deleted by a stale persisted-final-state snapshot")
}

// Regression: expired-claim adoption must fire the plugin retry hook; the
// crashed retry never reached plugin notification, and skipping it leaves
// plugin-side (e.g. MLflow) runs terminal while the KFP retry runs.
func TestRetryRun_AdoptionFiresPluginRetryHook(t *testing.T) {
	store, manager, runDetail := initWithOneTimeFailedRun(t)
	defer store.Close()

	_, _, _, claimGeneration, claimNonce, claimErr := store.RunStore().ClaimRunForRetry(runDetail.UUID, false)
	require.NoError(t, claimErr)
	require.Equal(t, int64(1), claimGeneration)
	require.NotEmpty(t, claimNonce)
	_, err := store.DB().Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0, PluginsOutput = ? WHERE UUID = ?`,
		`{"mlflow":{"runId":"abc"}}`, runDetail.UUID)
	require.NoError(t, err)

	run, err := manager.GetRun(runDetail.UUID)
	require.NoError(t, err)
	execSpec, err := util.NewExecutionSpecJSON(util.ArgoWorkflow, []byte(run.WorkflowRuntimeManifest))
	require.NoError(t, err)
	require.NoError(t, execSpec.Decompress())
	retryExecSpec, _, err := execSpec.GenerateRetryExecution()
	require.NoError(t, err)
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryGeneration, "1")
	retryExecSpec.SetAnnotations(util.AnnotationKeyRetryClaimNonce, claimNonce)
	workflowClient := client.NewWorkflowClientFake()
	_, err = workflowClient.Create(context.Background(), retryExecSpec, v1.CreateOptions{})
	require.NoError(t, err)
	manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}
	dispatcher := &retryHookCountingDispatcher{}
	manager.pluginDispatcher = dispatcher

	require.NoError(t, manager.RetryRun(context.Background(), runDetail.UUID))
	assert.Equal(t, 1, dispatcher.onRunRetryCalls, "adoption must notify plugins exactly like a normal retry")
}

// Regression: a transient run-store read failure must fail closed — it must
// not skip the generation fence and fall through into persisted-final-state
// workflow deletion, which would delete the live retried workflow on the
// strength of a stale snapshot.
func TestReportWorkflowResource_RunStoreErrorFailsClosedBeforeDeletion(t *testing.T) {
	store, manager, run := initWithOneTimeRun(t)
	defer store.Close()

	staleFinal := util.NewWorkflow(&v1alpha1.Workflow{
		ObjectMeta: v1.ObjectMeta{
			Name:      run.K8SName,
			Namespace: "ns1",
			UID:       types.UID(run.UUID),
			Labels: map[string]string{
				util.LabelKeyWorkflowRunId:               run.UUID,
				util.LabelKeyWorkflowPersistedFinalState: "true",
			},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowFailed},
	})

	// Force GetRun to fail with a non-NotFound error.
	store.Close()

	_, err := manager.ReportWorkflowResource(context.Background(), staleFinal)
	require.Error(t, err)
	assert.False(t, util.IsUserErrorCodeMatch(err, codes.NotFound),
		"a run-store read failure must surface as an error, not be treated as run-not-found")
	assert.Contains(t, err.Error(), "before applying workflow report",
		"the error must come from the fail-closed guard, before the deletion path")

	// The decisive assertion: the workflow must still exist. The fake exec
	// client is independent of the closed database, so a deletion would
	// have gone through and be visible here.
	_, err = store.ExecClientFake.Execution("ns1").Get(context.Background(), run.K8SName, v1.GetOptions{})
	assert.Nil(t, err, "the workflow must not be deleted when the run-store read fails")
}

// --- ServiceAccount SAR authorization tests ---

func multiUserContext() context.Context {
	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	return metadata.NewIncomingContext(context.Background(), md)
}

func initWithExperimentAndUnauthorizedSAR(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Experiment) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	store.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	apiExperiment := &model.Experiment{Name: "e1", Namespace: "ns1"}
	experiment, err := manager.CreateExperiment(apiExperiment)
	require.Nil(t, err)
	return store, manager, experiment
}

func TestCreateRun_ServiceAccountSAR_MultiUserUnauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	_, err := manager.CreateRun(multiUserContext(), apiRun)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
}

func TestCreateRun_ServiceAccountSAR_MultiUserAuthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment := initWithExperiment(t)

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	run, err := manager.CreateRun(multiUserContext(), apiRun)
	require.Nil(t, err)
	assert.Equal(t, "custom-sa", run.ServiceAccount)
}

func TestCreateRun_ServiceAccountSAR_SingleUserSkipped(t *testing.T) {
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	run, err := manager.CreateRun(context.Background(), apiRun)
	require.Nil(t, err)
	assert.Equal(t, "custom-sa", run.ServiceAccount)
}

func TestCreateRun_ServiceAccountSAR_DefaultSASkipped(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: experiment.UUID,
	}
	run, err := manager.CreateRun(multiUserContext(), apiRun)
	require.Nil(t, err)
	assert.Equal(t, common.DefaultPipelineRunnerServiceAccount, run.ServiceAccount)
}

func TestCreateJob_ServiceAccountSAR_MultiUserUnauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	_, err := manager.CreateJob(multiUserContext(), job)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
}

func TestCreateJob_ServiceAccountSAR_MultiUserAuthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment := initWithExperiment(t)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	createdJob, err := manager.CreateJob(multiUserContext(), job)
	require.Nil(t, err)
	assert.Equal(t, "custom-sa", createdJob.ServiceAccount)
}

func TestCreateJob_ServiceAccountSAR_SingleUserSkipped(t *testing.T) {
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	createdJob, err := manager.CreateJob(context.Background(), job)
	require.Nil(t, err)
	assert.Equal(t, "custom-sa", createdJob.ServiceAccount)
}

func TestCreateJob_ServiceAccountSAR_DefaultSASkipped(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
		ExperimentId: experiment.UUID,
	}
	createdJob, err := manager.CreateJob(multiUserContext(), job)
	assert.Nil(t, err)
	assert.NotNil(t, createdJob)
}

// --- V2 pipeline spec SAR tests ---

func TestCreateRun_ServiceAccountSAR_V2Spec_MultiUserUnauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig: model.RuntimeConfig{
				Parameters: "{\"text\":\"world\"}",
			},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	_, err := manager.CreateRun(multiUserContext(), apiRun)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
}

func TestCreateJob_ServiceAccountSAR_V2Spec_MultiUserUnauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   "{\"text\":\"world\"}",
				PipelineRoot: "job-1-root",
			},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	_, err := manager.CreateJob(multiUserContext(), job)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
}

// --- Confused deputy: privileged SA name ---

func TestCreateRun_ServiceAccountSAR_ConfusedDeputy_PrivilegedSA(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "ds-pipeline-dspa",
	}
	_, err := manager.CreateRun(multiUserContext(), apiRun)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "not allowed")
}

func TestCreateJob_ServiceAccountSAR_ConfusedDeputy_PrivilegedSA(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "ds-pipeline-dspa",
	}
	_, err := manager.CreateJob(multiUserContext(), job)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "not allowed")
}

// --- SAR ResourceAttributes verification ---

type capturingSARClient struct {
	lastReview *authzv1.SubjectAccessReview
}

func (c *capturingSARClient) Create(_ context.Context, sar *authzv1.SubjectAccessReview, _ v1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	c.lastReview = sar
	return &authzv1.SubjectAccessReview{Status: authzv1.SubjectAccessReviewStatus{Allowed: true}}, nil
}

func initWithExperimentAndCapturingSAR(t *testing.T) (*FakeClientManager, *ResourceManager, *model.Experiment, *capturingSARClient) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	capturingClient := &capturingSARClient{}
	store.SubjectAccessReviewClientFake = capturingClient
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})
	apiExperiment := &model.Experiment{Name: "e1", Namespace: "ns1"}
	experiment, err := manager.CreateExperiment(apiExperiment)
	require.Nil(t, err)
	return store, manager, experiment, capturingClient
}

func TestCreateRun_ServiceAccountSAR_CorrectResourceAttributes(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "my-special-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment, capturingClient := initWithExperimentAndCapturingSAR(t)

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "my-special-sa",
	}
	_, err := manager.CreateRun(multiUserContext(), apiRun)
	require.Nil(t, err)

	require.NotNil(t, capturingClient.lastReview)
	attrs := capturingClient.lastReview.Spec.ResourceAttributes
	assert.Equal(t, common.RbacResourceVerbUse, attrs.Verb)
	assert.Equal(t, "serviceaccounts", attrs.Resource)
	assert.Equal(t, "my-special-sa", attrs.Name)
	assert.Equal(t, "ns1", attrs.Namespace)
}

// --- CreateJob allowlist bypass tests ---

func TestCreateJob_PipelineIdOnly_DisallowedSA_Rejected(t *testing.T) {
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	experiment, err := manager.CreateExperiment(&model.Experiment{Name: "e1", Namespace: "ns1"})
	require.Nil(t, err)

	p, _ := manager.CreatePipeline(createPipeline("p1", "", "ns1"))
	pv := createPipelineVersion(
		p.UUID, "p1/v1", "v1", "",
		v2SpecHelloWorld,
		"", "ns1",
	)
	_, err = manager.CreatePipelineVersion(pv)
	require.Nil(t, err)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineId: p.UUID,
			RuntimeConfig: model.RuntimeConfig{
				Parameters: "{\"text\":\"world\"}",
			},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "disallowed-sa",
	}
	_, err = manager.CreateJob(context.Background(), job)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "not allowed")
}

func TestCreateJob_PipelineIdOnly_AllowedSA_Succeeds(t *testing.T) {
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")
	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	experiment, err := manager.CreateExperiment(&model.Experiment{Name: "e1", Namespace: "ns1"})
	require.Nil(t, err)

	p, _ := manager.CreatePipeline(createPipeline("p1", "", "ns1"))
	pv := createPipelineVersion(p.UUID, "p1/v1", "v1", "", v2SpecHelloWorld, "", "ns1")
	_, err = manager.CreatePipelineVersion(pv)
	require.Nil(t, err)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineId: p.UUID,
			RuntimeConfig: model.RuntimeConfig{
				Parameters: "{\"text\":\"world\"}",
			},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	createdJob, err := manager.CreateJob(context.Background(), job)
	require.Nil(t, err)
	assert.Equal(t, "custom-sa", createdJob.ServiceAccount)
}

func TestCreateJob_PipelineIdOnly_SAR_MultiUserUnauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	store.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	experiment, err := manager.CreateExperiment(&model.Experiment{Name: "e1", Namespace: "ns1"})
	require.Nil(t, err)

	p, _ := manager.CreatePipeline(createPipeline("p1", "", "ns1"))
	pv := createPipelineVersion(p.UUID, "p1/v1", "v1", "", v2SpecHelloWorld, "", "ns1")
	_, err = manager.CreatePipelineVersion(pv)
	require.Nil(t, err)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineId: p.UUID,
			RuntimeConfig: model.RuntimeConfig{
				Parameters: "{\"text\":\"world\"}",
			},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	_, err = manager.CreateJob(multiUserContext(), job)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
}

func TestCreateJob_ServiceAccountSAR_CorrectResourceAttributes(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "my-special-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	_, manager, experiment, capturingClient := initWithExperimentAndCapturingSAR(t)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "my-special-sa",
	}
	_, err := manager.CreateJob(multiUserContext(), job)
	require.Nil(t, err)

	require.NotNil(t, capturingClient.lastReview)
	attrs := capturingClient.lastReview.Spec.ResourceAttributes
	assert.Equal(t, common.RbacResourceVerbUse, attrs.Verb)
	assert.Equal(t, "serviceaccounts", attrs.Resource)
	assert.Equal(t, "my-special-sa", attrs.Name)
	assert.Equal(t, "ns1", attrs.Namespace)
}

func TestCreateRun_ServiceAccountSAR_DefaultSA_NotCalled(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	_, manager, experiment, capturingClient := initWithExperimentAndCapturingSAR(t)

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: experiment.UUID,
	}
	run, err := manager.CreateRun(multiUserContext(), apiRun)
	require.Nil(t, err)
	assert.Equal(t, common.DefaultPipelineRunnerServiceAccount, run.ServiceAccount)
	assert.Nil(t, capturingClient.lastReview)
}

// --- PipelineVersionId path SA authorization ---

func TestCreateJob_PipelineVersionId_SAR_MultiUserUnauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	initEnvVars()
	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	store.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	experiment, err := manager.CreateExperiment(&model.Experiment{Name: "e1", Namespace: "ns1"})
	require.Nil(t, err)

	p, _ := manager.CreatePipeline(createPipeline("p1", "", "ns1"))
	pv := createPipelineVersion(p.UUID, "p1/v1", "v1", "", v2SpecHelloWorld, "", "ns1")
	version, err := manager.CreatePipelineVersion(pv)
	require.Nil(t, err)

	job := &model.Job{
		DisplayName: "j1",
		Enabled:     true,
		PipelineSpec: model.PipelineSpec{
			PipelineVersionId: version.UUID,
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   "{\"text\":\"world\"}",
				PipelineRoot: "job-1-root",
			},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	_, err = manager.CreateJob(multiUserContext(), job)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
}

// --- Unauthorized request must not create k8s resources ---

func TestCreateRun_ServiceAccountSAR_Unauthorized_NoWorkflowCreated(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "custom-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	store, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId:   experiment.UUID,
		ServiceAccount: "custom-sa",
	}
	_, err := manager.CreateRun(multiUserContext(), apiRun)
	require.NotNil(t, err)
	assert.Equal(t, 0, store.ExecClientFake.GetWorkflowCount(), "no Workflow CRD should be created when SA authorization fails")
}

func pipelineSpecWithTemplateServiceAccount(t *testing.T, serviceAccount string) model.PipelineSpec {
	t.Helper()
	viper.Set(common.CompiledPipelineSpecPatch, fmt.Sprintf(`{"templateDefaults":{"serviceAccountName":%q}}`, serviceAccount))
	t.Cleanup(func() { viper.Set(common.CompiledPipelineSpecPatch, "") })
	return model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}}
}

func TestCreateRun_ServiceAccountSAR_TemplateSA_Unauthorized_NoWorkflowCreated(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "nested-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	store, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)
	defer store.Close()

	_, err := manager.CreateRun(multiUserContext(), &model.Run{
		DisplayName:  "run1",
		PipelineSpec: pipelineSpecWithTemplateServiceAccount(t, "nested-sa"),
		ExperimentId: experiment.UUID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
	assert.Zero(t, store.ExecClientFake.GetWorkflowCount(), "no Workflow CRD should be created when a template SA is unauthorized")
}

func TestCreateRun_ServiceAccountSAR_PluginMutationUnauthorized_CleansUpPlugins(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "plugin-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	store, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)
	defer store.Close()
	dispatcher := &serviceAccountMutatingDispatcher{
		output: apiservermlflow.SuccessfulPluginOutput("exp-1", "experiment", "parent-run-1", "https://mlflow.example/runs/parent-run-1"),
	}
	manager.pluginDispatcher = dispatcher

	run := &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	}
	_, err := manager.CreateRun(multiUserContext(), run)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Unauthorized")
	assert.Zero(t, store.ExecClientFake.GetWorkflowCount(), "no Workflow CRD should be created after an unauthorized plugin mutation")
	require.NotEmpty(t, run.UUID)
	_, err = manager.GetRun(run.UUID)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "a rejected run should not be persisted")
	assert.Empty(t, dispatcher.endedRuns, "cleanup of a rejected creation must not go through OnRunEnd, which persists plugin output")
	require.Len(t, dispatcher.rejectedRuns, 1, "plugin resources must be cleaned up after post-hook authorization fails")
	assertRejectedRunOutput(t, run.UUID, dispatcher.output, dispatcher.rejectedRuns[0])
}

// runtimeEnvFailingDispatcher records plugin output for a created parent and
// then fails, like a dispatcher whose runtime env injection failed.
type runtimeEnvFailingDispatcher struct {
	apiserverPlugins.NoOpDispatcher
	output       *apiv2.PluginOutput
	err          error
	endedRuns    []*apiserverPlugins.PersistedRun
	rejectedRuns []*apiserverPlugins.PendingRun
}

func (runtimeEnvFailingDispatcher) PluginsRegistered() bool {
	return true
}

func (d *runtimeEnvFailingDispatcher) OnBeforeRunCreation(_ context.Context, run *apiserverPlugins.PendingRun, _ util.ExecutionSpec) error {
	if d.output != nil {
		if err := apiserverPlugins.SetPendingRunPluginOutput(run, apiservermlflow.PluginName, d.output); err != nil {
			return err
		}
	}
	return d.err
}

func (d *runtimeEnvFailingDispatcher) OnRunEnd(_ context.Context, run *apiserverPlugins.PersistedRun) bool {
	d.endedRuns = append(d.endedRuns, run)
	return true
}

func (d *runtimeEnvFailingDispatcher) OnRunCreationRejected(_ context.Context, run *apiserverPlugins.PendingRun) error {
	d.rejectedRuns = append(d.rejectedRuns, run)
	return nil
}

func TestCreateRun_PluginRuntimeEnvInjectionFailure_CleansUpPlugins(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	dispatcher := &runtimeEnvFailingDispatcher{
		output: apiservermlflow.SuccessfulPluginOutput("exp-1", "experiment", "parent-run-1", "https://mlflow.example/runs/parent-run-1"),
		err:    fmt.Errorf("failed to inject MLflow runtime env for run %q: template %q has invalid runtime_args; recompile the pipeline", "run", "driver-plugin"),
	}
	manager.pluginDispatcher = dispatcher

	run := &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	}
	_, err := manager.CreateRun(context.Background(), run)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to inject MLflow runtime env")
	assert.Zero(t, store.ExecClientFake.GetWorkflowCount(), "no Workflow should be created when runtime env injection fails")
	require.NotEmpty(t, run.UUID)
	_, err = manager.GetRun(run.UUID)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "a rejected run should not be persisted")
	assert.Empty(t, dispatcher.endedRuns, "cleanup of a rejected creation must not go through OnRunEnd, which persists plugin output")
	require.Len(t, dispatcher.rejectedRuns, 1, "plugin resources created before the failure must be cleaned up")
	assertRejectedRunOutput(t, run.UUID, dispatcher.output, dispatcher.rejectedRuns[0])
}

// createResultWorkflowClient returns err from Create, after storing the
// Workflow when stored is true (the API server persisted it but the response
// was lost).
type createResultWorkflowClient struct {
	*client.FakeWorkflowClient
	stored  bool
	err     error
	created util.ExecutionSpec
}

func (c *createResultWorkflowClient) Create(ctx context.Context, execSpec util.ExecutionSpec, opts v1.CreateOptions) (util.ExecutionSpec, error) {
	if c.stored {
		created, err := c.FakeWorkflowClient.Create(ctx, execSpec, opts)
		if err != nil {
			return nil, err
		}
		c.created = created
	}
	return nil, c.err
}

func TestCreateRun_WorkflowCreateFailure_CleansUpPluginsOnlyOnConfirmedRejection(t *testing.T) {
	workflows := schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}
	tests := []struct {
		name         string
		stored       bool
		err          error
		wantRejected bool
	}{
		{name: "lost response", stored: true, err: io.ErrUnexpectedEOF},
		{name: "server timeout", stored: true, err: apierrors.NewServerTimeout(workflows, "create", 1)},
		{name: "internal error", err: apierrors.NewInternalError(errors.New("etcd unavailable"))},
		{name: "forbidden", err: apierrors.NewForbidden(workflows, "", errors.New("denied")), wantRejected: true},
		{name: "invalid", err: apierrors.NewInvalid(schema.GroupKind{Group: "argoproj.io", Kind: "Workflow"}, "", nil), wantRejected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, manager, experiment := initWithExperiment(t)
			defer store.Close()
			dispatcher := &runtimeEnvFailingDispatcher{
				output: apiservermlflow.SuccessfulPluginOutput("exp-1", "experiment", "parent-run-1", "https://mlflow.example/runs/parent-run-1"),
			}
			manager.pluginDispatcher = dispatcher
			workflowClient := &createResultWorkflowClient{FakeWorkflowClient: client.NewWorkflowClientFake(), stored: tt.stored, err: tt.err}
			manager.execClient = &retryWorkflowExecClient{workflowClient: workflowClient}

			run := &model.Run{
				DisplayName:  "run1",
				PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
				ExperimentId: experiment.UUID,
			}
			_, err := manager.CreateRun(context.Background(), run)
			require.Error(t, err)
			if tt.stored {
				require.NotNil(t, workflowClient.created)
				_, err := workflowClient.Get(context.Background(), workflowClient.created.ExecutionName(), v1.GetOptions{})
				require.NoError(t, err, "the Workflow created before the error must still be live")
			}
			assert.Empty(t, dispatcher.endedRuns)
			if !tt.wantRejected {
				assert.Empty(t, dispatcher.rejectedRuns, "the parent of a Workflow that may exist must stay open")
				return
			}
			require.Len(t, dispatcher.rejectedRuns, 1, "a confirmed rejection must clean up the created parent")
			assertRejectedRunOutput(t, run.UUID, dispatcher.output, dispatcher.rejectedRuns[0])
		})
	}
}

func assertRejectedRunOutput(t *testing.T, runID string, want *apiv2.PluginOutput, rejected *apiserverPlugins.PendingRun) {
	t.Helper()
	assert.Equal(t, runID, rejected.RunID)
	outputs, err := apiserverPlugins.DeserializePluginsOutput((*model.LargeText)(rejected.PluginsOutput))
	require.NoError(t, err)
	assert.True(t, proto.Equal(want, outputs[apiservermlflow.PluginName]), "cleanup must receive the output identifying the plugin resources")
}

func TestCreateRun_PluginInputValidationFailure_SkipsPluginCleanup(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()
	dispatcher := &runtimeEnvFailingDispatcher{
		err: util.NewBadRequestError(fmt.Errorf("invalid input"), "Failed to create a run due to invalid MLflow plugin input"),
	}
	manager.pluginDispatcher = dispatcher

	run := &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	}
	_, err := manager.CreateRun(context.Background(), run)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid MLflow plugin input")
	assert.Zero(t, store.ExecClientFake.GetWorkflowCount())
	assert.Empty(t, dispatcher.endedRuns, "nothing was created, so there is nothing to clean up")
	assert.Empty(t, dispatcher.rejectedRuns, "nothing was created, so there is nothing to clean up")
}

func TestCreateJob_ServiceAccountSAR_TemplateSA_Unauthorized_NoScheduledWorkflowCreated(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")
	viper.Set(common.AllowedServiceAccountsFlag, "nested-sa")
	defer viper.Set(common.AllowedServiceAccountsFlag, "")

	tests := []struct {
		name, mode string
	}{
		{name: "pinned workflow", mode: "pinned"},
		{name: "pinned workflow with plugins", mode: "plugins"},
		{name: "latest pipeline version", mode: "latest"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)
			defer store.Close()
			if tt.mode == "plugins" {
				manager.pluginDispatcher = &countingTerminalReportDispatcher{}
			}
			pipelineSpec := pipelineSpecWithTemplateServiceAccount(t, "nested-sa")
			if tt.mode == "latest" {
				pipeline, err := manager.CreatePipeline(createPipeline("p1", "", "ns1"))
				require.NoError(t, err)
				_, err = manager.CreatePipelineVersion(createPipelineVersion(
					pipeline.UUID, "p1/v1", "v1", "", string(pipelineSpec.PipelineSpecManifest), "", "ns1",
				))
				require.NoError(t, err)
				pipelineSpec = model.PipelineSpec{PipelineId: pipeline.UUID}
			}

			_, err := manager.CreateJob(multiUserContext(), &model.Job{
				DisplayName:  "j1",
				Enabled:      true,
				PipelineSpec: pipelineSpec,
				ExperimentId: experiment.UUID,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "Unauthorized")
			_, getErr := store.SwfClient().ScheduledWorkflow("ns1").Get(context.Background(), "job-", v1.GetOptions{})
			assert.True(t, apierrors.IsNotFound(getErr), "no ScheduledWorkflow CRD should be created when a template SA is unauthorized")
		})
	}
}

func TestCreateRun_ParameterizedPodSpecPatch_NoWorkflowCreated(t *testing.T) {
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()

	viper.Set(common.CompiledPipelineSpecPatch, `{"podSpecPatch":"{\"serviceAccountName\":\"{{workflow.parameters.param1}}\"}"}`)
	t.Cleanup(func() { viper.Set(common.CompiledPipelineSpecPatch, "") })
	_, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName:  "run1",
		PipelineSpec: model.PipelineSpec{PipelineSpecManifest: model.LargeText(v2SpecHelloWorld), RuntimeConfig: model.RuntimeConfig{Parameters: `{"text":"world"}`}},
		ExperimentId: experiment.UUID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "podSpecPatch contains a template expression")
	assert.Zero(t, store.ExecClientFake.GetWorkflowCount(), "no Workflow CRD should be created when a podSpecPatch cannot be authorized")
}

func TestCreateRun_V2ExternalTemplateReference_NoWorkflowCreated(t *testing.T) {
	viper.Set(common.CompiledPipelineSpecPatch, `{"workflowTemplateRef":{"name":"external"}}`)
	defer viper.Set(common.CompiledPipelineSpecPatch, "")
	store, manager, experiment := initWithExperiment(t)
	defer store.Close()

	_, err := manager.CreateRun(context.Background(), &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(v2SpecHelloWorld),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: experiment.UUID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "external workflow template references")
	assert.Zero(t, store.ExecClientFake.GetWorkflowCount())
}

// --- SA embedded in workflow spec ---

func TestCreateRun_RejectsArgoEmbeddedServiceAccount(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	_, manager, experiment := initWithExperimentAndUnauthorizedSAR(t)

	workflowWithEmbeddedSA := util.NewWorkflow(&v1alpha1.Workflow{
		TypeMeta:   v1.TypeMeta{APIVersion: "argoproj.io/v1alpha1", Kind: "Workflow"},
		ObjectMeta: v1.ObjectMeta{Name: "hello-world-0", UID: "workflow1", Namespace: "ns1"},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint:         "testy",
			ServiceAccountName: "evil-sa",
			Templates: []v1alpha1.Template{{
				Name: "testy",
				Container: &corev1.Container{
					Image:   "docker/whalesay",
					Command: []string{"cowsay"},
					Args:    []string{"hello world"},
				},
			}},
			Arguments: v1alpha1.Arguments{Parameters: []v1alpha1.Parameter{{Name: "param1"}}},
		},
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
	})

	apiRun := &model.Run{
		DisplayName: "run1",
		PipelineSpec: model.PipelineSpec{
			PipelineSpecManifest: model.LargeText(workflowWithEmbeddedSA.ToStringForStore()),
			RuntimeConfig:        model.RuntimeConfig{Parameters: `{"text":"world"}`},
		},
		ExperimentId: experiment.UUID,
	}
	_, err := manager.CreateRun(multiUserContext(), apiRun)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "Argo Workflow pipelines are no longer supported")
	assert.Contains(t, err.Error(), "rewrite the pipeline with the KFP v2 SDK and upload compiled PipelineSpec IR YAML")
}

func TestLifecycleMessageForTask_MatchesPodName(t *testing.T) {
	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "executor-pod", Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)
	task := &model.Task{Name: "train", Pods: pods}
	nodes := map[string]util.NodeStatus{
		"node-1": {ID: "executor-pod", DisplayName: "system-container-impl", State: "Pending"},
	}
	resolved := map[string]string{"node-1": `Back-off pulling image "bad"`}
	msg, _, matched := lifecycleMessageForTask(task, nodes, resolved, nil)
	assert.True(t, matched)
	assert.Equal(t, `Back-off pulling image "bad"`, msg)
}

func TestLifecycleMessageForTask_NoPodNamesNoMatch(t *testing.T) {
	// A task with no recorded pods should never match even if DisplayName overlaps.
	task := &model.Task{Name: "train", DisplayName: "train"}
	nodes := map[string]util.NodeStatus{
		"parent": {ID: "parent", DisplayName: "train", State: "Running"},
	}
	resolved := map[string]string{"parent": "ImagePullBackOff"}
	_, _, matched := lifecycleMessageForTask(task, nodes, resolved, nil)
	assert.False(t, matched)
}

func TestLifecycleMessageForTask_LoopIterationIsolated(t *testing.T) {
	// Only the failing iteration's pod should be attributed; the healthy iteration must not
	// inherit the aggregate node's message via DisplayName.
	failPods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "loop-pod-0", Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)
	healthyPods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "loop-pod-1", Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)
	failTask := &model.Task{Name: "loop(0)", DisplayName: "loop", Pods: failPods}
	healthyTask := &model.Task{Name: "loop(1)", DisplayName: "loop", Pods: healthyPods}
	nodes := map[string]util.NodeStatus{
		"node-0": {ID: "loop-pod-0", DisplayName: "loop(0)", State: "Failed"},
		"node-1": {ID: "loop-pod-1", DisplayName: "loop(1)", State: "Running"},
	}
	resolved := map[string]string{"node-0": "ImagePullBackOff", "node-1": ""}

	msg0, _, matched0 := lifecycleMessageForTask(failTask, nodes, resolved, nil)
	assert.True(t, matched0)
	assert.Equal(t, "ImagePullBackOff", msg0)

	msg1, _, matched1 := lifecycleMessageForTask(healthyTask, nodes, resolved, nil)
	assert.True(t, matched1)
	assert.Equal(t, "", msg1)
}

func TestLifecycleMessageForTask_Unmatched(t *testing.T) {
	task := &model.Task{Name: "other"}
	nodes := map[string]util.NodeStatus{
		"node-1": {ID: "executor-pod", DisplayName: "train", State: "Pending"},
	}
	resolved := map[string]string{"node-1": "ImagePullBackOff"}
	_, _, matched := lifecycleMessageForTask(task, nodes, resolved, nil)
	assert.False(t, matched)
}

func TestLifecycleMessageForTask_MatchedEmptyClears(t *testing.T) {
	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "executor-pod", Type: apiv2.PipelineTask_EXECUTOR,
	}})
	require.NoError(t, err)
	lm := model.LargeText("old")
	task := &model.Task{Name: "train", Pods: pods, LifecycleMessage: &lm}
	nodes := map[string]util.NodeStatus{
		"node-1": {ID: "executor-pod", DisplayName: "train", State: "Running"},
	}
	resolved := map[string]string{"node-1": ""}
	msg, _, matched := lifecycleMessageForTask(task, nodes, resolved, nil)
	assert.True(t, matched)
	assert.Equal(t, "", msg)
}

// stuckPodNodes reproduces the node layout observed on a cluster running the Argo executor plugin
// (lifecycle-demo run with bad-image, too-big, oom and healthy tasks). Every task X is a Retry node
// X -> DAG X(0) -> Retry "executor" -> Pod "executor(0)". The driver runs in a shared agent pod, so
// tasks only know that pod until the launcher registers the executor pod.
// Node messages as Argo recorded them for the stuck pods (oom is cut after the first log line).
const (
	imagePullMsg     = `ImagePullBackOff: Back-off pulling image "ghcr.io/example/does-not-exist:v1": ErrImagePull: failed to authorize: 403 Forbidden`
	unschedulableMsg = "Unschedulable: 0/1 nodes are available: 1 Insufficient cpu, 1 Insufficient memory. preemption: 0/1 nodes are available: 1 Preemption is not helpful for scheduling."
	oomMsg           = `main: OOMKilled (exit code 137): time=2026-10-21T07:32:22.993Z level=INFO msg="capturing logs" argo=true`
)

func stuckPodNodes() map[string]util.NodeStatus {
	node := func(podName, name, typ, state, msg string, children ...string) util.NodeStatus {
		return util.NodeStatus{ID: podName, DisplayName: name, Type: typ, State: state, Message: msg, Children: children}
	}
	return map[string]util.NodeStatus{
		"wf-3900577527": node("wf-3900577527", "bad-image", "Retry", "Running", "", "wf-482333034"),
		"wf-482333034":  node("wf-482333034", "bad-image(0)", "DAG", "Running", "", "wf-1006740785"),
		"wf-1006740785": node("wf-1006740785", "executor", "Retry", "Running", "", "wf-1686722696"),
		"wf-1686722696": node("wf-system-container-impl-1686722696", "executor(0)", "Pod", "Pending", imagePullMsg),

		"wf-2928705689": node("wf-2928705689", "too-big", "Retry", "Running", "", "wf-573542336"),
		"wf-573542336":  node("wf-573542336", "too-big(0)", "DAG", "Running", "", "wf-229472491"),
		"wf-229472491":  node("wf-229472491", "executor", "Retry", "Running", "", "wf-3170731494"),
		"wf-3170731494": node("wf-system-container-impl-3170731494", "executor(0)", "Pod", "Pending", unschedulableMsg),

		"wf-1972745417": node("wf-1972745417", "oom", "Retry", "Failed", "", "wf-3607370928"),
		"wf-3607370928": node("wf-3607370928", "oom(0)", "DAG", "Failed", "", "wf-1977730939"),
		"wf-1977730939": node("wf-1977730939", "executor", "Retry", "Failed", "", "wf-1290726390"),
		"wf-1290726390": node("wf-system-container-impl-1290726390", "executor(0)", "Pod", "Failed", oomMsg),

		"wf-3306674949": node("wf-3306674949", "healthy", "Retry", "Succeeded", "", "wf-2211654756"),
		"wf-2211654756": node("wf-2211654756", "healthy(0)", "DAG", "Succeeded", "", "wf-68694215"),
		"wf-68694215":   node("wf-68694215", "executor", "Retry", "Succeeded", "", "wf-3163576314"),
		"wf-3163576314": node("wf-system-container-impl-3163576314", "executor(0)", "Pod", "Succeeded", ""),
	}
}

func agentOnlyTask(t *testing.T, name string) *model.Task {
	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{{
		Name: "wf-1340600742-agent", Type: apiv2.PipelineTask_DRIVER,
	}})
	require.NoError(t, err)
	return &model.Task{Name: name, Pods: pods}
}

func TestLifecycleMessageForTask_StuckPodMatchedThroughTaskNode(t *testing.T) {
	nodes := stuckPodNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tests := []struct {
		task  string
		want  string
		phase string
	}{
		{"bad-image", imagePullMsg, "Running"},
		{"too-big", unschedulableMsg, "Running"},
		{"oom", oomMsg, "Failed"},
		{"healthy", "", "Succeeded"},
	}
	for _, tc := range tests {
		t.Run(tc.task, func(t *testing.T) {
			msg, phase, matched := lifecycleMessageForTask(agentOnlyTask(t, tc.task), nodes, resolved, nil)
			assert.True(t, matched)
			assert.Equal(t, tc.want, msg)
			assert.Equal(t, tc.phase, phase)
		})
	}
}

func TestLifecycleMessageForTask_PodNameMatchWinsOverTaskNode(t *testing.T) {
	nodes := stuckPodNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	pods, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskPod{
		{Name: "wf-1340600742-agent", Type: apiv2.PipelineTask_DRIVER},
		{Name: "wf-system-container-impl-1686722696", Type: apiv2.PipelineTask_EXECUTOR},
	})
	require.NoError(t, err)
	msg, _, matched := lifecycleMessageForTask(&model.Task{Name: "bad-image", Pods: pods}, nodes, resolved, nil)
	assert.True(t, matched)
	assert.Equal(t, imagePullMsg, msg)
}

func TestLifecycleMessageForTask_TaskNodeLeavesAmbiguousNameUnmatched(t *testing.T) {
	// The same task name in two sub-DAGs must not be attributed to either node.
	nodes := stuckPodNodes()
	nodes["other-bad-image"] = util.NodeStatus{ID: "other-bad-image", DisplayName: "bad-image", Type: "Retry", State: "Running"}
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	_, _, matched := lifecycleMessageForTask(agentOnlyTask(t, "bad-image"), nodes, resolved, nil)
	assert.False(t, matched)
}

// scopedTask is an agent-only task that sits under parentUUID, as tasks do inside a sub-DAG.
func scopedTask(t *testing.T, uuid, name, parentUUID string) *model.Task {
	task := agentOnlyTask(t, name)
	task.UUID = uuid
	if parentUUID != "" {
		task.ParentTaskUUID = &parentUUID
	}
	return task
}

// twoSubDAGNodes has the same group name in two sub-DAGs. Only the group in branch-b ran and got
// stuck on an image pull. The copy in branch-a was skipped, so it has no node of its own.
// BoundaryID mirrors how Argo actually nests these, including both compiler-inserted wrappers:
// the entrypoint DAG's own Retry (workflow/workflow0) and, inside that, the reserved "root" task
// (root/root0) that argocompiler/dag.go's entrypoint always invokes. branch-a and branch-b are
// top-level, so their BoundaryID is root0, not empty; group-b and its attempt sit inside branch-b's
// DAG attempt, branch-b0, so that is their BoundaryID.
func twoSubDAGNodes() map[string]util.NodeStatus {
	return map[string]util.NodeStatus{
		"workflow":  {ID: "workflow", DisplayName: "my-pipeline-run", Type: "Retry", State: "Running", Children: []string{"workflow0"}},
		"workflow0": {ID: "workflow0", DisplayName: "my-pipeline-run(0)", Type: "DAG", State: "Running", Children: []string{"root"}},
		"root":      {ID: "root", DisplayName: "root", Type: "Retry", State: "Running", Children: []string{"root0"}, BoundaryID: "workflow0"},
		"root0":     {ID: "root0", DisplayName: "root(0)", Type: "DAG", State: "Running", Children: []string{"branch-a", "branch-b"}, BoundaryID: "workflow0"},
		"branch-a":  {ID: "branch-a", DisplayName: "branch-a", Type: "Retry", State: "Succeeded", Children: []string{"branch-a0"}, BoundaryID: "root0"},
		"branch-a0": {ID: "branch-a0", DisplayName: "branch-a(0)", Type: "DAG", State: "Succeeded", BoundaryID: "root0"},
		"branch-b":  {ID: "branch-b", DisplayName: "branch-b", Type: "Retry", State: "Running", Children: []string{"branch-b0"}, BoundaryID: "root0"},
		"branch-b0": {ID: "branch-b0", DisplayName: "branch-b(0)", Type: "DAG", State: "Running", Children: []string{"group-b"}, BoundaryID: "root0"},
		"group-b":   {ID: "group-b", DisplayName: "condition-1", Type: "Retry", State: "Running", Children: []string{"pod-b"}, BoundaryID: "branch-b0"},
		"pod-b":     {ID: "wf-pod-b", DisplayName: "condition-1(0)", Type: "Pod", State: "Pending", Message: imagePullMsg, BoundaryID: "branch-b0"},
	}
}

// siblingDependencyNodes models the Children edge Argo adds for task dependencies: b depends on
// a, so a's last attempt (a0) lists b's Retry node as a child, even though b is not nested under
// a. Both a and b are top-level, so their BoundaryID is root0, the reserved "root" task's DAG
// attempt that sits inside the entrypoint's own wrapper (workflow/workflow0), not empty.
func siblingDependencyNodes() map[string]util.NodeStatus {
	return map[string]util.NodeStatus{
		"workflow":  {ID: "workflow", DisplayName: "my-pipeline-run", Type: "Retry", State: "Running", Children: []string{"workflow0"}},
		"workflow0": {ID: "workflow0", DisplayName: "my-pipeline-run(0)", Type: "DAG", State: "Running", Children: []string{"root"}},
		"root":      {ID: "root", DisplayName: "root", Type: "Retry", State: "Running", Children: []string{"root0"}, BoundaryID: "workflow0"},
		"root0":     {ID: "root0", DisplayName: "root(0)", Type: "DAG", State: "Running", Children: []string{"a", "b"}, BoundaryID: "workflow0"},
		"a":         {ID: "a", DisplayName: "a", Type: "Retry", State: "Succeeded", Children: []string{"a0"}, BoundaryID: "root0"},
		"a0":        {ID: "a0", DisplayName: "a(0)", Type: "DAG", State: "Succeeded", Children: []string{"b"}, BoundaryID: "root0"},
		"b":         {ID: "b", DisplayName: "b", Type: "Retry", State: "Pending", Children: []string{"wf-pod-b"}, BoundaryID: "root0"},
		"wf-pod-b":  {ID: "wf-pod-b", DisplayName: "b(0)", Type: "Pod", State: "Pending", Message: imagePullMsg, BoundaryID: "root0"},
	}
}

// rootWrapperNodes models both compiler-inserted wrappers Jeff's review identified: the
// entrypoint DAG's own Retry (workflow/workflow0), and, inside that, the reserved "root" task
// (root/root0) that argocompiler/dag.go's entrypoint template always invokes before reaching the
// pipeline's real root DAG. Top-level tasks are therefore not hanging off nothing: their
// BoundaryID is root0, not empty, same as any other nested task. branch/nested mirror that same
// wrapping one level deeper, inside branch's own sub-DAG, to cover a nested task exhausting its
// own scope and then meeting both wrappers.
func rootWrapperNodes() map[string]util.NodeStatus {
	return map[string]util.NodeStatus{
		"workflow":      {ID: "workflow", DisplayName: "my-pipeline-run", Type: "Retry", State: "Running", Children: []string{"workflow0"}},
		"workflow0":     {ID: "workflow0", DisplayName: "my-pipeline-run(0)", Type: "DAG", State: "Running", Children: []string{"root"}},
		"root":          {ID: "root", DisplayName: "root", Type: "Retry", State: "Running", Children: []string{"root0"}, BoundaryID: "workflow0"},
		"root0":         {ID: "root0", DisplayName: "root(0)", Type: "DAG", State: "Running", Children: []string{"top", "branch"}, BoundaryID: "workflow0"},
		"top":           {ID: "top", DisplayName: "top", Type: "Retry", State: "Running", Children: []string{"wf-pod-top"}, BoundaryID: "root0"},
		"wf-pod-top":    {ID: "wf-pod-top", DisplayName: "top(0)", Type: "Pod", State: "Pending", Message: imagePullMsg, BoundaryID: "root0"},
		"branch":        {ID: "branch", DisplayName: "branch", Type: "Retry", State: "Running", Children: []string{"branch0"}, BoundaryID: "root0"},
		"branch0":       {ID: "branch0", DisplayName: "branch(0)", Type: "DAG", State: "Running", Children: []string{"nested"}, BoundaryID: "root0"},
		"nested":        {ID: "nested", DisplayName: "nested", Type: "Retry", State: "Running", Children: []string{"wf-pod-nested"}, BoundaryID: "branch0"},
		"wf-pod-nested": {ID: "wf-pod-nested", DisplayName: "nested(0)", Type: "Pod", State: "Pending", Message: imagePullMsg, BoundaryID: "branch0"},
	}
}

func twoSubDAGTasks(t *testing.T) map[string]*model.Task {
	return map[string]*model.Task{
		"root":    {UUID: "root", Name: "root"},
		"a":       scopedTask(t, "a", "branch-a", "root"),
		"b":       scopedTask(t, "b", "branch-b", "root"),
		"skipped": scopedTask(t, "skipped", "condition-1", "a"),
		"running": scopedTask(t, "running", "condition-1", "b"),
	}
}

func TestLifecycleMessageForTask_TaskNodeStaysInItsOwnSubDAG(t *testing.T) {
	nodes := twoSubDAGNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := twoSubDAGTasks(t)

	// The task that ran in branch-b gets the failure.
	msg, phase, matched := lifecycleMessageForTask(tasks["running"], nodes, resolved, tasks)
	assert.True(t, matched)
	assert.Equal(t, imagePullMsg, msg)
	assert.Equal(t, "Running", phase)

	// The skipped copy in branch-a shares the name but not the scope, so it is not attributed to
	// the node in branch-b.
	_, _, matched = lifecycleMessageForTask(tasks["skipped"], nodes, resolved, tasks)
	assert.False(t, matched)
}

func TestLifecycleMessageForTask_TopLevelTaskMatchesWithRootInRun(t *testing.T) {
	// Top-level tasks hang off the root DAG task, which adds no scope.
	nodes := stuckPodNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := map[string]*model.Task{
		"root":      {UUID: "root", Name: "root"},
		"bad-image": scopedTask(t, "bad-image", "bad-image", "root"),
	}
	msg, _, matched := lifecycleMessageForTask(tasks["bad-image"], nodes, resolved, tasks)
	assert.True(t, matched)
	assert.Equal(t, imagePullMsg, msg)
}

func TestLifecycleMessageForTask_TopLevelSkippedTaskNotMatchedByNestedSameName(t *testing.T) {
	// condition-1 at the top level was skipped and has no node of its own. group-b, nested inside
	// branch-b, happens to share that display name. An empty scope must not make this an
	// unconditional match: the skipped task's scope has nothing in common with group-b's real
	// enclosing chain (branch-b), so it must stay unmatched.
	nodes := twoSubDAGNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := map[string]*model.Task{
		"root":      {UUID: "root", Name: "root"},
		"condition": scopedTask(t, "condition", "condition-1", "root"),
	}
	_, _, matched := lifecycleMessageForTask(tasks["condition"], nodes, resolved, tasks)
	assert.False(t, matched)
}

func TestLifecycleMessageForTask_TopLevelTaskNotMisplacedByDependencyEdge(t *testing.T) {
	// Argo also stores dependency ordering as a Children edge, from a predecessor's last attempt
	// to the dependent task's Retry node. That edge is not containment: b depends on a, but both
	// are top-level, so b's own stuck pod must still resolve as top-level rather than as nested
	// under a.
	nodes := siblingDependencyNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := map[string]*model.Task{
		"root": {UUID: "root", Name: "root"},
		"a":    scopedTask(t, "a", "a", "root"),
		"b":    scopedTask(t, "b", "b", "root"),
	}
	msg, _, matched := lifecycleMessageForTask(tasks["b"], nodes, resolved, tasks)
	assert.True(t, matched)
	assert.Equal(t, imagePullMsg, msg)
}

// TestLifecycleMessageForTask_TopLevelTaskMatchesThroughCompilerRootWrapper and its nested
// counterpart below are the regression Jeff asked for on PR #15009's [P1] finding: a focused
// check against a topology containing the compiler's root Retry wrapper, which fails without the
// root-wrapper exception in nodeInScope and passes with it.
func TestLifecycleMessageForTask_TopLevelTaskMatchesThroughCompilerRootWrapper(t *testing.T) {
	// The real enclosing chain for a top-level task is root -> root0 -> task, not task -> nothing.
	// Reaching "root" (a Retry node) must not be treated as one scope level too many.
	nodes := rootWrapperNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := map[string]*model.Task{
		"root": {UUID: "root", Name: "root"},
		"top":  scopedTask(t, "top", "top", "root"),
	}
	msg, _, matched := lifecycleMessageForTask(tasks["top"], nodes, resolved, tasks)
	assert.True(t, matched)
	assert.Equal(t, imagePullMsg, msg)
}

func TestLifecycleMessageForTask_NestedTaskMatchesThroughCompilerRootWrapper(t *testing.T) {
	// Same compiler-wrapper topology, one level deeper: nested's own scope is ["branch"], and the
	// root wrapper sits above that chain, not inside it, so it must not count against the match
	// once nested's own scope is exhausted.
	nodes := rootWrapperNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := map[string]*model.Task{
		"root":   {UUID: "root", Name: "root"},
		"branch": scopedTask(t, "branch", "branch", "root"),
		"nested": scopedTask(t, "nested", "nested", "branch"),
	}
	msg, _, matched := lifecycleMessageForTask(tasks["nested"], nodes, resolved, tasks)
	assert.True(t, matched)
	assert.Equal(t, imagePullMsg, msg)
}

// TestLifecycleMessageForTask_NestedTaskNamedRootStillMatchesItsOwnScope guards the structural
// (not name-based) root-wrapper check in nodeInScope: a real enclosing task that simply happens
// to be named "root" one level up from the task actually being matched must still be matched
// against its own scope, not mistaken for the compiler's reserved wrapper.
func TestLifecycleMessageForTask_NestedTaskNamedRootStillMatchesItsOwnScope(t *testing.T) {
	nodes := map[string]util.NodeStatus{
		"branch-a":  {ID: "branch-a", DisplayName: "branch-a", Type: "Retry", State: "Running", Children: []string{"branch-a0"}},
		"branch-a0": {ID: "branch-a0", DisplayName: "branch-a(0)", Type: "DAG", State: "Running", Children: []string{"userroot"}},
		"userroot":  {ID: "userroot", DisplayName: "root", Type: "Retry", State: "Running", Children: []string{"wf-pod-ur"}, BoundaryID: "branch-a0"},
		"wf-pod-ur": {ID: "wf-pod-ur", DisplayName: "root(0)", Type: "Pod", State: "Pending", Message: imagePullMsg, BoundaryID: "branch-a0"},
	}
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := map[string]*model.Task{
		"root-task": {UUID: "root-task", Name: "root-task"},
		"branch-a":  scopedTask(t, "branch-a", "branch-a", "root-task"),
		"userroot":  scopedTask(t, "userroot", "root", "branch-a"),
	}
	msg, _, matched := lifecycleMessageForTask(tasks["userroot"], nodes, resolved, tasks)
	assert.True(t, matched)
	assert.Equal(t, imagePullMsg, msg)
}

// userDefinedRootPipelineNodes models Jeff's [P2] finding: a real, user-authored top-level task
// literally named "root" (a nested pipeline, sibling of another unrelated top-level task),
// wrapped in the compiler's own two reserved levels (workflow/workflow0 outer, root/root0 inner,
// the same as every other run). The user's "root" task invokes its own sub-DAG, userRoot0, whose
// child "leaf" is nested three hops below the absolute top, not two, so it must never be confused
// with the compiler's reserved root wrapper.
func userDefinedRootPipelineNodes() map[string]util.NodeStatus {
	return map[string]util.NodeStatus{
		"workflow":    {ID: "workflow", DisplayName: "my-pipeline-run", Type: "Retry", State: "Running", Children: []string{"workflow0"}},
		"workflow0":   {ID: "workflow0", DisplayName: "my-pipeline-run(0)", Type: "DAG", State: "Running", Children: []string{"root"}},
		"root":        {ID: "root", DisplayName: "root", Type: "Retry", State: "Running", Children: []string{"root0"}, BoundaryID: "workflow0"},
		"root0":       {ID: "root0", DisplayName: "root(0)", Type: "DAG", State: "Running", Children: []string{"user-root"}, BoundaryID: "workflow0"},
		"user-root":   {ID: "user-root", DisplayName: "root", Type: "Retry", State: "Running", Children: []string{"user-root0"}, BoundaryID: "root0"},
		"user-root0":  {ID: "user-root0", DisplayName: "root(0)", Type: "DAG", State: "Running", Children: []string{"leaf"}, BoundaryID: "root0"},
		"leaf":        {ID: "leaf", DisplayName: "leaf", Type: "Retry", State: "Running", Children: []string{"wf-pod-leaf"}, BoundaryID: "user-root0"},
		"wf-pod-leaf": {ID: "wf-pod-leaf", DisplayName: "leaf(0)", Type: "Pod", State: "Pending", Message: imagePullMsg, BoundaryID: "user-root0"},
	}
}

func TestLifecycleMessageForTask_ChildOfUserDefinedRootPipelineNotMisplacedAtTopLevel(t *testing.T) {
	// This is Jeff's [P2] regression: a different, top-level task that happens to share the name
	// "leaf" with the one actually nested three hops down under the user-defined "root" pipeline,
	// and has no Argo node of its own yet. Its empty scope must not pick up that nested leaf's
	// failure just because the search is by display name.
	nodes := userDefinedRootPipelineNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := map[string]*model.Task{
		"wf-root":       {UUID: "wf-root", Name: "wf-root"},
		"leaf-toplevel": scopedTask(t, "leaf-toplevel", "leaf", "wf-root"),
	}
	_, _, matched := lifecycleMessageForTask(tasks["leaf-toplevel"], nodes, resolved, tasks)
	assert.False(t, matched)
}

func TestLifecycleMessageForTask_ChildOfUserDefinedRootPipelineMatchesItsRealScope(t *testing.T) {
	nodes := userDefinedRootPipelineNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := map[string]*model.Task{
		"wf-root":   {UUID: "wf-root", Name: "wf-root"},
		"user-root": scopedTask(t, "user-root", "root", "wf-root"),
		"leaf":      scopedTask(t, "leaf", "leaf", "user-root"),
	}
	msg, _, matched := lifecycleMessageForTask(tasks["leaf"], nodes, resolved, tasks)
	assert.True(t, matched)
	assert.Equal(t, imagePullMsg, msg)
}

// loopIterationNodes models a top-level loop task compiled via Argo's withSequence (see
// argocompiler/dag.go's iterationItemTask): each iteration is its own sibling Retry node directly
// under root0, Display-named "<loop-task>-iterations(<index>)". That shape syntactically matches
// retryAttemptDisplayName, the same pattern nodeParent uses to recognize a genuine retry attempt of
// a Retry node sharing its base name. There is no such bare-named Retry node for a loop, so this
// locks in that the lookup comes up empty and falls through to BoundaryID instead of wrongly
// treating one iteration's node as an "attempt" of some unrelated node.
func loopIterationNodes() map[string]util.NodeStatus {
	return map[string]util.NodeStatus{
		"workflow":      {ID: "workflow", DisplayName: "my-pipeline-run", Type: "Retry", State: "Running", Children: []string{"workflow0"}},
		"workflow0":     {ID: "workflow0", DisplayName: "my-pipeline-run(0)", Type: "DAG", State: "Running", Children: []string{"root"}},
		"root":          {ID: "root", DisplayName: "root", Type: "Retry", State: "Running", Children: []string{"root0"}, BoundaryID: "workflow0"},
		"root0":         {ID: "root0", DisplayName: "root(0)", Type: "DAG", State: "Running", Children: []string{"loop-0", "loop-1"}, BoundaryID: "workflow0"},
		"loop-0":        {ID: "loop-0", DisplayName: "loop-iterations(0)", Type: "Retry", State: "Failed", Children: []string{"wf-pod-loop-0"}, BoundaryID: "root0"},
		"wf-pod-loop-0": {ID: "wf-pod-loop-0", DisplayName: "loop-iterations(0)(0)", Type: "Pod", State: "Failed", Message: imagePullMsg, BoundaryID: "root0"},
		"loop-1":        {ID: "loop-1", DisplayName: "loop-iterations(1)", Type: "Retry", State: "Succeeded", Children: []string{"wf-pod-loop-1"}, BoundaryID: "root0"},
		"wf-pod-loop-1": {ID: "wf-pod-loop-1", DisplayName: "loop-iterations(1)(0)", Type: "Pod", State: "Succeeded", BoundaryID: "root0"},
	}
}

func TestLifecycleMessageForTask_LoopIterationMatchedThroughTaskNodeNotConfusedWithSibling(t *testing.T) {
	nodes := loopIterationNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	tasks := map[string]*model.Task{
		"wf-root": {UUID: "wf-root", Name: "wf-root"},
		"loop-0":  scopedTask(t, "loop-0", "loop-iterations(0)", "wf-root"),
		"loop-1":  scopedTask(t, "loop-1", "loop-iterations(1)", "wf-root"),
	}

	msg0, phase0, matched0 := lifecycleMessageForTask(tasks["loop-0"], nodes, resolved, tasks)
	assert.True(t, matched0)
	assert.Equal(t, imagePullMsg, msg0)
	assert.Equal(t, "Failed", phase0)

	msg1, _, matched1 := lifecycleMessageForTask(tasks["loop-1"], nodes, resolved, tasks)
	assert.True(t, matched1)
	assert.Equal(t, "", msg1)
}

func TestLifecycleMessageForTask_TaskNodeUnmatchedWhenParentChainBroken(t *testing.T) {
	// A parent that is not among the run's tasks cannot be checked, so the node is not guessed.
	nodes := twoSubDAGNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	orphan := scopedTask(t, "orphan", "condition-1", "missing")
	_, _, matched := lifecycleMessageForTask(orphan, nodes, resolved, twoSubDAGTasks(t))
	assert.False(t, matched)
}

func TestLifecycleMessageForTask_TaskNodeDoesNotMatchExecutorNodes(t *testing.T) {
	// Every task owns an "executor" Retry node, so a task named "executor" must not be attributed to one.
	nodes := stuckPodNodes()
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	_, _, matched := lifecycleMessageForTask(agentOnlyTask(t, "executor"), nodes, resolved, nil)
	assert.False(t, matched)
}

func TestLifecycleMessageForTask_TaskNodeUsesLatestRetryAttempt(t *testing.T) {
	// The first attempt hit a stuck pod, the second one recovered: the stale message is cleared.
	nodes := map[string]util.NodeStatus{
		"t":  {ID: "t", DisplayName: "train", Type: "Retry", State: "Running", Children: []string{"t0", "t1"}},
		"t0": {ID: "pod-0", DisplayName: "train(0)", Type: "Pod", State: "Failed", Message: "ImagePullBackOff"},
		"t1": {ID: "pod-1", DisplayName: "train(1)", Type: "Pod", State: "Running"},
	}
	resolved := util.ResolveNodeLifecycleMessages(nodes)
	msg, _, matched := lifecycleMessageForTask(agentOnlyTask(t, "train"), nodes, resolved, nil)
	assert.True(t, matched)
	assert.Equal(t, "", msg)
}

// The guard must refuse whether or not the default version resolves.
func TestDeletePipeline_DanglingDefaultVersionStillBlocksNonCascade(t *testing.T) {
	initEnvVars()
	viper.Set(common.PodNamespace, "ns")
	defer viper.Set(common.PodNamespace, "")

	const pipelineID = "3d0f7b3a-0000-4000-8000-00000000000d"

	scheme := k8sruntime.NewScheme()
	require.NoError(t, k8sapi.AddToScheme(scheme))

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&k8sapi.Pipeline{
			ObjectMeta: v1.ObjectMeta{UID: pipelineID, Name: "p", Namespace: "ns"},
			Spec:       k8sapi.PipelineSpec{DefaultVersionName: "deleted-version"},
		},
		&k8sapi.PipelineVersion{
			ObjectMeta: v1.ObjectMeta{
				UID: "3d0f7b3a-0000-4000-8000-00000000000e", Name: "p-v1", Namespace: "ns",
				Labels: map[string]string{"pipelines.kubeflow.org/pipeline-id": pipelineID},
				OwnerReferences: []v1.OwnerReference{{
					APIVersion: k8sapi.GroupVersion.String(), Kind: "Pipeline", Name: "p", UID: pipelineID,
				}},
			},
			Spec: k8sapi.PipelineVersionSpec{
				VersionName: "v1", PipelineName: "p",
				PipelineSpec: k8sapi.IRSpec{Value: map[string]interface{}{
					"pipelineInfo":  map[string]interface{}{"name": "p"},
					"root":          map[string]interface{}{"dag": map[string]interface{}{"tasks": map[string]interface{}{}}},
					"schemaVersion": "2.1.0",
					"sdkVersion":    "kfp-2.13.0",
				}},
			},
		},
		&k8sapi.PipelineVersion{
			ObjectMeta: v1.ObjectMeta{
				UID: "3d0f7b3a-0000-4000-8000-00000000000f", Name: "p-v2", Namespace: "ns",
				Labels: map[string]string{"pipelines.kubeflow.org/pipeline-id": pipelineID},
				OwnerReferences: []v1.OwnerReference{{
					APIVersion: k8sapi.GroupVersion.String(), Kind: "Pipeline", Name: "p", UID: pipelineID,
				}},
			},
			Spec: k8sapi.PipelineVersionSpec{
				VersionName: "v2", PipelineName: "p",
				PipelineSpec: k8sapi.IRSpec{Value: map[string]interface{}{
					"pipelineInfo":  map[string]interface{}{"name": "p"},
					"root":          map[string]interface{}{"dag": map[string]interface{}{"tasks": map[string]interface{}{}}},
					"schemaVersion": "2.1.0",
					"sdkVersion":    "kfp-2.13.0",
				}},
			},
		},
	).Build()

	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	store.pipelineStore = storage.NewPipelineStoreKubernetes(k8sClient, k8sClient)
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	err := manager.DeletePipeline(pipelineID, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Set cascade=true")

	_, err = manager.GetPipeline(pipelineID)
	assert.NoError(t, err, "the pipeline must survive a refused delete")
}

func TestGetValidExperimentNamespacePair_MultiUserCreatesDefaultPerNamespace(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	// The shared fake returns one constant UUID, which cannot represent two
	// experiments; this case needs a real generator.
	store, err := NewFakeClientManager(util.NewFakeTimeForEpoch(), util.NewUUIDGenerator())
	require.NoError(t, err)
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// An omitted experiment id resolves to a default experiment created in the
	// caller's own namespace.
	experimentID, namespace, err := manager.GetValidExperimentNamespacePair(multiUserContext(), "", "ns1")
	require.NoError(t, err)
	assert.Equal(t, "ns1", namespace)
	require.NotEmpty(t, experimentID)

	experiment, err := manager.GetExperiment(experimentID)
	require.NoError(t, err)
	assert.Equal(t, "Default", experiment.Name)
	assert.Equal(t, "ns1", experiment.Namespace)

	// A second namespace must get its own default, not a reference to ns1's.
	// The global default_experiments row cannot distinguish the two.
	otherExperimentID, otherNamespace, err := manager.GetValidExperimentNamespacePair(multiUserContext(), "", "ns2")
	require.NoError(t, err)
	assert.Equal(t, "ns2", otherNamespace)
	assert.NotEqual(t, experimentID, otherExperimentID, "ns2 must not reuse ns1's default experiment")

	otherExperiment, err := manager.GetExperiment(otherExperimentID)
	require.NoError(t, err)
	assert.Equal(t, "ns2", otherExperiment.Namespace)

	// Resolving again returns the existing default rather than creating another.
	repeatID, _, err := manager.GetValidExperimentNamespacePair(multiUserContext(), "", "ns1")
	require.NoError(t, err)
	assert.Equal(t, experimentID, repeatID)
}

func TestGetValidExperimentNamespacePair_MultiUserRequiresNamespace(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// Without a namespace there is nowhere to put the default experiment.
	_, _, err := manager.GetValidExperimentNamespacePair(context.Background(), "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "namespace is required")
}

func TestGetValidExperimentNamespacePair_SingleUserUnchanged(t *testing.T) {
	viper.Set(common.MultiUserMode, "false")

	store := NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer store.Close()
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	experimentID, namespace, err := manager.GetValidExperimentNamespacePair(context.Background(), "", "")
	require.NoError(t, err)
	assert.Empty(t, namespace)
	require.NotEmpty(t, experimentID)

	// Single-user still records the global default id, so a repeat resolves to
	// the same experiment through default_experiments.
	storedID, err := manager.GetDefaultExperimentId()
	require.NoError(t, err)
	assert.Equal(t, experimentID, storedID)
}

// A failed lookup must not be mistaken for "no default exists" and trigger a create; only a
// NotFound means absence. The concurrent-create path (adopting the winner on AlreadyExists) is
// reachable only under a real race, which the in-memory SQLite fake cannot reproduce because each
// connection gets its own database.
func TestCreateDefaultExperiment_LookupFailureIsNotTreatedAsAbsent(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	store, err := NewFakeClientManager(util.NewFakeTimeForEpoch(), util.NewUUIDGenerator())
	require.NoError(t, err)
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// Break the database so the existence check fails for a reason other than absence.
	store.Close()

	_, err = manager.CreateDefaultExperiment(context.Background(), "ns1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Failed to check for an existing default experiment",
		"a broken lookup must surface as a failed check, not as a failed create")
}

// Misses on the first lookup only, reproducing another request creating Default
// between this request's lookup and its insert.
type lookupMissesOnceExperimentStore struct {
	storage.ExperimentStoreInterface
	missed bool
}

func (s *lookupMissesOnceExperimentStore) GetExperimentByNameNamespace(name string, namespace string) (*model.Experiment, error) {
	if !s.missed {
		s.missed = true
		return nil, util.NewResourceNotFoundError("Experiment", name)
	}
	return s.ExperimentStoreInterface.GetExperimentByNameNamespace(name, namespace)
}

// Denies only experiment writes, mirroring a caller who may create runs in a
// namespace but is not allowed to create experiments there.
type denyExperimentCreateSARClient struct{}

func (denyExperimentCreateSARClient) Create(_ context.Context, sar *authzv1.SubjectAccessReview, _ v1.CreateOptions) (*authzv1.SubjectAccessReview, error) {
	ra := sar.Spec.ResourceAttributes
	allowed := ra == nil || ra.Resource != common.RbacResourceTypeExperiments
	return &authzv1.SubjectAccessReview{Status: authzv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
}

func TestCreateDefaultExperiment_RequiresExperimentCreatePermission(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	store, err := NewFakeClientManager(util.NewFakeTimeForEpoch(), util.NewUUIDGenerator())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	store.SubjectAccessReviewClientFake = denyExperimentCreateSARClient{}
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// Creating the namespace's default is an experiment write, so a caller who
	// cannot create experiments must not get one created on their behalf.
	_, err = manager.CreateDefaultExperiment(multiUserContext(), "ns1")
	require.Error(t, err)

	// The refusal must leave nothing behind.
	_, err = store.ExperimentStore().GetExperimentByNameNamespace("Default", "ns1")
	require.Error(t, err, "no default experiment may be persisted when the create is refused")
}

func TestCreateDefaultExperiment_ReusesExistingWithoutCreatePermission(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	store, err := NewFakeClientManager(util.NewFakeTimeForEpoch(), util.NewUUIDGenerator())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	store.SubjectAccessReviewClientFake = denyExperimentCreateSARClient{}
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// Seed the default directly, as an authorized caller would have.
	existing, err := store.ExperimentStore().CreateExperiment(&model.Experiment{
		Name:         "Default",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
	})
	require.NoError(t, err)

	// Reuse performs no write, so it must not require create permission.
	got, err := manager.CreateDefaultExperiment(multiUserContext(), "ns1")
	require.NoError(t, err, "reusing an existing default must not require experiment create permission")
	assert.Equal(t, existing.UUID, got)
}

func TestCreateDefaultExperiment_AdoptsExperimentCreatedConcurrently(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, "false") })

	store, err := NewFakeClientManager(util.NewFakeTimeForEpoch(), util.NewUUIDGenerator())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	manager := NewResourceManager(store, &ResourceManagerOptions{CollectMetrics: false})

	// The request that wins the race.
	winner, err := manager.CreateExperiment(&model.Experiment{
		Name:         "Default",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
	})
	require.NoError(t, err)

	// The loser's lookup misses, so its insert collides on (Name, Namespace).
	manager.experimentStore = &lookupMissesOnceExperimentStore{ExperimentStoreInterface: manager.experimentStore}

	got, err := manager.CreateDefaultExperiment(multiUserContext(), "ns1")
	require.NoError(t, err, "a concurrent create must not fail an otherwise valid request")
	assert.Equal(t, winner.UUID, got, "the loser must adopt the winner's experiment")
}
