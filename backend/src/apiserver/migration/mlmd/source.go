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
	"fmt"
	"log"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// DialSource preserves the released MLMD client's receive limit for historical data.
func DialSource(address string, useTLS bool, options ...grpc.DialOption) (*grpc.ClientConn, error) {
	limit := 100 * 1024 * 1024
	if raw := os.Getenv("METADATA_GRPC_MESSAGE_SIZE"); raw != "" {
		size, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || size <= 0 {
			return nil, fmt.Errorf("METADATA_GRPC_MESSAGE_SIZE must be a positive byte count up to %d", 1<<31-1)
		}
		limit = int(size)
	}
	transport := insecure.NewCredentials()
	if useTLS {
		transport = credentials.NewTLS(nil)
	}
	options = append(options, grpc.WithTransportCredentials(transport),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(limit)))
	conn, err := grpc.NewClient(address, options...)
	if err != nil {
		return nil, fmt.Errorf("connect to MLMD: %w", err)
	}
	return conn, nil
}

// Snapshot is an ordered MLMD source graph and its execution-to-context links.
type Snapshot struct {
	Executions []*pb.Execution
	Artifacts  []*pb.Artifact
	Events     []*pb.Event
	Contexts   map[int64][]*pb.Context
}

const (
	maxMLMDPageSize   = 100
	maxMLMDEventBatch = 50
)

