// Copyright 2025 The Kubeflow Authors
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

package driver

import (
	"bytes"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/resolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestContainer_UsesRequestOutputPrefixAndLogger(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))

	taskSpec := tc.GetLast().GetTaskSpec()
	options := tc.setupContainerOptions(tc.RootTask, taskSpec, nil)
	options.OutputPathPrefix = "request-output-prefix"
	var logOutput bytes.Buffer
	ctx := newTestLoggerContext(t)
	util.GetLoggerFrom(ctx).SetOutput(&logOutput)

	execution, err := Container(ctx, options, tc.ClientManager)
	require.NoError(t, err)
	require.NotEmpty(t, execution.TaskID)
	artifacts := execution.ExecutorInput.GetOutputs().GetArtifacts()
	require.NotEmpty(t, artifacts)
	for _, artifactList := range artifacts {
		for _, artifact := range artifactList.GetArtifacts() {
			assert.Contains(t, artifact.GetUri(), "/create-dataset/request-output-prefix/")
		}
	}
	assert.Contains(t, logOutput.String(), "Creating task create-dataset")
}

// TestConvertArtifactsToArtifactList_MultipleMetrics tests that multiple metric
// artifacts are merged into a single RuntimeArtifact with combined metadata
func TestConvertArtifactsToArtifactList_MultipleMetrics(t *testing.T) {
	accuracy := 0.95
	precision := 0.87
	recall := 0.91

	artifacts := []*apiV2.Artifact{
		{
			ArtifactId:  "artifact-1",
			Name:        "accuracy",
			Type:        apiV2.Artifact_Metric,
			NumberValue: &accuracy,
			Metadata: map[string]*structpb.Value{
				"accuracy": structpb.NewNumberValue(accuracy),
			},
		},
		{
			ArtifactId:  "artifact-2",
			Name:        "precision",
			Type:        apiV2.Artifact_Metric,
			NumberValue: &precision,
			Metadata: map[string]*structpb.Value{
				"precision": structpb.NewNumberValue(precision),
			},
		},
		{
			ArtifactId:  "artifact-3",
			Name:        "recall",
			Type:        apiV2.Artifact_Metric,
			NumberValue: &recall,
			Metadata: map[string]*structpb.Value{
				"recall": structpb.NewNumberValue(recall),
			},
		},
	}

	artifactList, err := convertArtifactsToArtifactList(artifacts, false)
	assert.NoError(t, err)
	assert.NotNil(t, artifactList)

	// Should have ONE RuntimeArtifact with merged metadata
	assert.Equal(t, 1, len(artifactList.Artifacts), "Should merge multiple metrics into one RuntimeArtifact")

	runtimeArtifact := artifactList.Artifacts[0]
	assert.NotNil(t, runtimeArtifact.Metadata, "Merged artifact should have metadata")

	// Verify all metrics are in the metadata
	metadata := runtimeArtifact.Metadata.Fields
	assert.Equal(t, 3, len(metadata), "Metadata should contain all three metrics")

	// Verify each metric value
	assert.NotNil(t, metadata["accuracy"])
	assert.Equal(t, accuracy, metadata["accuracy"].GetNumberValue())

	assert.NotNil(t, metadata["precision"])
	assert.Equal(t, precision, metadata["precision"].GetNumberValue())

	assert.NotNil(t, metadata["recall"])
	assert.Equal(t, recall, metadata["recall"].GetNumberValue())
}

// TestConvertArtifactsToArtifactList_SingleMetric tests that a single metric
// artifact is converted without merging (normal behavior)
func TestConvertArtifactsToArtifactList_SingleMetric(t *testing.T) {
	accuracy := 0.95

	artifacts := []*apiV2.Artifact{
		{
			ArtifactId:  "artifact-1",
			Name:        "accuracy",
			Type:        apiV2.Artifact_Metric,
			NumberValue: &accuracy,
			Metadata: map[string]*structpb.Value{
				"accuracy": structpb.NewNumberValue(accuracy),
			},
		},
	}

	artifactList, err := convertArtifactsToArtifactList(artifacts, false)
	assert.NoError(t, err)
	assert.NotNil(t, artifactList)

	// Single metric should NOT be merged (normal conversion)
	assert.Equal(t, 1, len(artifactList.Artifacts), "Should have one RuntimeArtifact")

	runtimeArtifact := artifactList.Artifacts[0]
	assert.Equal(t, "accuracy", runtimeArtifact.Name)
	assert.Equal(t, "system.Metrics", runtimeArtifact.Type.GetSchemaTitle())
}

