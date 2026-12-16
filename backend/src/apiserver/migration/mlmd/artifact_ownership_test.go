// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mlmd

import (
	"context"
	"strings"
	"testing"

	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestPlanRecoversDirectlyAttributedArtifacts(t *testing.T) {
	// In the 2.18 capture producer 10 writes artifacts 5, 6 and 7. The
	// surviving input on execution 12 still supplies ownership for artifact 5.
	const runID = "4caa0a5b-83ac-4d2e-9301-384f0a6fbfc5"
	runs := map[string]string{runID: "kubeflow"}
	runContext := &pb.Context{Type: proto.String("system.PipelineRun"), Name: proto.String(runID)}
	snapshot := &Snapshot{
		Executions: []*pb.Execution{
			{
				Id: proto.Int64(10), Name: proto.String("produce"), Type: proto.String("system.ContainerExecution"),
				CustomProperties: map[string]*pb.Value{"display_name": {Value: &pb.Value_StringValue{StringValue: strings.Repeat("x", 129)}}},
			},
			{Id: proto.Int64(12), Name: proto.String("consume"), Type: proto.String("system.ContainerExecution")},
		},
		Contexts: map[int64][]*pb.Context{10: {runContext}, 12: {runContext}},
	}
	for _, id := range []int64{5, 6, 7} {
		snapshot.Artifacts = append(snapshot.Artifacts, &pb.Artifact{Id: proto.Int64(id), Type: proto.String("system.Artifact")})
		snapshot.Events = append(snapshot.Events, &pb.Event{ExecutionId: proto.Int64(10), ArtifactId: proto.Int64(id), Type: pb.Event_OUTPUT.Enum()})
	}
	snapshot.Events = append(snapshot.Events, &pb.Event{ExecutionId: proto.Int64(12), ArtifactId: proto.Int64(5), Type: pb.Event_INPUT.Enum()})

	for _, mode := range []struct {
		name, namespace string
		multiUser       bool
	}{
		{name: "single user"},
		{name: "multi user", namespace: "kubeflow", multiUser: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			byTypeID := &pb.Context{TypeId: proto.Int64(11), Name: proto.String(runID)}
			client := &artifactLookupTestClient{
				contexts: map[int64][]*pb.Context{6: {byTypeID}, 7: {byTypeID}},
			}
			plan, err := planWithTestArtifactLookup(snapshot, runs, mode.multiUser, client)
			require.NoError(t, err)
			require.Len(t, plan.Artifacts, 3)
			require.Equal(t, []int64{5, 6, 7}, client.lookups)
			require.Equal(t, 1, client.typeLookups)
			require.Empty(t, byTypeID.GetType(), "RPC response should not be mutated")
			require.Empty(t, plan.Links)
			require.Len(t, plan.Tasks, 1)
			require.Equal(t, ExecutionUUID(12), plan.Tasks[0].UUID)
			for i, id := range []int64{5, 6, 7} {
				require.Equal(t, ArtifactUUID(id), plan.Artifacts[i].UUID)
				require.Equal(t, mode.namespace, plan.Artifacts[i].Namespace)
			}
			require.Contains(t, plan.Skipped, Skip{Kind: "execution", ID: 10,
				Reason: "execution 10 exceeds native task name, display name, or namespace width"})
			for _, id := range []int64{6, 7} {
				require.NotContains(t, plan.Skipped, Skip{Kind: "artifact", ID: id,
					Reason: "no verified KFP run owns the artifact by direct attribution"})
			}
		})
	}
}

func TestPlanChecksDirectOwnershipForArtifactInputs(t *testing.T) {
	runContext := func(runID string) *pb.Context {
		return &pb.Context{Type: proto.String("system.PipelineRun"), Name: proto.String(runID)}
	}
	runs := map[string]string{"consumer": "consumer-namespace", "owner": "owner-namespace"}
	for _, tt := range []struct {
		name, attributedRun string
		eventType           pb.Event_Type
		wantLookup          bool
		wantArtifact        bool
	}{
		{name: "conflicting input", attributedRun: "owner", eventType: pb.Event_INPUT, wantLookup: true},
		{name: "matching input", attributedRun: "consumer", eventType: pb.Event_INPUT, wantLookup: true, wantArtifact: true},
		{name: "producer-backed ownership", eventType: pb.Event_OUTPUT, wantArtifact: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snapshot := &Snapshot{
				Executions: []*pb.Execution{{Id: proto.Int64(1), Name: proto.String("task"), Type: proto.String("system.ContainerExecution")}},
				Contexts:   map[int64][]*pb.Context{1: {runContext("consumer")}},
				Artifacts:  []*pb.Artifact{{Id: proto.Int64(6), Type: proto.String("system.Artifact")}},
				Events:     []*pb.Event{{ExecutionId: proto.Int64(1), ArtifactId: proto.Int64(6), Type: tt.eventType.Enum()}},
			}
			client := &artifactLookupTestClient{contexts: map[int64][]*pb.Context{6: {runContext(tt.attributedRun)}}}
			plan, err := planWithTestArtifactLookup(snapshot, runs, true, client)
			require.NoError(t, err)
			require.Len(t, plan.Tasks, 1)
			if tt.wantArtifact {
				require.Len(t, plan.Artifacts, 1)
				require.Equal(t, "consumer-namespace", plan.Artifacts[0].Namespace)
			} else {
				require.Empty(t, plan.Artifacts)
				require.Empty(t, plan.Links)
				require.Contains(t, plan.Skipped, Skip{Kind: "artifact", ID: 6, Reason: "artifact input namespace differs from its direct KFP run attribution"})
			}
			if tt.wantLookup {
				require.Equal(t, []int64{6}, client.lookups)
			} else {
				require.Empty(t, client.lookups)
			}
		})
	}
}