// ReadSnapshot fetches all pages and relationships from the source store. The
// caller must quiesce source writers before using it for the final migration.
func ReadSnapshot(ctx context.Context, client pb.MetadataStoreServiceClient) (*Snapshot, error) {
	snapshot := &Snapshot{Contexts: map[int64][]*pb.Context{}}
	var err error
	snapshot.Executions, err = readMLMDPages(ctx, "executions",
		func(ctx context.Context, options *pb.ListOperationOptions, callOptions ...grpc.CallOption) (mlmdPage[*pb.Execution], error) {
			response, err := client.GetExecutions(ctx, &pb.GetExecutionsRequest{Options: options}, callOptions...)
			return mlmdPage[*pb.Execution]{response.GetExecutions(), response.GetNextPageToken()}, err
		})
	if err != nil {
		return nil, err
	}
	snapshot.Artifacts, err = readMLMDPages(ctx, "artifacts",
		func(ctx context.Context, options *pb.ListOperationOptions, callOptions ...grpc.CallOption) (mlmdPage[*pb.Artifact], error) {
			response, err := client.GetArtifacts(ctx, &pb.GetArtifactsRequest{Options: options}, callOptions...)
			return mlmdPage[*pb.Artifact]{response.GetArtifacts(), response.GetNextPageToken()}, err
		})
	if err != nil {
		return nil, err
	}
	sort.Slice(snapshot.Executions, func(i, j int) bool { return snapshot.Executions[i].GetId() < snapshot.Executions[j].GetId() })
	sort.Slice(snapshot.Artifacts, func(i, j int) bool { return snapshot.Artifacts[i].GetId() < snapshot.Artifacts[j].GetId() })
	for index := 1; index < len(snapshot.Executions); index++ {
		if snapshot.Executions[index-1].GetId() == snapshot.Executions[index].GetId() {
			return nil, fmt.Errorf("MLMD execution pages contain duplicate ID %d", snapshot.Executions[index].GetId())
		}
	}
	for index := 1; index < len(snapshot.Artifacts); index++ {
		if snapshot.Artifacts[index-1].GetId() == snapshot.Artifacts[index].GetId() {
			return nil, fmt.Errorf("MLMD artifact pages contain duplicate ID %d", snapshot.Artifacts[index].GetId())
		}
	}
	missingExecutionType := false
	for _, execution := range snapshot.Executions {
		if execution.GetType() == "" {
			missingExecutionType = true
			break
		}
	}
	if missingExecutionType {
		callContext, cancel := context.WithTimeout(ctx, 30*time.Second)
		response, err := client.GetExecutionTypes(callContext, &pb.GetExecutionTypesRequest{})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("list MLMD execution types: %w", err)
		}
		types := map[int64]string{}
		for _, entry := range response.GetExecutionTypes() {
			types[entry.GetId()] = entry.GetName()
		}
		for _, execution := range snapshot.Executions {
			if execution.GetType() == "" {
				execution.Type = proto.String(types[execution.GetTypeId()])
			}
		}
	}
	missingArtifactType := false
	for _, artifact := range snapshot.Artifacts {
		if artifact.GetType() == "" {
			missingArtifactType = true
			break
		}
	}
	if missingArtifactType {
		callContext, cancel := context.WithTimeout(ctx, 30*time.Second)
		response, err := client.GetArtifactTypes(callContext, &pb.GetArtifactTypesRequest{})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("list MLMD artifact types: %w", err)
		}
		types := map[int64]string{}
		for _, entry := range response.GetArtifactTypes() {
			types[entry.GetId()] = entry.GetName()
		}
		for _, artifact := range snapshot.Artifacts {
			if artifact.GetType() == "" {
				artifact.Type = proto.String(types[artifact.GetTypeId()])
			}
		}
	}
	ids := make([]int64, 0, len(snapshot.Executions))
	contextReadStarted := time.Now()
	for _, execution := range snapshot.Executions {
		id := execution.GetId()
		ids = append(ids, id)
		response, err := readSingleMLMDReply(ctx, func(ctx context.Context, options ...grpc.CallOption) (*pb.GetContextsByExecutionResponse, error) {
			return client.GetContextsByExecution(ctx, &pb.GetContextsByExecutionRequest{ExecutionId: proto.Int64(id)}, options...)
		})
		if err != nil {
			return nil, fmt.Errorf("contexts for MLMD execution %d: %w", id, err)
		}
		snapshot.Contexts[id] = response.GetContexts()
	}
	log.Printf("MLMD migration source method=GetContextsByExecution lookups=%d elapsed=%s", len(ids), time.Since(contextReadStarted))
	for start, batchSize := 0, maxMLMDEventBatch; start < len(ids); {
		end := min(start+batchSize, len(ids))
		request := &pb.GetEventsByExecutionIDsRequest{ExecutionIds: ids[start:end]}
		read := func(ctx context.Context, options ...grpc.CallOption) (*pb.GetEventsByExecutionIDsResponse, error) {
			return client.GetEventsByExecutionIDs(ctx, request, options...)
		}
		var response *pb.GetEventsByExecutionIDsResponse
		var err error
		if end-start == 1 {
			response, err = readSingleMLMDReply(ctx, read)
		} else {
			response, err = timedMLMDRead(ctx, read)
			if oversizedMLMDReply(err) {
				batchSize = (end - start) / 2
				continue
			}
		}
		if err != nil {
			return nil, fmt.Errorf("events for MLMD execution IDs %d through %d: %w", ids[start], ids[end-1], err)
		}
		snapshot.Events = append(snapshot.Events, response.GetEvents()...)
		start = end
		batchSize = growMLMDBatchSize(batchSize, maxMLMDEventBatch)
	}
	missingContextType := false
	for _, contexts := range snapshot.Contexts {
		for _, entry := range contexts {
			if entry.GetType() == "" {
				missingContextType = true
				break
			}
		}
	}
	if missingContextType {
		types, err := contextTypeNames(ctx, client)
		if err != nil {
			return nil, err
		}
		for _, contexts := range snapshot.Contexts {
			for _, entry := range contexts {
				if entry.GetType() == "" {
					entry.Type = proto.String(types[entry.GetTypeId()])
				}
			}
		}
	}
	return snapshot, nil
}

// Only increase the per-call limit for a response that cannot be split further.
const maxMLMDReplyBytes = 32 << 20

func growMLMDBatchSize(size, limit int) int {
	// Recover gradually after an oversized reply to limit retries on wide records.
	return min(limit, size+max(1, size/4))
}

func oversizedMLMDReply(err error) bool {
	if status.Code(err) != codes.ResourceExhausted {
		return false
	}
	message := status.Convert(err).Message()
	return strings.HasPrefix(message, "grpc: received message larger than max (") ||
		strings.HasPrefix(message, "grpc: received message after decompression larger than max ")
}