// TestConvertArtifactsToArtifactList_NonMetrics tests that non-metric artifacts
// are not merged and follow normal conversion
func TestConvertArtifactsToArtifactList_NonMetrics(t *testing.T) {
	uri1 := "s3://bucket/dataset1"
	uri2 := "s3://bucket/dataset2"

	artifacts := []*apiV2.Artifact{
		{
			ArtifactId: "artifact-1",
			Name:       "dataset1",
			Type:       apiV2.Artifact_Dataset,
			Uri:        &uri1,
		},
		{
			ArtifactId: "artifact-2",
			Name:       "dataset2",
			Type:       apiV2.Artifact_Dataset,
			Uri:        &uri2,
		},
	}

	artifactList, err := convertArtifactsToArtifactList(artifacts, false)
	assert.NoError(t, err)
	assert.NotNil(t, artifactList)

	// Non-metrics should NOT be merged - each gets its own RuntimeArtifact
	assert.Equal(t, 2, len(artifactList.Artifacts), "Non-metrics should not be merged")

	// Verify each artifact independently
	names := make(map[string]bool)
	for _, artifact := range artifactList.Artifacts {
		names[artifact.Name] = true
		assert.Equal(t, "system.Dataset", artifact.Type.GetSchemaTitle())
	}

	assert.True(t, names["dataset1"], "Should have dataset1")
	assert.True(t, names["dataset2"], "Should have dataset2")
}

// TestConvertArtifactsToArtifactList_MixedTypes tests that when artifacts
// contain mixed types (not all metrics), they are not merged
func TestConvertArtifactsToArtifactList_MixedTypes(t *testing.T) {
	accuracy := 0.95
	uri := "s3://bucket/model"

	artifacts := []*apiV2.Artifact{
		{
			ArtifactId:  "artifact-1",
			Name:        "accuracy",
			Type:        apiV2.Artifact_Metric,
			NumberValue: &accuracy,
		},
		{
			ArtifactId: "artifact-2",
			Name:       "model",
			Type:       apiV2.Artifact_Model,
			Uri:        &uri,
		},
	}

	artifactList, err := convertArtifactsToArtifactList(artifacts, false)
	assert.NoError(t, err)
	assert.NotNil(t, artifactList)

	// Mixed types should NOT be merged
	assert.Equal(t, 2, len(artifactList.Artifacts), "Mixed types should not be merged")
}

// TestConvertArtifactsToArtifactList_EmptyList tests that empty artifact list
// is handled correctly
func TestConvertArtifactsToArtifactList_EmptyList(t *testing.T) {
	artifacts := []*apiV2.Artifact{}

	artifactList, err := convertArtifactsToArtifactList(artifacts, false)
	assert.NoError(t, err)
	assert.NotNil(t, artifactList)
	assert.Equal(t, 0, len(artifactList.Artifacts), "Empty list should return empty ArtifactList")
}

// TestConvertArtifactsToArtifactList_MetricsWithURIAndMetadata tests that
// merged metrics preserve URI from first artifact
func TestConvertArtifactsToArtifactList_MetricsWithURIAndMetadata(t *testing.T) {
	accuracy := 0.95
	precision := 0.87
	uri := "s3://bucket/metrics.json"

	artifacts := []*apiV2.Artifact{
		{
			ArtifactId:  "artifact-1",
			Name:        "accuracy",
			Type:        apiV2.Artifact_Metric,
			Uri:         &uri,
			NumberValue: &accuracy,
			Metadata: map[string]*structpb.Value{
				"accuracy": structpb.NewNumberValue(accuracy),
			},
		},
		{
			ArtifactId:  "artifact-2",
			Name:        "precision",
			Type:        apiV2.Artifact_Metric,
			NumberValue: &precision,
			Metadata: map[string]*structpb.Value{
				"precision": structpb.NewNumberValue(precision),
			},
		},
	}

	artifactList, err := convertArtifactsToArtifactList(artifacts, false)
	assert.NoError(t, err)
	assert.NotNil(t, artifactList)

	// Verify merged artifact has URI from first artifact
	assert.Equal(t, 1, len(artifactList.Artifacts))
	mergedArtifact := artifactList.Artifacts[0]
	assert.Equal(t, uri, mergedArtifact.Uri, "Should preserve URI from first artifact")

	// Verify metadata contains both metrics
	metadata := mergedArtifact.Metadata.Fields
	assert.Equal(t, 2, len(metadata))
	assert.NotNil(t, metadata["accuracy"])
	assert.NotNil(t, metadata["precision"])
}

