// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kfpapi_test

// The disruption scenarios can also run against the real artifact and run
// servers over the in-memory test database, so replayed writes are checked
// against what the API server stores.

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	gc "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/server"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// newRealClientManager returns an in-memory API server backend in single-user
// mode. Keep the manager across startRealAPIServer calls to model a restart
// that keeps the database.
func newRealClientManager(t *testing.T) *resource.FakeClientManager {
	t.Helper()
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, "false")
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	clientManager := resource.NewFakeClientManagerOrFatalV2()
	t.Cleanup(func() { _ = clientManager.Close() })
	return clientManager
}

// startRealAPIServer serves the real run and artifact servers over clientManager.
func startRealAPIServer(t *testing.T, addr string, faults *kfpapi.FaultController, clientManager *resource.FakeClientManager) *kfpapi.DisruptableAPIServer {
	t.Helper()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	return kfpapi.StartAPIServer(t, addr, faults, func(s *grpc.Server) {
		gc.RegisterRunServiceServer(s, server.NewRunServer(resourceManager, &server.RunServerOptions{CollectMetrics: false}))
		gc.RegisterArtifactServiceServer(s, server.NewArtifactServer(resourceManager))
	})
}

// seedRunWithTask stores a running run with one task and returns their IDs.
func seedRunWithTask(t *testing.T, clientManager *resource.FakeClientManager) (runID, taskID string) {
	t.Helper()
	run, err := clientManager.RunStore().CreateRun(&model.Run{
		UUID:         "disruption-run",
		K8SName:      "disruption-run",
		DisplayName:  "disruption-run",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:   1,
			ScheduledAtInSec: 1,
			State:            model.RuntimeStateRunning,
		},
	})
	require.NoError(t, err)
	task, err := clientManager.TaskStore().CreateTask(&model.Task{
		Namespace: "ns1",
		RunUUID:   run.UUID,
		Name:      "disruption-task",
		State:     1,
	})
	require.NoError(t, err)
	return run.UUID, task.UUID
}

// realFixture is a runtime client connected to the real servers, with one run
// and one task already stored.
type realFixture struct {
	runID, taskID string
	faults        *kfpapi.FaultController
	clientManager *resource.FakeClientManager
	server        *kfpapi.DisruptableAPIServer
	client        *apiclient.Client
	api           kfpapi.API
}

func newRealFixture(t *testing.T, faults *kfpapi.FaultController) *realFixture {
	t.Helper()
	return newRealFixtureOn(t, faults, newRealClientManager(t))
}

// newRealFixtureOn is newRealFixture over the given client manager.
func newRealFixtureOn(t *testing.T, faults *kfpapi.FaultController, clientManager *resource.FakeClientManager) *realFixture {
	t.Helper()
	runID, taskID := seedRunWithTask(t, clientManager)
	apiServer := startRealAPIServer(t, "127.0.0.1:0", faults, clientManager)
	client, api := kfpapi.NewDisruptionAPI(t, apiServer.Addr())
	kfpapi.WaitConnReady(t, client.Conn)
	return &realFixture{runID: runID, taskID: taskID, faults: faults, clientManager: clientManager, server: apiServer, client: client, api: api}
}

// restart replaces the API server with a new instance on the same address that
// keeps the database, and waits until the client has reconnected.
func (f *realFixture) restart(t *testing.T) {
	t.Helper()
	addr := f.server.Addr()
	f.server.Stop(t)
	// The client keeps reporting ready for a moment after the server is gone, so
	// wait for it to notice before waiting for the new server.
	ctx, cancel := context.WithTimeout(context.Background(), kfpapi.SignalTimeout)
	defer cancel()
	for f.client.Conn.GetState() == connectivity.Ready {
		require.True(t, f.client.Conn.WaitForStateChange(ctx, connectivity.Ready), "the client never noticed the server stop")
	}
	f.server = startRealAPIServer(t, addr, f.faults, f.clientManager)
	kfpapi.WaitConnReady(t, f.client.Conn)
}

func (f *realFixture) createRunningTask(t *testing.T, name string) string {
	t.Helper()
	task, err := f.api.CreateTask(context.Background(), &gc.CreateTaskRequest{
		RunId: f.runID,
		Task:  &gc.PipelineTask{RunId: f.runID, Name: name, State: gc.PipelineTask_RUNNING},
	})
	require.NoError(t, err)
	return task.GetTaskId()
}