func TestAttributedArtifactNamespace(t *testing.T) {
	runs := map[string]string{"first": "team", "second": "team", "other": "other-team"}
	runContext := func(runID, namespace string) *pb.Context {
		return &pb.Context{
			Type: proto.String("system.PipelineRun"), Name: proto.String(runID),
			CustomProperties: map[string]*pb.Value{"namespace": {Value: &pb.Value_StringValue{StringValue: namespace}}},
		}
	}
	for _, test := range []struct {
		name      string
		contexts  []*pb.Context
		namespace string
		skip      string
	}{
		{name: "no attributions", skip: "no verified KFP run"},
		{name: "removed run", contexts: []*pb.Context{runContext("removed", "team")}, skip: "no verified KFP run"},
		{name: "pipeline context", contexts: []*pb.Context{{Type: proto.String("system.Pipeline"), Name: proto.String("first")}}, skip: "no verified KFP run"},
		{name: "same namespace reuse", contexts: []*pb.Context{runContext("first", "team"), runContext("second", "-")}, namespace: "team"},
		{name: "several namespaces", contexts: []*pb.Context{runContext("first", ""), runContext("other", "")}, skip: "spans KFP namespaces"},
		{name: "conflicting context property", contexts: []*pb.Context{runContext("first", "team"), runContext("second", "other-team")}, skip: "differs from its KFP run"},
	} {
		t.Run(test.name, func(t *testing.T) {
			namespace, reason := attributedArtifactNamespace(test.contexts, runs)
			require.Equal(t, test.namespace, namespace)
			if test.skip == "" {
				require.Empty(t, reason)
			} else {
				require.Contains(t, reason, test.skip)
			}
		})
	}
}

func TestArtifactAttributionReadFailureAbortsPlan(t *testing.T) {
	client := &artifactLookupTestClient{err: status.Error(codes.Unavailable, "temporary disconnect")}
	snapshot := &Snapshot{Artifacts: []*pb.Artifact{{Id: proto.Int64(6)}}}
	plan, err := buildPlanWithArtifactLookup(snapshot, nil, nil, nil, nil, nil, false,
		newArtifactContextLookup(context.Background(), client))
	require.ErrorContains(t, err, "contexts for MLMD artifact 6")
	require.True(t, transientMigrationError(err))
	require.Empty(t, plan.Artifacts)
	require.Empty(t, plan.Skipped)
}

func TestPlanDoesNotLookUpArtifactWithConflictingTaskOwnership(t *testing.T) {
	runs := map[string]string{"first": "team", "other": "other-team"}
	snapshot := &Snapshot{
		Executions: []*pb.Execution{
			{Id: proto.Int64(1), Name: proto.String("first"), Type: proto.String("system.ContainerExecution")},
			{Id: proto.Int64(2), Name: proto.String("other"), Type: proto.String("system.ContainerExecution")},
		},
		Contexts: map[int64][]*pb.Context{
			1: {{Type: proto.String("system.PipelineRun"), Name: proto.String("first")}},
			2: {{Type: proto.String("system.PipelineRun"), Name: proto.String("other")}},
		},
		Artifacts: []*pb.Artifact{{Id: proto.Int64(6)}},
		Events: []*pb.Event{
			{ExecutionId: proto.Int64(1), ArtifactId: proto.Int64(6), Type: pb.Event_OUTPUT.Enum()},
			{ExecutionId: proto.Int64(2), ArtifactId: proto.Int64(6), Type: pb.Event_OUTPUT.Enum()},
		},
	}
	client := &artifactLookupTestClient{}
	plan, err := planWithTestArtifactLookup(snapshot, runs, false, client)
	require.NoError(t, err)
	require.Empty(t, client.lookups)
	require.Empty(t, plan.Artifacts)
	require.Empty(t, plan.Links)
	require.Contains(t, plan.Skipped, Skip{Kind: "artifact", ID: 6, Reason: "source artifact spans KFP namespaces"})
}

func planWithTestArtifactLookup(snapshot *Snapshot, runs map[string]string, multiUser bool, client *artifactLookupTestClient) (Plan, error) {
	ownership := resolveExecutionOwnership(snapshot, runs)
	lookup := newArtifactContextLookup(context.Background(), client)
	return buildPlanWithArtifactLookup(snapshot, runs, ownership, nil, nil, nil, multiUser, lookup)
}

type artifactLookupTestClient struct {
	pb.MetadataStoreServiceClient
	contexts    map[int64][]*pb.Context
	lookups     []int64
	typeLookups int
	err         error
}

func (client *artifactLookupTestClient) GetContextsByArtifact(_ context.Context, request *pb.GetContextsByArtifactRequest, _ ...grpc.CallOption) (*pb.GetContextsByArtifactResponse, error) {
	id := request.GetArtifactId()
	client.lookups = append(client.lookups, id)
	if client.err != nil {
		return nil, client.err
	}
	return &pb.GetContextsByArtifactResponse{Contexts: client.contexts[id]}, nil
}

func (client *artifactLookupTestClient) GetContextTypes(context.Context, *pb.GetContextTypesRequest, ...grpc.CallOption) (*pb.GetContextTypesResponse, error) {
	client.typeLookups++
	return &pb.GetContextTypesResponse{ContextTypes: []*pb.ContextType{{Id: proto.Int64(11), Name: proto.String("system.PipelineRun")}}}, nil
}