// TestConvertArtifactsToArtifactList_MetricsNumberValueInMetadata tests that
// NumberValue is properly included in merged metadata for multiple metrics
func TestConvertArtifactsToArtifactList_MetricsNumberValueInMetadata(t *testing.T) {
	accuracy := 0.95
	precision := 0.87

	// Test with multiple metrics where one has no metadata field
	artifacts := []*apiV2.Artifact{
		{
			ArtifactId:  "artifact-1",
			Name:        "accuracy",
			Type:        apiV2.Artifact_Metric,
			NumberValue: &accuracy,
			// No metadata field - NumberValue should still be included in merged metadata
		},
		{
			ArtifactId:  "artifact-2",
			Name:        "precision",
			Type:        apiV2.Artifact_Metric,
			NumberValue: &precision,
			Metadata: map[string]*structpb.Value{
				"precision": structpb.NewNumberValue(precision),
			},
		},
	}

	artifactList, err := convertArtifactsToArtifactList(artifacts, false)
	assert.NoError(t, err)
	assert.NotNil(t, artifactList)

	// Should merge into one RuntimeArtifact
	assert.Equal(t, 1, len(artifactList.Artifacts))
	runtimeArtifact := artifactList.Artifacts[0]
	assert.NotNil(t, runtimeArtifact.Metadata)

	// Verify both metrics are in metadata (including the one without explicit metadata field)
	metadata := runtimeArtifact.Metadata.Fields
	assert.Equal(t, 2, len(metadata), "Should have both metrics in metadata")
	assert.NotNil(t, metadata["accuracy"], "Should have accuracy from NumberValue")
	assert.NotNil(t, metadata["precision"], "Should have precision from metadata")
}

func TestConvertArtifactToRuntimeArtifact_RestoresCustomSchemaTitle(t *testing.T) {
	artifact := &apiV2.Artifact{
		ArtifactId: "artifact-1",
		Name:       "vertex-model",
		Type:       apiV2.Artifact_Artifact,
		Metadata: map[string]*structpb.Value{
			"_kfp_schema_title":   structpb.NewStringValue("google.VertexModel"),
			"_kfp_schema_version": structpb.NewStringValue("0.0.7"),
			"region":              structpb.NewStringValue("us-east1"),
		},
	}

	runtimeArtifact, err := convertArtifactToRuntimeArtifact(artifact)
	require.NoError(t, err)
	require.NotNil(t, runtimeArtifact)
	require.NotNil(t, runtimeArtifact.Type)
	require.NotNil(t, runtimeArtifact.Metadata)

	assert.Equal(t, "google.VertexModel", runtimeArtifact.Type.GetSchemaTitle())
	assert.Equal(t, "0.0.7", runtimeArtifact.Type.GetSchemaVersion())
	assert.Equal(t, "us-east1", runtimeArtifact.Metadata.Fields["region"].GetStringValue())
	assert.NotContains(t, runtimeArtifact.Metadata.Fields, "_kfp_schema_title")
	assert.NotContains(t, runtimeArtifact.Metadata.Fields, "_kfp_schema_version")
	assert.Contains(t, artifact.GetMetadata(), "_kfp_schema_title")
}

func TestConvertArtifactsToArtifactList_MetricSchemaMetadata(t *testing.T) {
	artifacts := []*apiV2.Artifact{}
	for _, name := range []string{"accuracy", "precision"} {
		artifacts = append(artifacts, &apiV2.Artifact{
			Name: name,
			Type: apiV2.Artifact_Metric,
			Metadata: map[string]*structpb.Value{
				"_kfp_schema_version": structpb.NewStringValue("0.0.1"),
				name:                  structpb.NewNumberValue(0.9),
			},
		})
	}
	list, err := convertArtifactsToArtifactList(artifacts, false)
	require.NoError(t, err)
	require.Len(t, list.Artifacts, 1)
	require.Equal(t, "system.Metrics", list.Artifacts[0].Type.GetSchemaTitle())
	require.Equal(t, "0.0.1", list.Artifacts[0].Type.GetSchemaVersion())
	require.Len(t, list.Artifacts[0].Metadata.Fields, 2)
	require.NotContains(t, list.Artifacts[0].Metadata.Fields, "_kfp_schema_version")
}

