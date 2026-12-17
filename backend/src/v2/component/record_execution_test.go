// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package component

import (
	"context"
	"errors"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/client_manager"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"k8s.io/client-go/kubernetes/fake"
)

const recordedModelURI = "file:///data/artifacts/pipeline/run/train/model"

// recordingFixture is a launcher for a task whose component runs elsewhere.
type recordingFixture struct {
	launcher    *LauncherV2
	api         *kfpapi.MockAPI
	objectStore *MockObjectStoreClient
	commands    *MockCommandExecutor
}

func newRecordingFixture(t *testing.T) *recordingFixture {
	t.Helper()
	// The caller that records for a component that ran elsewhere is the KFP
	// runtime's coordinator, in a process with a local artifact root.
	_, err := objectstore.SetLocalRoot("/data/artifacts")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
	})
	api := kfpapi.NewMockAPI()
	run := &apiv2.Run{
		RunId:          "run",
		PipelineSource: &apiv2.Run_PipelineSpec{PipelineSpec: pipelineSpecStructForLauncherPluginTest(t)},
	}
	api.AddRun(run)
	task := &apiv2.PipelineTask{TaskId: "task", RunId: "run", Name: "train", State: apiv2.PipelineTask_RUNNING, Type: apiv2.PipelineTask_RUNTIME}
	_, err = api.CreateTask(context.Background(), &apiv2.CreateTaskRequest{Task: task, RunId: "run"})
	require.NoError(t, err)

	executorInput, err := protojson.Marshal(&pipelinespec.ExecutorInput{
		Outputs: &pipelinespec.ExecutorInput_Outputs{
			Parameters: map[string]*pipelinespec.ExecutorInput_OutputParameter{"rows": {OutputFile: "/tmp/kfp/outputs/rows"}},
			Artifacts: map[string]*pipelinespec.ArtifactList{"model": {Artifacts: []*pipelinespec.RuntimeArtifact{{
				Name: "model",
				Uri:  recordedModelURI,
				Type: &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Model"}},
			}}}},
		},
	})
	require.NoError(t, err)

	fixture := &recordingFixture{api: api, objectStore: NewMockObjectStoreClient(), commands: NewMockCommandExecutor()}
	fixture.launcher, err = NewLauncherV2(string(executorInput), []string{"train"}, &LauncherV2Options{
		Namespace:     "default",
		PodName:       "attempt",
		PodUID:        "attempt",
		PipelineName:  "plugin-lifecycle",
		ComponentSpec: &pipelinespec.ComponentSpec{},
		TaskSpec:      &pipelinespec.PipelineTaskSpec{TaskInfo: &pipelinespec.PipelineTaskInfo{Name: "train"}},
		Run:           run,
		Task:          proto.Clone(task).(*apiv2.PipelineTask),
		PipelineSpec:  pipelineSpecStructForLauncherPluginTest(t),
	}, client_manager.NewFakeClientManager(fake.NewClientset(), api))
	require.NoError(t, err)
	fixture.launcher.WithFileSystem(NewMockFileSystem()).WithCommandExecutor(fixture.commands).WithObjectStore(fixture.objectStore)
	return fixture
}

func (f *recordingFixture) storedTask(t *testing.T) *apiv2.PipelineTask {
	t.Helper()
	task, err := f.api.GetTask(context.Background(), &apiv2.GetTaskRequest{TaskId: "task", RunId: "run"})
	require.NoError(t, err)
	return task
}

func TestRecordExecution_RecordsOutputsOfAComponentThatRanElsewhere(t *testing.T) {
	fixture := newRecordingFixture(t)

	err := fixture.launcher.RecordExecution(context.Background(), &pipelinespec.ExecutorOutput{
		ParameterValues: map[string]*structpb.Value{"rows": structpb.NewNumberValue(3)},
		Artifacts: map[string]*pipelinespec.ArtifactList{"model": {Artifacts: []*pipelinespec.RuntimeArtifact{{
			Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{"framework": structpb.NewStringValue("none")}},
		}}}},
	}, nil)
	require.NoError(t, err)

	task := fixture.storedTask(t)
	assert.Equal(t, apiv2.PipelineTask_SUCCEEDED, task.GetState())
	require.NotNil(t, task.GetEndTime())
	require.Len(t, task.GetOutputs().GetParameters(), 1)
	assert.Equal(t, "rows", task.GetOutputs().GetParameters()[0].GetParameterKey())
	assert.Equal(t, float64(3), task.GetOutputs().GetParameters()[0].GetValue().GetNumberValue())

	artifacts, err := fixture.api.ListArtifactsByURI(context.Background(), recordedModelURI, "default")
	require.NoError(t, err)
	require.Len(t, artifacts, 1)
	assert.Equal(t, "model", artifacts[0].GetName())
	assert.Equal(t, apiv2.Artifact_Model, artifacts[0].GetType())
	assert.Equal(t, "none", artifacts[0].GetMetadata()["framework"].GetStringValue())

	// The component was not run here, and the artifact is offered to the
	// injected object store at the local path its file:// URI names.
	assert.Empty(t, fixture.commands.RunCalls)
	uploads := fixture.objectStore.GetUploadCallsForKey("model")
	require.Len(t, uploads, 1)
	assert.Equal(t, "/data/artifacts/pipeline/run/train/model", uploads[0].LocalPath)
	assert.Equal(t, recordedModelURI, uploads[0].RemoteURI)
}