func (f *realFixture) task(t *testing.T, taskID string) *gc.PipelineTask {
	t.Helper()
	task, err := f.api.GetTask(context.Background(), &gc.GetTaskRequest{RunId: f.runID, TaskId: taskID})
	require.NoError(t, err)
	return task
}

func succeededUpdate(runID string, names map[string]string) *gc.UpdateTasksBulkRequest {
	tasks := map[string]*gc.PipelineTask{}
	for id, name := range names {
		tasks[id] = &gc.PipelineTask{TaskId: id, Name: name, State: gc.PipelineTask_SUCCEEDED}
	}
	return &gc.UpdateTasksBulkRequest{RunId: runID, Tasks: tasks}
}

func (f *realFixture) artifactRequest(operationID, name, description string) *gc.CreateArtifactRequest {
	uri := "gs://bucket/" + name
	return &gc.CreateArtifactRequest{
		RunId:       f.runID,
		TaskId:      f.taskID,
		ProducerKey: name,
		OperationId: operationID,
		Artifact:    &gc.Artifact{Namespace: "ns1", Type: gc.Artifact_Model, Uri: &uri, Name: name, Description: description},
	}
}

// storedArtifactIDs returns the stored artifact IDs in sorted order.
func (f *realFixture) storedArtifactIDs(t *testing.T) []string {
	t.Helper()
	return slices.Sorted(maps.Keys(f.storedArtifacts(t)))
}

// storedArtifacts returns every stored artifact in full, keyed by ID.
func (f *realFixture) storedArtifacts(t *testing.T) map[string]*gc.Artifact {
	t.Helper()
	resp, err := f.client.Artifact.ListArtifacts(context.Background(), &gc.ListArtifactRequest{Namespace: "ns1", PageSize: 100})
	require.NoError(t, err)
	stored := make(map[string]*gc.Artifact, len(resp.GetArtifacts()))
	for _, artifact := range resp.GetArtifacts() {
		stored[artifact.GetArtifactId()] = artifact
	}
	return stored
}

func requireSameArtifacts(t *testing.T, want, got map[string]*gc.Artifact, msg string) {
	t.Helper()
	require.Len(t, got, len(want), msg)
	for id, artifact := range want {
		require.Contains(t, got, id, msg)
		require.True(t, proto.Equal(artifact, got[id]), "%s: artifact %s differs", msg, id)
	}
}

func requireSameTask(t *testing.T, want, got *gc.PipelineTask, msg string) {
	t.Helper()
	require.True(t, proto.Equal(want, got), "%s: task %s differs", msg, want.GetTaskId())
}

func requireSameTasks(t *testing.T, want, got map[string]*gc.PipelineTask, msg string) {
	t.Helper()
	require.Len(t, got, len(want), msg)
	for id, task := range want {
		require.Contains(t, got, id, msg)
		requireSameTask(t, task, got[id], msg)
	}
}

func (f *realFixture) storedLinkCount(t *testing.T) int {
	t.Helper()
	return len(f.storedLinks(t))
}

// storedLinks returns every artifact-task link of the run in full, sorted by
// artifact, task, run, type and key so two listings compare in order.
func (f *realFixture) storedLinks(t *testing.T) []*gc.ArtifactTask {
	t.Helper()
	resp, err := f.api.ListArtifactTasks(context.Background(), &gc.ListArtifactTasksRequest{RunIds: []string{f.runID}, PageSize: 100})
	require.NoError(t, err)
	links := resp.GetArtifactTasks()
	slices.SortFunc(links, func(a, b *gc.ArtifactTask) int {
		return cmp.Or(
			strings.Compare(a.GetArtifactId(), b.GetArtifactId()),
			strings.Compare(a.GetTaskId(), b.GetTaskId()),
			strings.Compare(a.GetRunId(), b.GetRunId()),
			cmp.Compare(a.GetType(), b.GetType()),
			strings.Compare(a.GetKey(), b.GetKey()),
		)
	})
	return links
}