func TestCachedArtifactSchemaReconstruction(t *testing.T) {
	for _, title := range []string{"system.Dataset", "example.CustomDataset"} {
		t.Run(title, func(t *testing.T) {
			nativeType := apiV2.Artifact_Dataset
			metadata := map[string]*structpb.Value{
				"_kfp_schema_version": structpb.NewStringValue("1.2.3"),
			}
			if title != "system.Dataset" {
				nativeType = apiV2.Artifact_Artifact
				metadata["_kfp_schema_title"] = structpb.NewStringValue(title)
			}
			original := &apiV2.PipelineTask_InputOutputs{
				Artifacts: []*apiV2.PipelineTask_InputOutputs_IOArtifact{{
					ArtifactKey: "Output",
					Artifacts: []*apiV2.Artifact{{
						Name: "dataset", Type: nativeType, Metadata: metadata,
					}},
				}},
			}
			iteration := 2
			cached, err := cloneCachedOutputsForTask(original, "cached-producer", &iteration)
			require.NoError(t, err)
			list, err := convertArtifactsToArtifactList(cached.Artifacts[0].Artifacts, false)
			require.NoError(t, err)
			require.Equal(t, title, list.Artifacts[0].Type.GetSchemaTitle())
			require.Equal(t, "1.2.3", list.Artifacts[0].Type.GetSchemaVersion())
			require.Nil(t, list.Artifacts[0].Metadata)
			require.Contains(t, original.Artifacts[0].Artifacts[0].Metadata, "_kfp_schema_version")
		})
	}
}

func TestConvertArtifactMetadataToArtifactList_StaticListMembers(t *testing.T) {
	metric := func(id, name string, value float64) *apiV2.Artifact {
		return &apiV2.Artifact{
			ArtifactId:  id,
			Name:        name,
			Type:        apiV2.Artifact_Metric,
			NumberValue: &value,
			Metadata:    map[string]*structpb.Value{name: structpb.NewNumberValue(value)},
		}
	}
	model := func(id string) *apiV2.Artifact {
		return &apiV2.Artifact{ArtifactId: id, Name: id, Type: apiV2.Artifact_Model, Uri: util.StringPointer("s3://bucket/" + id)}
	}
	metadata := resolver.ArtifactMetadata{
		Key: "inputs",
		ArtifactIO: &apiV2.PipelineTask_InputOutputs_IOArtifact{Artifacts: []*apiV2.Artifact{
			metric("accuracy-a", "accuracy", 0.9),
			metric("loss-a", "loss", 0.1),
			model("imported"),
			metric("accuracy-b", "accuracy", 0.8),
			model("trained"),
		}},
		MemberIndexes:                 []int{0, 0, 1, 2, 3},
		ArtifactDownloadedToWorkSpace: []bool{false, false, true, false, false},
	}

	artifactList, err := convertArtifactMetadataToArtifactList(metadata)
	require.NoError(t, err)
	members := artifactList.GetArtifacts()
	require.Len(t, members, 4)
	assert.Len(t, members[0].GetMetadata().GetFields(), 2)
	assert.Equal(t, 0.9, members[0].GetMetadata().GetFields()["accuracy"].GetNumberValue())
	assert.Equal(t, 0.1, members[0].GetMetadata().GetFields()["loss"].GetNumberValue())
	assert.True(t, members[1].GetMetadata().GetFields()[common.WorkspaceMetadataField].GetBoolValue())
	assert.Equal(t, 0.8, members[2].GetMetadata().GetFields()["accuracy"].GetNumberValue())
	assert.NotContains(t, members[3].GetMetadata().GetFields(), common.WorkspaceMetadataField)

	metadata.MemberIndexes = metadata.MemberIndexes[:4]
	_, err = convertArtifactMetadataToArtifactList(metadata)
	require.ErrorContains(t, err, "4 member indexes for 5 artifacts")
}
