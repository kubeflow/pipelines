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

// Package mlmdfixture serves the released 2.18 source graph to migration tests.
package mlmdfixture

import (
	"context"
	"slices"

	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"google.golang.org/grpc"
)

// Source holds the pinned released graph for client and gRPC server tests.
type Source struct {
	pb.MetadataStoreServiceClient
	executions   *pb.GetExecutionsResponse
	artifacts    *pb.GetArtifactsResponse
	events       *pb.GetEventsByExecutionIDsResponse
	contexts     map[int64]*pb.GetContextsByExecutionResponse
	attributions map[int64][]*pb.Context
}

func (source *Source) GetExecutions(context.Context, *pb.GetExecutionsRequest, ...grpc.CallOption) (*pb.GetExecutionsResponse, error) {
	return source.executions, nil
}
func (source *Source) GetArtifacts(context.Context, *pb.GetArtifactsRequest, ...grpc.CallOption) (*pb.GetArtifactsResponse, error) {
	return source.artifacts, nil
}
func (source *Source) GetContextsByExecution(_ context.Context, request *pb.GetContextsByExecutionRequest, _ ...grpc.CallOption) (*pb.GetContextsByExecutionResponse, error) {
	return source.contexts[request.GetExecutionId()], nil
}
func (source *Source) GetContextsByArtifact(_ context.Context, request *pb.GetContextsByArtifactRequest, _ ...grpc.CallOption) (*pb.GetContextsByArtifactResponse, error) {
	return &pb.GetContextsByArtifactResponse{Contexts: source.attributions[request.GetArtifactId()]}, nil
}
func (source *Source) GetEventsByExecutionIDs(_ context.Context, request *pb.GetEventsByExecutionIDsRequest, _ ...grpc.CallOption) (*pb.GetEventsByExecutionIDsResponse, error) {
	response := &pb.GetEventsByExecutionIDsResponse{}
	for _, event := range source.events.GetEvents() {
		if slices.Contains(request.GetExecutionIds(), event.GetExecutionId()) {
			response.Events = append(response.Events, event)
		}
	}
	return response, nil
}

// Server serves the same fixture over gRPC for entrypoint tests.
type Server struct {
	pb.UnimplementedMetadataStoreServiceServer
	Source *Source
}

func (server Server) GetExecutions(ctx context.Context, request *pb.GetExecutionsRequest) (*pb.GetExecutionsResponse, error) {
	return server.Source.GetExecutions(ctx, request)
}
func (server Server) GetArtifacts(ctx context.Context, request *pb.GetArtifactsRequest) (*pb.GetArtifactsResponse, error) {
	return server.Source.GetArtifacts(ctx, request)
}
func (server Server) GetContextsByExecution(ctx context.Context, request *pb.GetContextsByExecutionRequest) (*pb.GetContextsByExecutionResponse, error) {
	return server.Source.GetContextsByExecution(ctx, request)
}
func (server Server) GetContextsByArtifact(ctx context.Context, request *pb.GetContextsByArtifactRequest) (*pb.GetContextsByArtifactResponse, error) {
	return server.Source.GetContextsByArtifact(ctx, request)
}
func (server Server) GetEventsByExecutionIDs(ctx context.Context, request *pb.GetEventsByExecutionIDsRequest) (*pb.GetEventsByExecutionIDsResponse, error) {
	return server.Source.GetEventsByExecutionIDs(ctx, request)
}