func requireSameLinks(t *testing.T, want, got []*gc.ArtifactTask, msg string) {
	t.Helper()
	require.Len(t, got, len(want), msg)
	for i := range want {
		require.True(t, proto.Equal(want[i], got[i]), "%s: link %s differs", msg, want[i].GetId())
	}
}

func TestDisruption_CreateArtifactDroppedResponseReplaysToSameArtifact(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, cm *resource.FakeClientManager) {
		f := newRealFixtureOn(t, kfpapi.NewFaultController(kfpapi.DropResponseRule("CreateArtifact", 1)), cm)
		request := f.artifactRequest("replay-1", "output", "")

		_, err := f.api.CreateArtifact(context.Background(), request)

		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Equal(t, 1, f.faults.AttemptsFor("CreateArtifact"), "the client sends the write once")
		committed := f.storedArtifactIDs(t)
		require.Len(t, committed, 1, "the server committed the write whose response was lost")
		require.Equal(t, 1, f.storedLinkCount(t))
		stored := f.storedArtifacts(t)
		links := f.storedLinks(t)

		replayed, err := f.api.CreateArtifact(context.Background(), request)

		require.NoError(t, err)
		require.Equal(t, committed[0], replayed.GetArtifactId())
		requireSameArtifacts(t, stored, map[string]*gc.Artifact{replayed.GetArtifactId(): replayed}, "the replay returns the stored artifact")
		require.Equal(t, committed, f.storedArtifactIDs(t))
		requireSameArtifacts(t, stored, f.storedArtifacts(t), "a replay leaves the stored artifact unchanged")
		require.Equal(t, 1, f.storedLinkCount(t))
		requireSameLinks(t, links, f.storedLinks(t), "a replay leaves the stored link unchanged")
		require.Equal(t, []string{kfpapi.OutcomeDropped, kfpapi.OutcomeOK}, f.faults.OutcomesFor("CreateArtifact"))
	})
}

func TestDisruption_CreateArtifactsBulkDroppedResponseReplaysToSameArtifacts(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, cm *resource.FakeClientManager) {
		f := newRealFixtureOn(t, kfpapi.NewFaultController(kfpapi.DropResponseRule("CreateArtifactsBulk", 1)), cm)
		request := &gc.CreateArtifactsBulkRequest{Artifacts: []*gc.CreateArtifactRequest{
			f.artifactRequest("bulk-1", "first", ""),
			f.artifactRequest("bulk-2", "second", ""),
		}}

		_, err := f.api.CreateArtifactsBulk(context.Background(), request)

		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Equal(t, 1, f.faults.AttemptsFor("CreateArtifactsBulk"), "the client sends the write once")
		committed := f.storedArtifactIDs(t)
		require.Len(t, committed, 2)
		require.Equal(t, 2, f.storedLinkCount(t))
		stored := f.storedArtifacts(t)
		links := f.storedLinks(t)

		replayed, err := f.api.CreateArtifactsBulk(context.Background(), request)

		require.NoError(t, err)
		replayedIDs := make([]string, 0, len(replayed.GetArtifacts()))
		replayedByID := make(map[string]*gc.Artifact, len(replayed.GetArtifacts()))
		for _, artifact := range replayed.GetArtifacts() {
			replayedIDs = append(replayedIDs, artifact.GetArtifactId())
			replayedByID[artifact.GetArtifactId()] = artifact
		}
		require.ElementsMatch(t, committed, replayedIDs)
		requireSameArtifacts(t, stored, replayedByID, "the replay returns the stored artifacts")
		require.ElementsMatch(t, committed, f.storedArtifactIDs(t))
		requireSameArtifacts(t, stored, f.storedArtifacts(t), "a replay leaves the stored artifacts unchanged")
		require.Equal(t, 2, f.storedLinkCount(t))
		requireSameLinks(t, links, f.storedLinks(t), "a replay leaves the stored links unchanged")
	})
}