func TestRecordExecution_RecordsAFailure(t *testing.T) {
	fixture := newRecordingFixture(t)
	failure := errors.New("the component exited with code 7")

	err := fixture.launcher.RecordExecution(context.Background(), nil, failure)
	require.ErrorIs(t, err, failure)

	task := fixture.storedTask(t)
	assert.Equal(t, apiv2.PipelineTask_FAILED, task.GetState())
	assert.Contains(t, task.GetStatusMetadata().GetMessage(), "exited with code 7")
	require.NotNil(t, task.GetEndTime())
	assert.Empty(t, task.GetOutputs().GetParameters())
	assert.Empty(t, fixture.objectStore.UploadCalls, "a failed task publishes nothing")
}

func TestRecordExecution_RecordsTheLogOfAFailedComponent(t *testing.T) {
	const logURI = "file:///data/artifacts/pipeline/run/train/executor-logs"
	fixture := newRecordingFixture(t)
	fixture.launcher.options.PublishLogs = "true"
	fixture.launcher.executorInput.Outputs.Artifacts["executor-logs"] = &pipelinespec.ArtifactList{
		Artifacts: []*pipelinespec.RuntimeArtifact{{Name: "executor-logs", Uri: logURI}},
	}

	err := fixture.launcher.RecordExecution(context.Background(), nil, errors.New("the component exited with code 7"))
	require.ErrorContains(t, err, "exited with code 7")

	assert.Equal(t, apiv2.PipelineTask_FAILED, fixture.storedTask(t).GetState())
	logs, err := fixture.api.ListArtifactsByURI(context.Background(), logURI, "default")
	require.NoError(t, err)
	require.Len(t, logs, 1, "the log is what explains the failure")
	assert.Empty(t, fixture.objectStore.GetUploadCallsForKey("model"))
}

func TestRecordExecution_FailsTheTaskWhenPublicationFails(t *testing.T) {
	fixture := newRecordingFixture(t)
	fixture.objectStore.UploadError = errors.New("disk full")

	err := fixture.launcher.RecordExecution(context.Background(), &pipelinespec.ExecutorOutput{}, nil)
	require.ErrorContains(t, err, "disk full")
	assert.Equal(t, apiv2.PipelineTask_FAILED, fixture.storedTask(t).GetState())
}

// contextBoundAPI fails a write whose context is over, as the API client does
// and the mock does not.
type contextBoundAPI struct{ kfpapi.API }

func (a contextBoundAPI) CreateArtifactsBulk(ctx context.Context, request *apiv2.CreateArtifactsBulkRequest) (*apiv2.CreateArtifactsBulkResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.API.CreateArtifactsBulk(ctx, request)
}

func (a contextBoundAPI) UpdateTasksBulk(ctx context.Context, request *apiv2.UpdateTasksBulkRequest) (*apiv2.UpdateTasksBulkResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.API.UpdateTasksBulk(ctx, request)
}

func (a contextBoundAPI) UpdateTask(ctx context.Context, request *apiv2.UpdateTaskRequest) (*apiv2.PipelineTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.API.UpdateTask(ctx, request)
}