func timedMLMDRead[T any](ctx context.Context, read func(context.Context, ...grpc.CallOption) (T, error), options ...grpc.CallOption) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return read(ctx, options...)
}

func readSingleMLMDReply[T any](ctx context.Context, read func(context.Context, ...grpc.CallOption) (T, error)) (T, error) {
	result, err := timedMLMDRead(ctx, read)
	if oversizedMLMDReply(err) {
		result, err = timedMLMDRead(ctx, read, grpc.MaxCallRecvMsgSize(maxMLMDReplyBytes))
		if oversizedMLMDReply(err) {
			return result, fmt.Errorf("MLMD response exceeds the %d-byte receive limit: %w", maxMLMDReplyBytes, err)
		}
	}
	return result, err
}

type mlmdPage[T any] struct {
	items []T
	token string
}

func readMLMDPages[T any](ctx context.Context, kind string, read func(context.Context, *pb.ListOperationOptions, ...grpc.CallOption) (mlmdPage[T], error)) ([]T, error) {
	var items []T
	seenTokens := map[string]bool{}
	for token, size := "", maxMLMDPageSize; ; {
		options := &pb.ListOperationOptions{MaxResultSize: proto.Int32(int32(size)), NextPageToken: proto.String(token)}
		call := func(ctx context.Context, callOptions ...grpc.CallOption) (mlmdPage[T], error) {
			return read(ctx, options, callOptions...)
		}
		page, err := timedMLMDRead(ctx, call)
		if oversizedMLMDReply(err) {
			if size > 1 {
				size /= 2
				continue
			}
			page, err = timedMLMDRead(ctx, call, grpc.MaxCallRecvMsgSize(maxMLMDReplyBytes))
			if oversizedMLMDReply(err) {
				return nil, fmt.Errorf("list MLMD %s: one record exceeds the %d-byte receive limit: %w", kind, maxMLMDReplyBytes, err)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("list MLMD %s: %w", kind, err)
		}
		items = append(items, page.items...)
		token = page.token
		if token == "" {
			return items, nil
		}
		if seenTokens[token] {
			return nil, fmt.Errorf("MLMD %s pagination repeated token", kind)
		}
		seenTokens[token] = true
		size = growMLMDBatchSize(size, maxMLMDPageSize)
	}
}

func contextTypeNames(ctx context.Context, client pb.MetadataStoreServiceClient) (map[int64]string, error) {
	callContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	response, err := client.GetContextTypes(callContext, &pb.GetContextTypesRequest{})
	if err != nil {
		return nil, fmt.Errorf("list MLMD context types: %w", err)
	}
	names := make(map[int64]string, len(response.GetContextTypes()))
	for _, entry := range response.GetContextTypes() {
		names[entry.GetId()] = entry.GetName()
	}
	return names, nil
}

func newArtifactContextLookup(ctx context.Context, client pb.MetadataStoreServiceClient) artifactContextLookup {
	var typeNames map[int64]string
	return func(id int64) ([]*pb.Context, error) {
		response, err := readSingleMLMDReply(ctx, func(ctx context.Context, options ...grpc.CallOption) (*pb.GetContextsByArtifactResponse, error) {
			return client.GetContextsByArtifact(ctx, &pb.GetContextsByArtifactRequest{ArtifactId: proto.Int64(id)}, options...)
		})
		if err != nil {
			return nil, fmt.Errorf("contexts for MLMD artifact %d: %w", id, err)
		}
		contexts := slices.Clone(response.GetContexts())
		for i, entry := range contexts {
			if entry.GetType() != "" || entry.GetTypeId() == 0 {
				continue
			}
			if typeNames == nil {
				typeNames, err = contextTypeNames(ctx, client)
				if err != nil {
					return nil, err
				}
			}
			typed := proto.CloneOf(entry)
			typed.Type = proto.String(typeNames[entry.GetTypeId()])
			contexts[i] = typed
		}
		return contexts, nil
	}
}