func TestDisruption_CreateArtifactReplayWithChangedPayloadIsRejected(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, cm *resource.FakeClientManager) {
		f := newRealFixtureOn(t, kfpapi.NewFaultController(kfpapi.DropResponseRule("CreateArtifact", 1)), cm)
		_, err := f.api.CreateArtifact(context.Background(), f.artifactRequest("replay-1", "output", "original"))
		require.Equal(t, codes.Unavailable, status.Code(err))
		committed := f.storedArtifacts(t)
		require.Len(t, committed, 1)
		links := f.storedLinks(t)

		_, err = f.api.CreateArtifact(context.Background(), f.artifactRequest("replay-1", "output", "changed"))

		require.Equal(t, codes.InvalidArgument, status.Code(err))
		requireSameArtifacts(t, committed, f.storedArtifacts(t), "the rejected write changes nothing")
		require.Equal(t, 1, f.storedLinkCount(t))
		requireSameLinks(t, links, f.storedLinks(t), "the rejected write leaves the link unchanged")
	})
}

func TestDisruption_CreateArtifactsBulkReplayWithChangedPayloadIsRejected(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, cm *resource.FakeClientManager) {
		f := newRealFixtureOn(t, kfpapi.NewFaultController(kfpapi.DropResponseRule("CreateArtifactsBulk", 1)), cm)
		original := &gc.CreateArtifactsBulkRequest{Artifacts: []*gc.CreateArtifactRequest{
			f.artifactRequest("bulk-1", "first", "original"),
			f.artifactRequest("bulk-2", "second", "original"),
		}}
		_, err := f.api.CreateArtifactsBulk(context.Background(), original)
		require.Equal(t, codes.Unavailable, status.Code(err))
		committed := f.storedArtifacts(t)
		require.Len(t, committed, 2)
		links := f.storedLinks(t)

		changed := &gc.CreateArtifactsBulkRequest{Artifacts: []*gc.CreateArtifactRequest{
			f.artifactRequest("bulk-1", "first", "original"),
			f.artifactRequest("bulk-2", "second", "changed"),
		}}
		_, err = f.api.CreateArtifactsBulk(context.Background(), changed)

		require.Equal(t, codes.InvalidArgument, status.Code(err))
		requireSameArtifacts(t, committed, f.storedArtifacts(t), "the rejected batch changes nothing")
		require.Equal(t, 2, f.storedLinkCount(t))
		requireSameLinks(t, links, f.storedLinks(t), "the rejected batch leaves the links unchanged")
	})
}

// A write without operation_id is the Unsafe row of
// docs/agents/runtime-write-replay-safety.md: the client does not retry it,
// and delivering it again after a lost response stores a second artifact.
func TestDisruption_CreateArtifactWithoutOperationIDDuplicatesOnManualReplay(t *testing.T) {
	f := newRealFixture(t, kfpapi.NewFaultController(kfpapi.DropResponseRule("CreateArtifact", 1)))
	request := f.artifactRequest("", "output", "")

	_, err := f.api.CreateArtifact(context.Background(), request)

	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, 1, f.faults.AttemptsFor("CreateArtifact"), "the client sends the write once")
	committed := f.storedArtifactIDs(t)
	require.Len(t, committed, 1)

	second, err := f.api.CreateArtifact(context.Background(), request)

	require.NoError(t, err)
	require.NotEqual(t, committed[0], second.GetArtifactId())
	require.Len(t, f.storedArtifactIDs(t), 2)
	require.Equal(t, 2, f.storedLinkCount(t))
}

func TestDisruption_UpdateTasksBulkDroppedResponseReplaysWithoutDuplicateHistory(t *testing.T) {
	f := newRealFixture(t, kfpapi.NewFaultController(kfpapi.DropResponseRule("UpdateTasksBulk", 1)))
	names := map[string]string{}
	for _, name := range []string{"bulk-a", "bulk-b"} {
		names[f.createRunningTask(t, name)] = name
	}
	request := succeededUpdate(f.runID, names)

	_, err := f.api.UpdateTasksBulk(context.Background(), request)

	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, 1, f.faults.AttemptsFor("UpdateTasksBulk"), "the client sends the write once")
	committed := map[string]*gc.PipelineTask{}
	for id := range names {
		task := f.task(t, id)
		require.Equal(t, gc.PipelineTask_SUCCEEDED, task.GetState(), "the server committed the write whose response was lost")
		require.NotEmpty(t, task.GetStateHistory())
		committed[id] = task
	}

	replayed, err := f.api.UpdateTasksBulk(context.Background(), request)

	require.NoError(t, err)
	requireSameTasks(t, committed, replayed.GetTasks(), "the replay returns the committed tasks")
	for id, before := range committed {
		after := f.task(t, id)
		require.Len(t, after.GetStateHistory(), len(before.GetStateHistory()), "an unchanged state adds no history")
		requireSameTask(t, before, after, "a replay leaves the stored task unchanged")
	}
	require.Equal(t, []string{kfpapi.OutcomeDropped, kfpapi.OutcomeOK}, f.faults.OutcomesFor("UpdateTasksBulk"))
}