// A record whose context ends before it is written stores the task as failed
// in a pod, as it always did, and leaves it as it is for a caller that records
// it again.
func TestRecordExecution_ARecordCutShortIsLeftToACallerThatRecordsAgain(t *testing.T) {
	for name, scenario := range map[string]struct {
		recordsAgain bool
		want         apiv2.PipelineTask_TaskState
	}{
		"in a pod":                        {recordsAgain: false, want: apiv2.PipelineTask_FAILED},
		"for a caller that records again": {recordsAgain: true, want: apiv2.PipelineTask_RUNNING},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newRecordingFixture(t)
			fixture.launcher.clientManager = client_manager.NewFakeClientManager(fake.NewClientset(), contextBoundAPI{fixture.api})
			fixture.launcher.options.LeaveTaskWhenContextEnds = scenario.recordsAgain
			over, cancel := context.WithCancel(context.Background())
			cancel()

			err := fixture.launcher.RecordExecution(over, &pipelinespec.ExecutorOutput{}, nil)
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, scenario.recordsAgain, errors.Is(err, ErrTaskNotRecorded))
			assert.Equal(t, scenario.want.String(), fixture.storedTask(t).GetState().String())
		})
	}
}

// outOfTimeAPI fails the last step of a record for a reason of its own, and
// is out of the caller's time when the task is then to be stored as failed.
type outOfTimeAPI struct {
	contextBoundAPI
	timeIsUp context.CancelFunc
}

func (a outOfTimeAPI) UpdateStatuses(context.Context, *apiv2.Run, *structpb.Struct, *apiv2.PipelineTask) error {
	return errors.New("database is locked")
}

func (a outOfTimeAPI) UpdateTask(ctx context.Context, request *apiv2.UpdateTaskRequest) (*apiv2.PipelineTask, error) {
	a.timeIsUp()
	return a.contextBoundAPI.UpdateTask(ctx, request)
}

// A caller that records again bounds the whole record, the write that stores
// the task as failed included: a succeeded task is not stored as failed
// after the caller's time is over. In a pod that write has time of its own,
// as it always had.
func TestRecordExecution_TheFailedStateIsNotStoredAfterTheTimeOfACallerThatRecordsAgain(t *testing.T) {
	for name, scenario := range map[string]struct {
		recordsAgain bool
		want         apiv2.PipelineTask_TaskState
	}{
		"in a pod":                        {recordsAgain: false, want: apiv2.PipelineTask_FAILED},
		"for a caller that records again": {recordsAgain: true, want: apiv2.PipelineTask_SUCCEEDED},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newRecordingFixture(t)
			bounded, timeIsUp := context.WithCancel(context.Background())
			defer timeIsUp()
			fixture.launcher.clientManager = client_manager.NewFakeClientManager(fake.NewClientset(), outOfTimeAPI{contextBoundAPI{fixture.api}, timeIsUp})
			fixture.launcher.options.LeaveTaskWhenContextEnds = scenario.recordsAgain

			err := fixture.launcher.RecordExecution(bounded, &pipelinespec.ExecutorOutput{}, nil)
			require.ErrorContains(t, err, "database is locked")
			assert.Equal(t, scenario.recordsAgain, errors.Is(err, ErrTaskNotRecorded))
			assert.Equal(t, scenario.want.String(), fixture.storedTask(t).GetState().String())
		})
	}
}

// On a cluster an artifact can be imported with a file URI, for data on a
// volume that the tasks mount, and the component reads it by itself. Nothing
// is downloaded for it in a pod, which has no local artifact root, and the
// task is not failed for it.
func TestDownloadArtifacts_AFileInputIsLeftToTheComponentInAPod(t *testing.T) {
	launcher := &LauncherV2{
		executorInput: &pipelinespec.ExecutorInput{
			Inputs: &pipelinespec.ExecutorInput_Inputs{
				Artifacts: map[string]*pipelinespec.ArtifactList{
					"data": {Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: "file:///mnt/pvc/train.csv"}}},
				},
			},
		},
		fileSystem:  NewMockFileSystem(),
		cmdExecutor: NewMockCommandExecutor(),
	}
	launcher.objectStore = NewObjectStoreClient(launcher)

	require.NoError(t, launcher.downloadArtifacts(context.Background()))
	_, err := LocalPathForURI("file:///mnt/pvc/train.csv")
	require.ErrorContains(t, err, "unsupported storage scheme")
}

func TestLocalPathForURI_FileScheme(t *testing.T) {
	// A deployment with a local artifact root, as the KFP runtime's.
	_, err := objectstore.SetLocalRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
	})
	localPath, err := LocalPathForURI("file:///data/artifacts/run/model")
	require.NoError(t, err)
	assert.Equal(t, "/data/artifacts/run/model", localPath)

	// A host in a file URI is not a local path.
	_, err = LocalPathForURI("file://host/data/model")
	require.ErrorContains(t, err, "unsupported storage scheme")
}
