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

package mlmdfixture

import (
	"testing"

	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"google.golang.org/protobuf/proto"
)

// CapturedGraph contains the responses derived from the released MLMD tables.
type CapturedGraph struct {
	Executions   *pb.GetExecutionsResponse
	Artifacts    *pb.GetArtifactsResponse
	Events       *pb.GetEventsByExecutionIDsResponse
	Contexts     map[int64]*pb.GetContextsByExecutionResponse
	Attributions map[int64][]*pb.Context
}

// Source serves the captured graph to an entry-point test.
func (graph CapturedGraph) Source() *Source {
	return &Source{executions: graph.Executions, artifacts: graph.Artifacts,
		events: graph.Events, contexts: graph.Contexts, attributions: graph.Attributions}
}

// ReadCapturedGraph converts the canonical fixture's MLMD rows to gRPC responses.
func ReadCapturedGraph(t testing.TB, source map[string][]map[string]any) CapturedGraph {
	t.Helper()
	id := func(value any) int64 {
		number, _ := value.(float64)
		return int64(number)
	}
	str := func(value any) string {
		text, _ := value.(string)
		return text
	}
	properties := func(table, fk string, owner int64) map[string]*pb.Value {
		result := map[string]*pb.Value{}
		for _, row := range source[table] {
			if id(row[fk]) != owner || id(row["is_custom_property"]) == 0 {
				continue
			}
			value := &pb.Value{}
			switch {
			case row["string_value"] != nil:
				value.Value = &pb.Value_StringValue{StringValue: str(row["string_value"])}
			case row["int_value"] != nil:
				value.Value = &pb.Value_IntValue{IntValue: id(row["int_value"])}
			case row["double_value"] != nil:
				value.Value = &pb.Value_DoubleValue{DoubleValue: row["double_value"].(float64)}
			case row["bool_value"] != nil:
				value.Value = &pb.Value_BoolValue{BoolValue: id(row["bool_value"]) != 0}
			default:
				t.Fatalf("unsupported captured property %s.%s", table, row["name"])
			}
			result[str(row["name"])] = value
		}
		return result
	}
	typeNames := map[int64]string{}
	for _, row := range source["types"] {
		typeNames[id(row["id"])] = str(row["name"])
	}
	client := CapturedGraph{
		Executions: &pb.GetExecutionsResponse{}, Artifacts: &pb.GetArtifactsResponse{},
		Events: &pb.GetEventsByExecutionIDsResponse{}, Contexts: map[int64]*pb.GetContextsByExecutionResponse{},
		Attributions: map[int64][]*pb.Context{},
	}
	contexts := map[int64]*pb.Context{}
	for _, row := range source["contexts"] {
		contextID := id(row["id"])
		contexts[contextID] = &pb.Context{
			Name: proto.String(str(row["name"])), Type: proto.String(typeNames[id(row["type_id"])]),
			CustomProperties: properties("context_properties", "context_id", contextID),
		}
	}
	for _, row := range source["attributions"] {
		artifactID := id(row["artifact_id"])
		client.Attributions[artifactID] = append(client.Attributions[artifactID], contexts[id(row["context_id"])])
	}
	for _, row := range source["executions"] {
		executionID := id(row["id"])
		client.Executions.Executions = append(client.Executions.Executions, &pb.Execution{
			Id: proto.Int64(executionID), Name: proto.String(str(row["name"])), Type: proto.String(typeNames[id(row["type_id"])]),
			LastKnownState:       pb.Execution_State(id(row["last_known_state"])).Enum(),
			CreateTimeSinceEpoch: proto.Int64(id(row["create_time_since_epoch"])),
			CustomProperties:     properties("execution_properties", "execution_id", executionID),
		})
		client.Contexts[executionID] = &pb.GetContextsByExecutionResponse{}
	}
	for _, row := range source["associations"] {
		response := client.Contexts[id(row["execution_id"])]
		response.Contexts = append(response.Contexts, contexts[id(row["context_id"])])
	}
	for _, row := range source["artifacts"] {
		artifactID := id(row["id"])
		client.Artifacts.Artifacts = append(client.Artifacts.Artifacts, &pb.Artifact{
			Id: proto.Int64(artifactID), Name: proto.String(str(row["name"])), Type: proto.String(typeNames[id(row["type_id"])]),
			Uri: proto.String(str(row["uri"])), CreateTimeSinceEpoch: proto.Int64(id(row["create_time_since_epoch"])),
			LastUpdateTimeSinceEpoch: proto.Int64(id(row["last_update_time_since_epoch"])),
			CustomProperties:         properties("artifact_properties", "artifact_id", artifactID),
		})
	}
	paths := map[int64][]*pb.Event_Path_Step{}
	for _, row := range source["event_paths"] {
		eventID := id(row["event_id"])
		step := &pb.Event_Path_Step{Value: &pb.Event_Path_Step_Key{Key: str(row["step_key"])}}
		if id(row["is_index_step"]) != 0 {
			step.Value = &pb.Event_Path_Step_Index{Index: id(row["step_index"])}
		}
		paths[eventID] = append(paths[eventID], step)
	}
	for _, row := range source["events"] {
		client.Events.Events = append(client.Events.Events, &pb.Event{
			ExecutionId: proto.Int64(id(row["execution_id"])), ArtifactId: proto.Int64(id(row["artifact_id"])),
			Type: pb.Event_Type(id(row["type"])).Enum(), Path: &pb.Event_Path{Steps: paths[id(row["id"])]},
			MillisecondsSinceEpoch: proto.Int64(id(row["milliseconds_since_epoch"])),
		})
	}
	return client
}