func TestDisruption_UpdateTasksBulkFailureAfterFirstTaskKeepsEarlierUpdatesAndReplays(t *testing.T) {
	f := newRealFixture(t, kfpapi.NewFaultController())
	names := map[string]string{}
	for _, name := range []string{"bulk-a", "bulk-b"} {
		names[f.createRunningTask(t, name)] = name
	}
	ids := make([]string, 0, len(names))
	for id := range names {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	firstID, secondID := ids[0], ids[1]

	// Updates apply in sorted task-ID order. An unknown parent passes the
	// up-front validation and fails inside the apply loop, so only the second
	// task fails, after the first has committed.
	failing := succeededUpdate(f.runID, names)
	missingParent := "task-that-does-not-exist"
	failing.Tasks[secondID].ParentTaskId = &missingParent

	_, err := f.api.UpdateTasksBulk(context.Background(), failing)

	require.Error(t, err)
	require.NotEqual(t, codes.Unavailable, status.Code(err), "the server rejected the update; it was not a transport fault")
	require.Equal(t, 1, f.faults.AttemptsFor("UpdateTasksBulk"), "the client sends the write once")
	first := f.task(t, firstID)
	require.Equal(t, gc.PipelineTask_SUCCEEDED, first.GetState())
	require.NotEmpty(t, first.GetStateHistory())
	require.Equal(t, gc.PipelineTask_RUNNING, f.task(t, secondID).GetState())

	replayed, err := f.api.UpdateTasksBulk(context.Background(), succeededUpdate(f.runID, names))

	require.NoError(t, err)
	requireSameTasks(t, map[string]*gc.PipelineTask{firstID: first, secondID: f.task(t, secondID)}, replayed.GetTasks(), "the replay returns the committed first task and the updated second task")
	require.Equal(t, gc.PipelineTask_SUCCEEDED, f.task(t, secondID).GetState())
	require.Len(t, f.task(t, firstID).GetStateHistory(), len(first.GetStateHistory()), "the committed update adds no history when replayed")
	requireSameTask(t, first, f.task(t, firstID), "replaying the committed update leaves the first task unchanged")
}

func TestDisruption_RestartBetweenCommitAndReplayKeepsFirstWrite(t *testing.T) {
	f := newRealFixture(t, kfpapi.NewFaultController(kfpapi.DropResponseRule("CreateArtifact", 1)))
	request := f.artifactRequest("restart-1", "output", "")
	_, err := f.api.CreateArtifact(context.Background(), request)
	require.Equal(t, codes.Unavailable, status.Code(err))
	committed := f.storedArtifactIDs(t)
	require.Len(t, committed, 1)
	stored := f.storedArtifacts(t)
	links := f.storedLinks(t)

	f.restart(t)
	replayed, err := f.api.CreateArtifact(context.Background(), request)

	require.NoError(t, err)
	// A new database would also end with one artifact, so compare the ID.
	require.Equal(t, committed[0], replayed.GetArtifactId())
	requireSameArtifacts(t, stored, map[string]*gc.Artifact{replayed.GetArtifactId(): replayed}, "the replay after a restart returns the stored artifact")
	require.Equal(t, committed, f.storedArtifactIDs(t))
	requireSameArtifacts(t, stored, f.storedArtifacts(t), "a replay after a restart leaves the stored artifact unchanged")
	require.Equal(t, 1, f.storedLinkCount(t))
	requireSameLinks(t, links, f.storedLinks(t), "a replay after a restart leaves the stored link unchanged")
	require.Equal(t, []string{kfpapi.OutcomeDropped, kfpapi.OutcomeOK}, f.faults.OutcomesFor("CreateArtifact"))
}
